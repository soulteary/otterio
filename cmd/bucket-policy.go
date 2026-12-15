/*
 * MinIO Cloud Storage, (C) 2018,2020 MinIO, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	jsoniter "github.com/json-iterator/go"
	otteriogopolicy "github.com/soulteary/otterio-sdk/v7/pkg/policy"
	"github.com/soulteary/otterio-sdk/v7/pkg/tags"
	xhttp "github.com/soulteary/otterio/cmd/http"
	"github.com/soulteary/otterio/cmd/logger"
	"github.com/soulteary/otterio/pkg/bucket/policy"
	"github.com/soulteary/otterio/pkg/bucket/policy/condition"
	"github.com/soulteary/otterio/pkg/handlers"
)

// PolicySys - policy subsystem.
type PolicySys struct{}

// Get returns stored bucket policy
func (sys *PolicySys) Get(bucket string) (*policy.Policy, error) {
	return globalBucketMetadataSys.GetPolicyConfig(bucket)
}

// IsAllowed - checks given policy args is allowed to continue the Rest API.
func (sys *PolicySys) IsAllowed(args policy.Args) bool {
	p, err := sys.Get(args.BucketName)
	if err == nil {
		return p.IsAllowed(args)
	}

	// Log unhandled errors.
	if _, ok := err.(BucketPolicyNotFound); !ok {
		logger.LogIf(GlobalContext, err)
	}

	// As policy is not available for given bucket name, returns IsOwner i.e.
	// operation is allowed only for owner.
	return args.IsOwner
}

// NewPolicySys - creates new policy system.
func NewPolicySys() *PolicySys {
	return &PolicySys{}
}

type objectTaggingContextKey struct{}
type requestObjectTaggingContextKey struct{}
type copySourceVersionIDContextKey struct{}

// withCopySourceVersionID binds source authorization to the version selected
// by the copy handler without changing signed headers or query parameters.
// Empty means the current source and must override any destination versionId.
func withCopySourceVersionID(r *http.Request, versionID string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), copySourceVersionIDContextKey{}, versionID))
}

// withObjectTags carries server-loaded tags without changing signed headers.
// An empty stored tag set must also override any client-supplied tags.
func withObjectTags(r *http.Request, objectTags string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), objectTaggingContextKey{}, objectTags))
}

// withRequestObjectTags binds authorization to tags parsed by the handler.
// PutObjectTagging writes its XML body, not an optional X-Amz-Tagging header.
// Preserve signed headers and the distinction from existing stored tags.
func withRequestObjectTags(r *http.Request, requestTags string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), requestObjectTaggingContextKey{}, requestTags))
}

func isSupportedJWTClaim(name string) bool {
	for _, key := range condition.JWTKeys {
		if key.Name() == name {
			return true
		}
	}
	return false
}

func getConditionValues(r *http.Request, lc string, username string, claims map[string]interface{}) map[string][]string {
	currTime := UTCNow()

	principalType := "Anonymous"
	if username != "" {
		principalType = "User"
		if len(claims) > 0 {
			principalType = "AssumedRole"
		}
		if username == globalActiveCred.AccessKey {
			principalType = "Account"
		}
	}

	vid, isCopySource := r.Context().Value(copySourceVersionIDContextKey{}).(string)
	if !isCopySource {
		vid = getObjectVersionID(r)
		if vid == "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
			_, vid = getCopySource(r)
		}
	}

	authType := getRequestAuthType(r)
	var signatureVersion string
	switch authType {
	case authTypeSignedV2, authTypePresignedV2:
		signatureVersion = signV2Algorithm
	case authTypeSigned, authTypePresigned, authTypeStreamingSigned, authTypePostPolicy:
		signatureVersion = signV4Algorithm
	}

	var authtype string
	switch authType {
	case authTypePresignedV2, authTypePresigned:
		authtype = "REST-QUERY-STRING"
	case authTypeSignedV2, authTypeSigned, authTypeStreamingSigned:
		authtype = "REST-HEADER"
	case authTypePostPolicy:
		authtype = "POST"
	}

	args := map[string][]string{
		"CurrentTime":      {currTime.Format(time.RFC3339)},
		"EpochTime":        {strconv.FormatInt(currTime.Unix(), 10)},
		"SecureTransport":  {strconv.FormatBool(r.TLS != nil)},
		"SourceIp":         {handlers.GetSourceIP(r)},
		"UserAgent":        {r.UserAgent()},
		"Referer":          {r.Referer()},
		"principaltype":    {principalType},
		"userid":           {username},
		"username":         {username},
		"versionid":        {vid},
		"signatureversion": {signatureVersion},
		"authType":         {authtype},
	}

	if lc != "" {
		args["LocationConstraint"] = []string{lc}
	}

	cloneHeader := r.Header.Clone()

	for _, objLock := range []string{
		xhttp.AmzObjectLockMode,
		xhttp.AmzObjectLockLegalHold,
		xhttp.AmzObjectLockRetainUntilDate,
	} {
		if values, ok := cloneHeader[objLock]; ok {
			args[strings.TrimPrefix(objLock, "X-Amz-")] = values
		}
		cloneHeader.Del(objLock)
	}

	for key, values := range cloneHeader {
		// The x-amz-* family is the only request-header source exposed as
		// condition keys. Server-derived values (aws:SourceIp, aws:SecureTransport,
		// aws:username, ...) and request-parameter values (s3:prefix, ...) must not
		// be synthesizable from an arbitrary client header whose name happens to
		// match a condition-key spelling.
		if !strings.HasPrefix(strings.ToLower(key), "x-amz-") {
			continue
		}
		if existingValues, found := args[key]; found {
			args[key] = append(existingValues, values...)
		} else {
			args[key] = values
		}
	}

	// Only request parameters exposed by the S3 condition-key contract may
	// contribute query values. Listing handlers use url.Values.Get, so only the
	// first value is effective; evaluating every duplicate would let a policy be
	// satisfied by a value the handler will not use.
	for key, values := range r.URL.Query() {
		switch key {
		case condition.S3Prefix.Name(), condition.S3Delimiter.Name(), condition.S3MaxKeys.Name():
			if len(values) > 0 {
				args[key] = values[:1]
			}
		}
	}

	// JWT specific values
	for k, v := range claims {
		vStr, ok := v.(string)
		if !ok {
			continue
		}
		// Special case for AD/LDAP STS users
		if k == ldapUser {
			args["user"] = []string{vStr}
			continue
		}
		// Only supported JWT condition keys may come from identity claims.
		// Custom claims cannot replace server-derived or request-parameter
		// condition values.
		if isSupportedJWTClaim(k) {
			args[k] = []string{vStr}
		}
	}

	// Dynamic tag conditions are derived from their authoritative sources.
	// Neither raw headers/query keys nor identity claims may supply them.
	existingPrefix := condition.S3ExistingObjectTag.Name()
	requestPrefix := condition.S3RequestObjectTag.Name()
	for key := range args {
		lowerKey := strings.ToLower(key)
		if strings.HasPrefix(lowerKey, strings.ToLower(existingPrefix)) || strings.HasPrefix(lowerKey, strings.ToLower(requestPrefix)) {
			delete(args, key)
		}
	}
	addTags := func(prefix, rawTags string) {
		if parsed, err := tags.ParseObjectTags(rawTags); err == nil {
			for key, value := range parsed.ToMap() {
				args[prefix+key] = []string{value}
			}
		}
	}
	// Existing tags come only from the selected stored object's metadata.
	// An empty set must stay empty even if the caller sends target tags.
	if objectTags, ok := r.Context().Value(objectTaggingContextKey{}).(string); ok {
		addTags(existingPrefix, objectTags)
	}
	// Request tags continue to describe this request, including a copy's
	// destination. They are independent of the source object's existing tags.
	requestTags, parsedRequestTags := r.Context().Value(requestObjectTaggingContextKey{}).(string)
	if !parsedRequestTags {
		requestTags = r.Header.Get(xhttp.AmzObjectTagging)
	}
	addTags(requestPrefix, requestTags)

	return args
}

// PolicyToBucketAccessPolicy converts a OtterIO policy into a otterio-go policy data structure.
func PolicyToBucketAccessPolicy(bucketPolicy *policy.Policy) (*otteriogopolicy.BucketAccessPolicy, error) {
	// Return empty BucketAccessPolicy for empty bucket policy.
	if bucketPolicy == nil {
		return &otteriogopolicy.BucketAccessPolicy{Version: policy.DefaultVersion}, nil
	}

	data, err := json.Marshal(bucketPolicy)
	if err != nil {
		// This should not happen because bucketPolicy is valid to convert to JSON data.
		return nil, err
	}

	var policyInfo otteriogopolicy.BucketAccessPolicy
	var json = jsoniter.ConfigCompatibleWithStandardLibrary
	if err = json.Unmarshal(data, &policyInfo); err != nil {
		// This should not happen because data is valid to JSON data.
		return nil, err
	}

	return &policyInfo, nil
}

// BucketAccessPolicyToPolicy - converts otterio-go/policy.BucketAccessPolicy to policy.Policy.
func BucketAccessPolicyToPolicy(policyInfo *otteriogopolicy.BucketAccessPolicy) (*policy.Policy, error) {
	data, err := json.Marshal(policyInfo)
	if err != nil {
		// This should not happen because policyInfo is valid to convert to JSON data.
		return nil, err
	}

	var bucketPolicy policy.Policy
	var json = jsoniter.ConfigCompatibleWithStandardLibrary
	if err = json.Unmarshal(data, &bucketPolicy); err != nil {
		// This should not happen because data is valid to JSON data.
		return nil, err
	}

	return &bucketPolicy, nil
}

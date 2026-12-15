package cmd

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/soulteary/otterio-sdk/v7/pkg/signer"
	xhttp "github.com/soulteary/otterio/cmd/http"
	"github.com/soulteary/otterio/pkg/auth"
	"github.com/soulteary/otterio/pkg/bucket/policy/condition"
	iampolicy "github.com/soulteary/otterio/pkg/iam/policy"
	"github.com/soulteary/otterio/pkg/madmin"
)

func TestPrefixConditionValuesUseEffectiveQueryParameter(t *testing.T) {
	allowed, err := condition.NewStringLikeFunc(condition.S3Prefix, "tenant1/*")
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name       string
		query      string
		header     string
		wantPolicy bool
		wantPrefix string
	}{
		{name: "valid prefix control", query: "prefix=tenant1%2F", wantPolicy: true, wantPrefix: "tenant1/"},
		{name: "sibling denied control", query: "prefix=tenant1234%2F", wantPolicy: false, wantPrefix: "tenant1234/"},
		{name: "duplicate prefix", query: "prefix=tenant1234%2F&prefix=tenant1%2F", wantPolicy: false, wantPrefix: "tenant1234/"},
		{name: "duplicate prefix allowed first", query: "prefix=tenant1%2F&prefix=tenant1234%2F", wantPolicy: true, wantPrefix: "tenant1/"},
		{name: "allowed Prefix header with sibling query", query: "prefix=tenant1234%2F", header: "tenant1/", wantPolicy: false, wantPrefix: "tenant1234/"},
		{name: "allowed Prefix header without query", header: "tenant1/", wantPolicy: false, wantPrefix: ""},
		{name: "matching Prefix header", query: "prefix=tenant1%2F", header: "tenant1/", wantPolicy: true, wantPrefix: "tenant1/"},
		{name: "uppercase query is not the prefix parameter", query: "Prefix=tenant1%2F", wantPolicy: false, wantPrefix: ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			r, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/bucket?"+test.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			if test.header != "" {
				r.Header.Set("Prefix", test.header)
			}

			conditionValues := getConditionValues(r, "", "test-user", nil)
			if _, ok := conditionValues["Prefix"]; ok {
				t.Fatalf("Prefix header leaked into condition values: %v", conditionValues)
			}
			if len(conditionValues[condition.S3Prefix.Name()]) > 1 {
				t.Fatalf("duplicate prefix values reached policy evaluation: %v", conditionValues)
			}
			policyAllowed := condition.NewFunctions(allowed).Evaluate(conditionValues)
			if policyAllowed != test.wantPolicy {
				t.Fatalf("policy allowed=%v, want %v; values=%q", policyAllowed, test.wantPolicy, conditionValues[condition.S3Prefix.Name()])
			}

			v1Prefix, _, _, _, _, v1Err := getListObjectsV1Args(r.URL.Query())
			v2Prefix, _, _, _, _, _, _, v2Err := getListObjectsV2Args(r.URL.Query())
			if v1Err != ErrNone || v2Err != ErrNone {
				t.Fatalf("parser errors: v1=%v v2=%v", v1Err, v2Err)
			}
			if v1Prefix != test.wantPrefix || v2Prefix != test.wantPrefix {
				t.Fatalf("listed prefixes: v1=%q v2=%q, want %q", v1Prefix, v2Prefix, test.wantPrefix)
			}
			t.Logf("policy_allowed=%v list_v1_prefix=%q list_v2_prefix=%q", policyAllowed, v1Prefix, v2Prefix)
		})
	}
}

func TestPrefixScopedListBucketRejectsUnexpectedPrefixValues(t *testing.T) {
	defer DetectTestLeak(t)()
	ExecObjectLayerAPITest(t, testPrefixScopedListBucketRejectsUnexpectedPrefixValues, nil)
}

func testPrefixScopedListBucketRejectsUnexpectedPrefixValues(obj ObjectLayer, instanceType, bucket string, router http.Handler, _ auth.Credentials, t *testing.T) {
	ctx := context.Background()
	for _, key := range []string{"tenant1/private-key", "tenant1234/sibling-key"} {
		if _, err := obj.PutObject(ctx, bucket, key, mustGetPutObjReader(t, strings.NewReader(key), int64(len(key)), "", ""), ObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	user := setPrefixPolicy(t, obj, bucket, "prefix-scope-user", "s3:ListBucket")

	for _, transport := range []string{"http", "https"} {
		server := newPrefixTestServer(router, transport)
		defer server.Close()
		client := server.Client()
		client.Timeout = 30 * time.Second
		for _, listType := range []string{"v1", "v2", "v2-meta"} {
			for _, test := range []struct {
				name         string
				query        string
				prefixHeader string
				wantStatus   int
				wantKey      string
				forbidKey    string
			}{
				{name: "allowed prefix control", query: "prefix=tenant1%2F", wantStatus: http.StatusOK, wantKey: "tenant1/private-key", forbidKey: "tenant1234/sibling-key"},
				{name: "sibling denied control", query: "prefix=tenant1234%2F", wantStatus: http.StatusForbidden},
				{name: "duplicate prefix", query: "prefix=tenant1234%2F&prefix=tenant1%2F", wantStatus: http.StatusForbidden},
				{name: "allowed Prefix header with sibling query", query: "prefix=tenant1234%2F", prefixHeader: "tenant1/", wantStatus: http.StatusForbidden},
				{name: "allowed Prefix header without query", prefixHeader: "tenant1/", wantStatus: http.StatusForbidden},
				{name: "matching Prefix header control", query: "prefix=tenant1%2F", prefixHeader: "tenant1/", wantStatus: http.StatusOK, wantKey: "tenant1/private-key", forbidKey: "tenant1234/sibling-key"},
				{name: "duplicate with allowed prefix first", query: "prefix=tenant1%2F&prefix=tenant1234%2F", wantStatus: http.StatusOK, wantKey: "tenant1/private-key", forbidKey: "tenant1234/sibling-key"},
			} {
				t.Run(instanceType+"/"+transport+"/"+listType+"/"+test.name, func(t *testing.T) {
					query := test.query
					if listType == "v2" {
						query = "list-type=2&" + query
					} else if listType == "v2-meta" {
						query = "list-type=2&metadata=true&" + query
					}
					checkPrefixHTTPResponse(t, client, server.URL, bucket, query, test.prefixHeader, user, test.wantStatus, test.wantKey, test.forbidKey)
				})
			}
		}
	}
}

func TestPrefixScopedListObjectVersionsRejectsUnexpectedPrefixValues(t *testing.T) {
	defer DetectTestLeak(t)()
	ExecObjectLayerAPITest(t, testPrefixScopedListObjectVersionsRejectsUnexpectedPrefixValues, nil)
}

func testPrefixScopedListObjectVersionsRejectsUnexpectedPrefixValues(obj ObjectLayer, instanceType, bucket string, router http.Handler, _ auth.Credentials, t *testing.T) {
	if instanceType == FSTestStr {
		return
	}
	ctx := context.Background()
	if err := globalBucketMetadataSys.Update(bucket, bucketVersioningConfig, []byte(`<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status></VersioningConfiguration>`)); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"tenant1/private-key", "tenant1234/sibling-key"} {
		info, err := obj.PutObject(ctx, bucket, key, mustGetPutObjReader(t, strings.NewReader(key), int64(len(key)), "", ""), ObjectOptions{Versioned: true})
		if err != nil {
			t.Fatal(err)
		}
		if info.VersionID == "" {
			t.Fatalf("versioned object %q has no version ID", key)
		}
	}

	user := setPrefixPolicy(t, obj, bucket, "prefix-version-user", "s3:ListBucketVersions")

	for _, transport := range []string{"http", "https"} {
		server := newPrefixTestServer(router, transport)
		defer server.Close()
		client := server.Client()
		client.Timeout = 30 * time.Second
		for _, test := range []struct {
			name         string
			query        string
			prefixHeader string
			wantStatus   int
			wantKey      string
			forbidKey    string
		}{
			{name: "allowed prefix control", query: "versions=&prefix=tenant1%2F", wantStatus: http.StatusOK, wantKey: "tenant1/private-key", forbidKey: "tenant1234/sibling-key"},
			{name: "sibling denied control", query: "versions=&prefix=tenant1234%2F", wantStatus: http.StatusForbidden},
			{name: "duplicate prefix", query: "versions=&prefix=tenant1234%2F&prefix=tenant1%2F", wantStatus: http.StatusForbidden},
			{name: "allowed Prefix header with sibling query", query: "versions=&prefix=tenant1234%2F", prefixHeader: "tenant1/", wantStatus: http.StatusForbidden},
			{name: "allowed Prefix header without query", query: "versions=", prefixHeader: "tenant1/", wantStatus: http.StatusForbidden},
			{name: "matching Prefix header control", query: "versions=&prefix=tenant1%2F", prefixHeader: "tenant1/", wantStatus: http.StatusOK, wantKey: "tenant1/private-key", forbidKey: "tenant1234/sibling-key"},
			{name: "duplicate with allowed prefix first", query: "versions=&prefix=tenant1%2F&prefix=tenant1234%2F", wantStatus: http.StatusOK, wantKey: "tenant1/private-key", forbidKey: "tenant1234/sibling-key"},
		} {
			t.Run(instanceType+"/"+transport+"/versions/"+test.name, func(t *testing.T) {
				checkPrefixHTTPResponse(t, client, server.URL, bucket, test.query, test.prefixHeader, user, test.wantStatus, test.wantKey, test.forbidKey)
			})
		}
	}
}

func newPrefixTestServer(router http.Handler, transport string) *httptest.Server {
	if transport == "https" {
		return httptest.NewTLSServer(router)
	}
	return httptest.NewServer(router)
}

func setPrefixPolicy(t *testing.T, obj ObjectLayer, bucket, accessKey, action string) auth.Credentials {
	t.Helper()
	globalIAMSys.InitStore(obj)
	user := auth.Credentials{AccessKey: accessKey, SecretKey: accessKey + "-secret"}
	if err := globalIAMSys.CreateUser(user.AccessKey, madmin.UserInfo{SecretKey: user.SecretKey, Status: madmin.AccountEnabled}); err != nil {
		t.Fatal(err)
	}
	document := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["` + action + `"],"Resource":["arn:aws:s3:::` + bucket + `"],"Condition":{"StringLike":{"s3:prefix":"tenant1/*"}}}]}`
	parsed, err := iampolicy.ParseConfig(strings.NewReader(document))
	if err != nil {
		t.Fatal(err)
	}
	if err = globalIAMSys.SetPolicy(accessKey+"-prefix-policy", *parsed); err != nil {
		t.Fatal(err)
	}
	if err = globalIAMSys.PolicyDBSet(user.AccessKey, accessKey+"-prefix-policy", false); err != nil {
		t.Fatal(err)
	}
	return user
}

func checkPrefixHTTPResponse(t *testing.T, client *http.Client, endpoint, bucket, query, prefixHeader string, user auth.Credentials, wantStatus int, wantKey, forbidKey string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, endpoint+"/"+bucket+"?"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(xhttp.AmzContentSha256, unsignedPayload)
	if prefixHeader != "" {
		req.Header.Set("Prefix", prefixHeader)
	}
	req = signer.SignV4(*req, user.AccessKey, user.SecretKey, "", globalServerRegion)
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	bodyText := string(body)
	if response.StatusCode != wantStatus {
		t.Fatalf("got status %d, want %d: %s", response.StatusCode, wantStatus, bodyText)
	}
	if wantKey != "" && !strings.Contains(bodyText, "<Key>"+wantKey+"</Key>") {
		t.Fatalf("listing did not contain %q: %s", wantKey, bodyText)
	}
	if forbidKey != "" && strings.Contains(bodyText, "<Key>"+forbidKey+"</Key>") {
		t.Fatalf("listing unexpectedly contained %q: %s", forbidKey, bodyText)
	}
	t.Logf("http_status=%d listed_target=%q", response.StatusCode, wantKey)
}

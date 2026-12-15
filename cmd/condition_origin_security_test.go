package cmd

import (
	"context"
	"io"
	"net"
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/soulteary/otterio-sdk/v7/pkg/signer"
	xhttp "github.com/soulteary/otterio/cmd/http"
	"github.com/soulteary/otterio/pkg/auth"
	"github.com/soulteary/otterio/pkg/bucket/policy/condition"
	iampolicy "github.com/soulteary/otterio/pkg/iam/policy"
	"github.com/soulteary/otterio/pkg/madmin"
)

func TestConditionValuesUseAuthoritativeSources(t *testing.T) {
	t.Run("Sourceip header cannot shadow aws:SourceIp", func(t *testing.T) {
		r := httptest.NewRequest(stdhttp.MethodGet, "http://127.0.0.1/bucket", nil)
		r.RemoteAddr = "203.0.113.5:12345"
		r.Header.Set("Sourceip", "10.0.0.1")

		values := getConditionValues(r, "", "test-user", nil)
		if got := values[condition.AWSSourceIP.Name()]; len(got) != 1 || got[0] != "203.0.113.5" {
			t.Fatalf("SourceIp conditions = %v, want the request peer address", got)
		}
		if _, ok := values["Sourceip"]; ok {
			t.Fatal("Sourceip header leaked into condition values")
		}

		_, network, err := net.ParseCIDR("10.0.0.1/32")
		if err != nil {
			t.Fatal(err)
		}
		fn, err := condition.NewIPAddressFunc(condition.AWSSourceIP, network)
		if err != nil {
			t.Fatal(err)
		}
		if condition.NewFunctions(fn).Evaluate(values) {
			t.Fatal("spoofed Sourceip header satisfied aws:SourceIp")
		}
	})

	t.Run("Groups header cannot synthesize jwt:groups", func(t *testing.T) {
		r := httptest.NewRequest(stdhttp.MethodGet, "http://127.0.0.1/bucket", nil)
		r.Header.Set("Groups", "admins")

		values := getConditionValues(r, "", "test-user", nil)
		if _, ok := values["Groups"]; ok {
			t.Fatal("Groups header leaked into condition values")
		}
		fn, err := condition.NewStringLikeFunc(condition.JWTGroups, "admins")
		if err != nil {
			t.Fatal(err)
		}
		if condition.NewFunctions(fn).Evaluate(values) {
			t.Fatal("Groups header satisfied jwt:groups")
		}
	})

	t.Run("supported JWT claims still populate condition values", func(t *testing.T) {
		r := httptest.NewRequest(stdhttp.MethodGet, "http://127.0.0.1/bucket", nil)
		values := getConditionValues(r, "", "test-user", map[string]interface{}{"groups": "admins"})

		fn, err := condition.NewStringLikeFunc(condition.JWTGroups, "admins")
		if err != nil {
			t.Fatal(err)
		}
		if !condition.NewFunctions(fn).Evaluate(values) {
			t.Fatalf("jwt:groups not populated from claim: %v", values)
		}
	})

	t.Run("unsupported claims cannot replace request or server values", func(t *testing.T) {
		r := httptest.NewRequest(stdhttp.MethodGet, "http://127.0.0.1/bucket?prefix=tenant1234%2F", nil)
		r.RemoteAddr = "203.0.113.5:12345"

		values := getConditionValues(r, "", "test-user", map[string]interface{}{
			"prefix":   "tenant1/",
			"SourceIp": "10.0.0.1",
		})
		if got := values[condition.S3Prefix.Name()]; len(got) != 1 || got[0] != "tenant1234/" {
			t.Fatalf("prefix claim replaced request value: %v", got)
		}
		if got := values[condition.AWSSourceIP.Name()]; len(got) != 1 || got[0] != "203.0.113.5" {
			t.Fatalf("SourceIp claim replaced server value: %v", got)
		}
	})

	t.Run("legitimate x-amz header conditions still work", func(t *testing.T) {
		r := httptest.NewRequest(stdhttp.MethodGet, "http://127.0.0.1/bucket", nil)
		r.Header.Set("X-Amz-Copy-Source", "/bucket/source")

		values := getConditionValues(r, "", "test-user", nil)
		fn, err := condition.NewStringLikeFunc(condition.S3XAmzCopySource, "/bucket/source")
		if err != nil {
			t.Fatal(err)
		}
		if !condition.NewFunctions(fn).Evaluate(values) {
			t.Fatalf("x-amz-copy-source condition missing: %v", values)
		}
	})

	t.Run("Referer and User-Agent conditions remain server-derived", func(t *testing.T) {
		r := httptest.NewRequest(stdhttp.MethodGet, "http://127.0.0.1/bucket", nil)
		r.Header.Set("Referer", "https://example.test/page")
		r.Header.Set("User-Agent", "otterio-test/1.0")

		values := getConditionValues(r, "", "test-user", nil)
		refererFn, err := condition.NewStringLikeFunc(condition.AWSReferer, "https://example.test/*")
		if err != nil {
			t.Fatal(err)
		}
		userAgentFn, err := condition.NewStringLikeFunc(condition.AWSUserAgent, "otterio-*")
		if err != nil {
			t.Fatal(err)
		}
		if !condition.NewFunctions(refererFn).Evaluate(values) {
			t.Fatalf("aws:Referer condition missing: %v", values)
		}
		if !condition.NewFunctions(userAgentFn).Evaluate(values) {
			t.Fatalf("aws:UserAgent condition missing: %v", values)
		}
	})
}

func TestListBucketRejectsSpoofedSourceIPHeader(t *testing.T) {
	defer DetectTestLeak(t)()
	ExecObjectLayerAPITest(t, testListBucketRejectsSpoofedSourceIPHeader, nil)
}

func testListBucketRejectsSpoofedSourceIPHeader(obj ObjectLayer, instanceType, bucket string, router stdhttp.Handler, _ auth.Credentials, t *testing.T) {
	ctx := context.Background()
	if _, err := obj.PutObject(ctx, bucket, "probe-object", mustGetPutObjReader(t, strings.NewReader("probe"), 5, "", ""), ObjectOptions{}); err != nil {
		t.Fatal(err)
	}

	allowedUser := setSourceIPPolicy(t, obj, bucket, "srcip-allowed", "127.0.0.1/32")
	deniedUser := setSourceIPPolicy(t, obj, bucket, "srcip-denied", "10.0.0.1/32")

	server := httptest.NewServer(router)
	defer server.Close()
	client := server.Client()

	for _, test := range []struct {
		name   string
		user   auth.Credentials
		header string
		want   int
	}{
		{name: "allowed source ip control", user: allowedUser, want: stdhttp.StatusOK},
		{name: "different source ip is denied", user: deniedUser, want: stdhttp.StatusForbidden},
		{name: "spoofed Sourceip header is ignored", user: deniedUser, header: "10.0.0.1", want: stdhttp.StatusForbidden},
	} {
		t.Run(instanceType+"/"+test.name, func(t *testing.T) {
			req, err := stdhttp.NewRequest(stdhttp.MethodGet, server.URL+"/"+bucket, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(xhttp.AmzContentSha256, unsignedPayload)
			if test.header != "" {
				req.Header.Set("Sourceip", test.header)
			}
			req = signer.SignV4(*req, test.user.AccessKey, test.user.SecretKey, "", globalServerRegion)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != test.want {
				t.Fatalf("status=%d want=%d: %s", resp.StatusCode, test.want, string(body))
			}
		})
	}
}

func setSourceIPPolicy(t *testing.T, obj ObjectLayer, bucket, accessKey, sourceIP string) auth.Credentials {
	t.Helper()
	globalIAMSys.InitStore(obj)
	user := auth.Credentials{AccessKey: accessKey, SecretKey: accessKey + "-secret"}
	if err := globalIAMSys.CreateUser(user.AccessKey, madmin.UserInfo{SecretKey: user.SecretKey, Status: madmin.AccountEnabled}); err != nil {
		t.Fatal(err)
	}
	document := `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:ListBucket"],"Resource":["arn:aws:s3:::` + bucket + `"],"Condition":{"IpAddress":{"aws:SourceIp":"` + sourceIP + `"}}}]}`
	parsed, err := iampolicy.ParseConfig(strings.NewReader(document))
	if err != nil {
		t.Fatal(err)
	}
	if err = globalIAMSys.SetPolicy(accessKey+"-sourceip-policy", *parsed); err != nil {
		t.Fatal(err)
	}
	if err = globalIAMSys.PolicyDBSet(user.AccessKey, accessKey+"-sourceip-policy", false); err != nil {
		t.Fatal(err)
	}
	return user
}

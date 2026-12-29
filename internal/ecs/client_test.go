package ecs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"spot-ci-runner/internal/model"
)

type mockTransport func(*http.Request) (*http.Response, error)

func (f mockTransport) Call(r *http.Request, _ *http.Transport) (*http.Response, error) {
	return f(r)
}

func mockClient(t *testing.T, response func(string, url.Values) (int, string)) *Client {
	t.Helper()
	c, err := New("test-key-id", "test-key-secret", "test-sts")
	if err != nil {
		t.Fatal(err)
	}
	c.pollInterval = time.Millisecond
	c.sdk.HttpClient = mockTransport(func(r *http.Request) (*http.Response, error) {
		// The SDK transport receives raw headers before net/http writes them.
		headers := make(http.Header, len(r.Header))
		for name, value := range r.Header {
			headers[http.CanonicalHeaderKey(name)] = value
		}
		r.Header = headers
		if r.Method != "POST" || r.URL.Scheme != "https" || r.URL.Host != "ecs.ap-southeast-1.aliyuncs.com" ||
			r.Header.Get("X-Acs-Version") != "2014-05-26" || r.Header.Get("X-Acs-Security-Token") != "test-sts" ||
			!strings.Contains(r.Header.Get("Authorization"), "Credential=test-key-id") {
			t.Errorf("unexpected signed request for %s", r.Header.Get("X-Acs-Action"))
		}
		if r.Body == nil {
			r.Body = http.NoBody
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse %s request: %v", r.Header.Get("X-Acs-Action"), err)
			return nil, err
		}
		if r.Form.Get("RegionId") != "ap-southeast-1" {
			t.Errorf("missing region: %q", r.Form.Get("RegionId"))
		}
		if r.URL.Query().Has("CommandContent") {
			t.Error("script appeared in the URL")
		}
		status, body := response(r.Header.Get("X-Acs-Action"), r.Form)
		return &http.Response{
			StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r,
		}, nil
	})
	return c
}

func TestOffersKeepsEligibleQuotesOnPartialFailure(t *testing.T) {
	const zone = "ap-southeast-1a"
	var active, maximum atomic.Int32
	var quoted atomic.Int32
	c := mockClient(t, func(action string, params url.Values) (int, string) {
		if params.Get("SpotStrategy") != "SpotWithPriceLimit" || params.Get("SpotDuration") != "1" {
			t.Error("expected a protected spot request")
		}
		switch action {
		case "DescribeAvailableResource":
			if params.Get("DestinationResource") == "InstanceType" {
				return 200, `{"AvailableZones":{"AvailableZone":[
					{"ZoneId":"ap-southeast-1a","Status":"Available","AvailableResources":{"AvailableResource":[
						{"Type":"InstanceType","SupportedResources":{"SupportedResource":[
							{"Status":"Available","Value":"ecs.good"},{"Status":"Available","Value":"ecs.expensive"},
							{"Status":"Available","Value":"ecs.expensive-two"},{"Status":"Available","Value":"ecs.expensive-three"},
							{"Status":"Available","Value":"ecs.failed"},{"Status":"Available","Value":"ecs.no-disk"},
							{"Status":"Available","Value":"ecs.good"},{"Status":"SoldOut","Value":"ecs.sold"},
							{"Status":"Available","Value":"ecs.not-requested"}]}}]}},
					{"ZoneId":"ap-southeast-1b","Status":"Available","AvailableResources":{"AvailableResource":[
						{"Type":"InstanceType","SupportedResources":{"SupportedResource":[{"Status":"Available","Value":"ecs.good"}]}}]}}
				]}}`
			}
			if params.Get("ZoneId") != zone || params.Get("DestinationResource") != "SystemDisk" {
				t.Errorf("unexpected inventory request: %v", params)
			}
			diskMax := 200
			if params.Get("InstanceType") == "ecs.no-disk" {
				diskMax = 30
			}
			return 200, fmt.Sprintf(`{"AvailableZones":{"AvailableZone":[{"ZoneId":%q,"Status":"Available",
				"AvailableResources":{"AvailableResource":[{"Type":"SystemDisk","SupportedResources":{"SupportedResource":[
					{"Status":"Available","Value":"cloud_essd","Min":20,"Max":%d}]}}]}}]}}`, zone, diskMax)
		case "DescribePrice":
			quoted.Add(1)
			concurrent := active.Add(1)
			for current := maximum.Load(); concurrent > current && !maximum.CompareAndSwap(current, concurrent); current = maximum.Load() {
			}
			defer active.Add(-1)
			time.Sleep(5 * time.Millisecond)
			for name, want := range map[string]string{
				"PriceUnit": "Hour", "Period": "1", "ZoneId": zone, "ImageId": "m-image",
				"SystemDisk.Category": "cloud_essd", "SystemDisk.Size": "80",
				"InternetChargeType": "PayByTraffic", "InternetMaxBandwidthOut": "5",
			} {
				if params.Get(name) != want {
					t.Errorf("%s = %q, want %q", name, params.Get(name), want)
				}
			}
			switch params.Get("InstanceType") {
			case "ecs.good":
				return 200, `{"PriceInfo":{"Price":{"TradePrice":0.4116,"DetailInfos":{"DetailInfo":[{"Resource":"instanceType","TradePrice":0.3},{"Resource":"systemDisk","TradePrice":0.1116}]}}}}`
			case "ecs.expensive", "ecs.expensive-two", "ecs.expensive-three":
				return 200, `{"PriceInfo":{"Price":{"TradePrice":0.9}}}`
			case "ecs.failed":
				return 500, `{"Code":"InternalError","Message":"unexpected"}`
			}
		}
		t.Errorf("unexpected action %s", action)
		return 400, `{"Code":"Unexpected"}`
	})
	pool := model.Pool{
		InstanceTypes: []string{"ecs.good", "ecs.expensive", "ecs.expensive-two", "ecs.expensive-three", "ecs.failed", "ecs.no-disk", "ecs.sold"},
		Pricing:       model.Pricing{MaxHourlyPrice: 0.7},
		SystemDisk:    model.Disk{Type: "cloud_essd", SizeGB: 80},
		BandwidthMbps: 5,
	}
	region := model.Region{Name: "ap-southeast-1", ImageID: "m-image", VPCID: "vpc-net", SecurityGroupID: "sg-default", Subnets: map[string]string{zone: "vsw-a"}}
	offers, err := c.Offers(t.Context(), pool, region)
	if err == nil || !strings.Contains(err.Error(), "ecs.failed") || quoted.Load() != 5 || maximum.Load() > quoteConcurrency {
		t.Fatalf("unexpected partial result: quotes=%d concurrency=%d error=%v", quoted.Load(), maximum.Load(), err)
	}
	want := model.Offer{Region: region.Name, Zone: zone, SubnetID: "vsw-a", Type: "ecs.good", SpotMaxPrice: "0.588",
		HourlyPrice: 0.4116, ImageID: region.ImageID, VPCID: region.VPCID, SecurityGroupID: region.SecurityGroupID,
		Disk: pool.SystemDisk, BandwidthMbps: pool.BandwidthMbps}
	if !reflect.DeepEqual(offers, []model.Offer{want}) {
		t.Fatalf("offers = %+v, want %+v", offers, want)
	}
}

func TestCreatePreservesRequestAfterAmbiguousResponse(t *testing.T) {
	var requests []url.Values
	c := mockClient(t, func(action string, params url.Values) (int, string) {
		if action != "RunInstances" {
			t.Errorf("unexpected action %s", action)
		}
		requests = append(requests, params)
		if len(requests) == 1 {
			return 500, `{"Code":"InternalError"}`
		}
		return 200, `{"InstanceIdSets":{"InstanceIdSet":["i-created"]}}`
	})
	req := purchaseRequest()
	if id, err := c.Create(t.Context(), req); id != "" || err == nil || errors.Is(err, model.ErrCapacity) || errors.Is(err, model.ErrRejected) {
		t.Fatalf("first Create = %q, %v, want ambiguous error", id, err)
	}
	if id, err := c.Create(t.Context(), req); id != "i-created" || err != nil {
		t.Fatalf("second Create = %q, %v", id, err)
	}
	if len(requests) != 2 || !reflect.DeepEqual(requests[0], requests[1]) {
		t.Fatal("purchase parameters changed during retry")
	}
	for name, expected := range map[string]string{
		"Amount": "1", "ZoneId": req.Offer.Zone, "VSwitchId": req.Offer.SubnetID, "ClientToken": req.Token,
		"ImageId": req.Offer.ImageID, "SecurityGroupId": req.Offer.SecurityGroupID, "InstanceType": req.Offer.Type,
		"InstanceChargeType": "PostPaid", "SpotStrategy": "SpotWithPriceLimit", "SpotPriceLimit": "0.600",
		"SpotInterruptionBehavior": "Terminate", "SystemDisk.Category": "cloud_essd", "SystemDisk.Size": "80",
		"Tag.1.Key": tagOwner, "Tag.1.Value": req.Owner, "Tag.2.Key": tagPool, "Tag.2.Value": req.Pool,
		"Tag.3.Key": tagLease, "Tag.3.Value": req.Token, "Tag.4.Key": tagExpires,
		"Tag.4.Value": strconv.FormatInt(req.Expires.Unix(), 10),
	} {
		if got := requests[0].Get(name); got != expected {
			t.Errorf("%s = %q, want %q", name, got, expected)
		}
	}
}

func TestCreateClassifiesOnlyDefinitiveFailures(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
		want   error
	}{
		{403, "OperationDenied.NoStock", model.ErrCapacity},
		{403, "Zone.NotOnSale", model.ErrCapacity},
		{403, "QuotaExceed.DiskCapacity", model.ErrRejected},
		{400, "InvalidSpotPriceLimit.LowerThanPublicPrice", model.ErrRejected},
		{404, "InvalidImageId.NotFound", model.ErrRejected},
		{403, "IdempotentProcessing", nil},
		{403, "IdempotentParameterMismatch", nil},
		{429, "Throttling.Resource", nil},
		{400, "InternalError", nil},
		{500, "OperationDenied.NoStock", nil},
		{200, "", nil},
	} {
		t.Run(fmt.Sprintf("%d_%s", tc.status, tc.code), func(t *testing.T) {
			c := mockClient(t, func(_ string, _ url.Values) (int, string) {
				return tc.status, fmt.Sprintf(`{"RequestId":"req-id","Code":%q}`, tc.code)
			})
			id, err := c.Create(t.Context(), purchaseRequest())
			if id != "" || err == nil || (tc.want != nil && !errors.Is(err, tc.want)) ||
				(tc.want == nil && (errors.Is(err, model.ErrCapacity) || errors.Is(err, model.ErrRejected))) {
				t.Fatalf("Create = %q, %v, expected classification %v", id, err, tc.want)
			}
		})
	}
}

func purchaseRequest() model.Request {
	return model.Request{
		Owner: "owner", Pool: "pool", Token: "lease-token", Expires: time.Unix(1800000000, 0),
		Offer: model.Offer{Region: "ap-southeast-1", Zone: "ap-southeast-1a", Type: "ecs.c7.2xlarge", ImageID: "m-image",
			VPCID: "vpc-net", SubnetID: "vsw-zone", SecurityGroupID: "sg-default", SpotMaxPrice: "0.600",
			Disk: model.Disk{Type: "cloud_essd", SizeGB: 80}},
	}
}

func TestListPaginatesAndVerifiesCurrentOwner(t *testing.T) {
	c := mockClient(t, func(action string, params url.Values) (int, string) {
		switch action {
		case "ListTagResources":
			if params.Get("ResourceType") != "instance" || params.Get("Tag.1.Key") != tagOwner || params.Get("Tag.1.Value") != "owner" {
				t.Errorf("invalid owner filter: %v", params)
			}
			if params.Get("NextToken") == "" {
				return 200, tagPage("next", "i-first", "i-stale")
			}
			if params.Get("NextToken") == "next" {
				return 200, tagPage("", "i-first", "i-second")
			}
		case "DescribeInstances":
			switch params.Get("InstanceIds") {
			case `["i-first","i-stale"]`:
				return 200, `{"Instances":{"Instance":[` + taggedInstance("i-first", "owner", "Running", "1800000000") + `,` + taggedInstance("i-stale", "other", "Running", "1800000000") + `,` + taggedInstance("i-unrequested", "owner", "Running", "1800000000") + `]}}`
			case `["i-second"]`:
				return 200, `{"Instances":{"Instance":[` + taggedInstance("i-second", "owner", "Stopped", "invalid") + `]}}`
			}
		}
		t.Errorf("unexpected %s request: %v", action, params)
		return 400, `{"Code":"Unexpected"}`
	})
	items, err := c.List(t.Context(), "ap-southeast-1", "owner")
	want := []model.Instance{
		{ID: "i-first", Owner: "owner", Region: "ap-southeast-1", State: "RUNNING", Pool: "pool", Token: "lease", Expires: time.Unix(1800000000, 0).UTC()},
		{ID: "i-second", Owner: "owner", Region: "ap-southeast-1", State: "STOPPED", Pool: "pool", Token: "lease"},
	}
	if err != nil || !reflect.DeepEqual(items, want) {
		t.Fatalf("List = %+v, %v, want %+v", items, err, want)
	}
}

func tagPage(next string, ids ...string) string {
	var tags []string
	for _, id := range ids {
		tags = append(tags, fmt.Sprintf(`{"ResourceId":%q,"ResourceType":"instance","TagKey":"spot-ci-owner","TagValue":"owner"}`, id))
	}
	return fmt.Sprintf(`{"NextToken":%q,"TagResources":{"TagResource":[%s]}}`, next, strings.Join(tags, ","))
}

func taggedInstance(id, owner, state, expires string) string {
	return fmt.Sprintf(`{"InstanceId":%q,"RegionId":"ap-southeast-1","Status":%q,"Tags":{"Tag":[
		{"TagKey":"spot-ci-owner","TagValue":%q},{"TagKey":"spot-ci-pool","TagValue":"pool"},
		{"TagKey":"spot-ci-lease","TagValue":"lease"},{"TagKey":"spot-ci-expires","TagValue":%q}]}}`, id, state, owner, expires)
}

func TestTerminateIsIdempotent(t *testing.T) {
	var calls int
	c := mockClient(t, func(action string, params url.Values) (int, string) {
		if action != "DeleteInstance" || params.Get("Force") != "true" || params.Get("InstanceId") != "i-delete" {
			t.Errorf("unexpected delete request: %s %v", action, params)
		}
		calls++
		switch calls {
		case 1:
			return 200, `{"RequestId":"req"}`
		case 2:
			return 404, `{"Code":"InvalidInstanceId.NotFound"}`
		default:
			return 403, `{"Code":"InvalidOperation.DeletionProtection"}`
		}
	})
	for i := range 3 {
		if err := c.Terminate(t.Context(), "ap-southeast-1", "i-delete"); (err == nil) != (i < 2) {
			t.Fatalf("Terminate attempt %d: %v", i+1, err)
		}
	}
}

func TestExecuteWaitsForTheTargetAndDecodesOutput(t *testing.T) {
	script := "#!/bin/sh\nprintf 'out\\n'\nprintf 'err\\n' >&2\n"
	var polls int
	c := mockClient(t, func(action string, params url.Values) (int, string) {
		switch action {
		case "RunCommand":
			decoded, err := base64.StdEncoding.DecodeString(params.Get("CommandContent"))
			if err != nil || string(decoded) != strings.Replace(script, "\n", "\nexec 2>&1\n", 1) {
				t.Error("Cloud Assistant did not receive the preserved shell script with combined output")
			}
			for name, value := range map[string]string{"InstanceId.1": "i-target", "Type": "RunShellScript", "Username": "root", "KeepCommand": "false", "ContentEncoding": "Base64"} {
				if params.Get(name) != value {
					t.Errorf("invalid RunCommand option %s", name)
				}
			}
			return 200, `{"InvokeId":"t-invocation"}`
		case "DescribeInvocationResults":
			if params.Get("InvokeId") != "t-invocation" || params.Get("InstanceId") != "i-target" || params.Get("ContentEncoding") != "Base64" {
				t.Errorf("unexpected poll request: %v", params)
			}
			polls++
			switch polls {
			case 1:
				return 200, invocationPage(map[string]any{"InstanceId": "i-other", "InvocationStatus": "Success", "ExitCode": 0})
			case 2:
				return 200, invocationPage(map[string]any{"InstanceId": "i-target", "InvocationStatus": "Running"})
			default:
				return 200, invocationPage(map[string]any{"InstanceId": "i-target", "InvocationStatus": "Success", "ExitCode": 0,
					"Output": base64.StdEncoding.EncodeToString([]byte("out\nerr\n"))})
			}
		}
		t.Errorf("unexpected action %s", action)
		return 400, `{"Code":"Unexpected"}`
	})
	output, err := c.Execute(t.Context(), "ap-southeast-1", "i-target", script)
	if err != nil || output != "out\nerr\n" || polls != 3 {
		t.Fatalf("Execute = %q, %v, after %d polls", output, err, polls)
	}
}

func TestExecuteFailureRedactsAllCommandData(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		response string
	}{
		{"nonzero", 200, invocationPage(map[string]any{"InstanceId": "i-target", "InvocationStatus": "Failed", "ExitCode": 23, "Output": "secret-output"})},
		{"no exit code", 200, invocationPage(map[string]any{"InstanceId": "i-target", "InvocationStatus": "Success", "Output": "secret-output"})},
		{"truncated", 200, invocationPage(map[string]any{"InstanceId": "i-target", "InvocationStatus": "Success", "ExitCode": 0, "Dropped": 1, "Output": "secret-output"})},
		{"invalid base64", 200, invocationPage(map[string]any{"InstanceId": "i-target", "InvocationStatus": "Success", "ExitCode": 0, "Output": "secret-output"})},
		{"unexpected state", 200, invocationPage(map[string]any{"InstanceId": "i-target", "InvocationStatus": "secret-output"})},
		{"OpenAPI error", 403, `{"Code":"secret-script","Message":"secret-output"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := mockClient(t, func(action string, _ url.Values) (int, string) {
				if action == "RunCommand" {
					return 200, `{"InvokeId":"t-invocation"}`
				}
				return tc.status, tc.response
			})
			output, err := c.Execute(t.Context(), "ap-southeast-1", "i-target", "echo secret-script")
			if output != "" || err == nil || strings.Contains(err.Error(), "secret-") {
				t.Fatal("command failure incorrectly exposed data or returned success")
			}
		})
	}
}

func TestExecuteHonorsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := mockClient(t, func(action string, _ url.Values) (int, string) {
		if action == "RunCommand" {
			return 200, `{"InvokeId":"t-invocation"}`
		}
		cancel()
		return 200, `{"Invocation":{"InvocationResults":{"InvocationResult":[]}}}`
	})
	if output, err := c.Execute(ctx, "ap-southeast-1", "i-target", "true"); output != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute = %q, %v", output, err)
	}
}

func invocationPage(result map[string]any) string {
	encoded, _ := json.Marshal(result)
	return `{"Invocation":{"InvocationResults":{"InvocationResult":[` + string(encoded) + `]}}}`
}

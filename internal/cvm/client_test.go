package cvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	sdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cvm/v20170312"

	"spot-ci-runner/internal/model"
)

const testRegion = "ap-shanghai"

type route func(*http.Request) (*http.Response, error)

func (r route) RoundTrip(req *http.Request) (*http.Response, error) { return r(req) }

func mockClient(t *testing.T, transport route, regions ...string) *Client {
	t.Helper()
	client, err := New(common.NewCredential("mock-id", "mock-key"))
	if err != nil {
		t.Fatal(err)
	}
	for _, region := range regions {
		regional, err := client.regionalClient(region)
		if err != nil {
			t.Fatal(err)
		}
		regional.WithHttpTransport(transport)
	}
	return client
}

func readBody[T any](t *testing.T, req *http.Request, region string) (T, error) {
	t.Helper()
	defer req.Body.Close()
	if got := req.Header.Get("X-TC-Region"); got != region {
		t.Errorf("X-TC-Region = %q, want %q", got, region)
	}
	var payload T
	err := json.NewDecoder(req.Body).Decode(&payload)
	if err != nil {
		t.Errorf("decode request: %v", err)
	}
	return payload, err
}

func reply(payload string) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(payload)),
	}, nil
}

func apiError(code string) (*http.Response, error) {
	return reply(fmt.Sprintf(`{"Response":{"Error":{"Code":%q,"Message":"mock error"},"RequestId":"req-error"}}`, code))
}

func fixture() (model.Pool, model.Region) {
	return model.Pool{
		InstanceTypes: []string{"S5.MEDIUM4", "S5.LARGE8"}, SystemDisk: model.Disk{Type: "CLOUD_SSD", SizeGB: 60},
		Pricing: model.Pricing{MaxHourlyPrice: 0.125}, BandwidthMbps: 5,
	}, model.Region{
		Name: testRegion, ImageID: "img-mock", VPCID: "vpc-mock", SecurityGroupID: "sg-mock",
		Subnets: map[string]string{"ap-shanghai-2": "subnet-two", "ap-shanghai-3": "subnet-three"},
	}
}

func filterMap(filters []*sdk.Filter) map[string][]string {
	out := make(map[string][]string)
	for _, f := range filters {
		for _, v := range f.Values {
			out[value(f.Name)] = append(out[value(f.Name)], value(v))
		}
	}
	return out
}

func TestOffers(t *testing.T) {
	pool, region := fixture()
	var requests, retried atomic.Int32
	client := mockClient(t, func(req *http.Request) (*http.Response, error) {
		switch req.Header.Get("X-TC-Action") {
		case "DescribeZoneInstanceConfigInfos":
			body, err := readBody[sdk.DescribeZoneInstanceConfigInfosRequest](t, req, testRegion)
			if err != nil {
				return nil, err
			}
			want := map[string][]string{
				"instance-charge-type": {"SPOTPAID"},
				"zone":                 {"ap-shanghai-2", "ap-shanghai-3"},
				"instance-type":        {"S5.LARGE8", "S5.MEDIUM4"},
			}
			if got := filterMap(body.Filters); !reflect.DeepEqual(got, want) {
				t.Errorf("inventory filters = %#v, want %#v", got, want)
			}
			return reply(`{"Response":{"InstanceTypeQuotaSet":[
				{"Zone":"ap-shanghai-2","InstanceType":"S5.MEDIUM4","InstanceChargeType":"SPOTPAID","Status":"SELL","Price":{"UnitPriceDiscount":0.001}},
				{"Zone":"ap-shanghai-2","InstanceType":"S5.MEDIUM4","InstanceChargeType":"SPOTPAID","Status":"SELL"},
				{"Zone":"ap-shanghai-3","InstanceType":"S5.MEDIUM4","InstanceChargeType":"SPOTPAID","Status":"SELL"},
				{"Zone":"ap-shanghai-3","InstanceType":"S5.LARGE8","InstanceChargeType":"SPOTPAID","Status":"SOLD_OUT"},
				{"Zone":"ap-shanghai-2","InstanceType":"S5.LARGE8","InstanceChargeType":"POSTPAID_BY_HOUR","Status":"SELL"},
				{"Zone":"ap-shanghai-2","InstanceType":"S5.LARGE8","InstanceChargeType":"SPOTPAID","Status":"SELL","StatusCategory":"WithoutStock"},
				{"Zone":"ap-shanghai-4","InstanceType":"S5.LARGE8","InstanceChargeType":"SPOTPAID","Status":"SELL"},
				{"Zone":"ap-shanghai-2","InstanceType":"S6.MEDIUM4","InstanceChargeType":"SPOTPAID","Status":"SELL"}
			]}}`)
		case "InquiryPriceRunInstances":
			requests.Add(1)
			body, err := readBody[sdk.InquiryPriceRunInstancesRequest](t, req, testRegion)
			if err != nil {
				return nil, err
			}
			zone := value(body.Placement.Zone)
			if value(body.InstanceChargeType) != "SPOTPAID" || value(body.InstanceCount) != 1 ||
				value(body.InstanceType) != "S5.MEDIUM4" || value(body.ImageId) != "img-mock" ||
				value(body.SystemDisk.DiskType) != "CLOUD_SSD" || value(body.SystemDisk.DiskSize) != 60 ||
				value(body.VirtualPrivateCloud.VpcId) != "vpc-mock" ||
				value(body.VirtualPrivateCloud.SubnetId) != region.Subnets[zone] ||
				len(body.SecurityGroupIds) != 1 || value(body.SecurityGroupIds[0]) != "sg-mock" ||
				value(body.InternetAccessible.InternetChargeType) != "BANDWIDTH_POSTPAID_BY_HOUR" ||
				value(body.InternetAccessible.InternetMaxBandwidthOut) != 5 || body.InternetAccessible.PublicIpAssigned != nil ||
				value(body.InstanceMarketOptions.MarketType) != "spot" ||
				value(body.InstanceMarketOptions.SpotOptions.SpotInstanceType) != "one-time" ||
				value(body.InstanceMarketOptions.SpotOptions.MaxPrice) != "0.125" {
				t.Errorf("unexpected inquiry: %s", body.ToJsonString())
			}
			switch zone {
			case "ap-shanghai-2":
				if retried.Add(1) == 1 {
					return apiError("RequestLimitExceeded.GlobalRegionUinLimitExceeded")
				}
				return reply(`{"Response":{"Price":{"InstancePrice":{"ChargeUnit":"HOUR","UnitPrice":0.4,"UnitPriceDiscount":0.11},
					"BandwidthPrice":{"ChargeUnit":"HOUR","UnitPrice":0.1,"UnitPriceDiscount":0.02}}}}`)
			case "ap-shanghai-3":
				return apiError("FailedOperation.InquiryPriceFailed")
			}
		}
		return nil, fmt.Errorf("unexpected API call %s", req.Header.Get("X-TC-Action"))
	}, testRegion)

	got, err := client.Offers(t.Context(), pool, region)
	if err == nil || !strings.Contains(err.Error(), "ap-shanghai-3/S5.MEDIUM4") {
		t.Fatalf("want partial quote error for zone 3, got %v", err)
	}
	if len(got) != 1 || got[0].Zone != "ap-shanghai-2" || math.Abs(got[0].HourlyPrice-0.13) > 1e-9 ||
		got[0].Disk != pool.SystemDisk || got[0].SubnetID != "subnet-two" || got[0].SpotMaxPrice != "0.125" {
		t.Fatalf("unexpected offers: %+v", got)
	}
	if requests.Load() != 3 || retried.Load() != 2 {
		t.Fatalf("quote attempts = %d, attempts for zone 2 = %d", requests.Load(), retried.Load())
	}
}

func TestHourlyQuote(t *testing.T) {
	hour := func(discount, list *float64) *sdk.ItemPrice {
		return &sdk.ItemPrice{ChargeUnit: new("HOUR"), UnitPrice: list, UnitPriceDiscount: discount}
	}
	for _, tc := range []struct {
		name      string
		price     *sdk.Price
		bandwidth int64
		want      float64
		wantErr   bool
	}{
		{"undiscounted private runner", &sdk.Price{InstancePrice: hour(nil, new(0.4))}, 0, 0.4, false},
		{"explicit zero bandwidth fee", &sdk.Price{InstancePrice: hour(new(0.2), new(0.4)), BandwidthPrice: hour(new(0.0), new(0.5))}, 5, 0.2, false},
		{"exact decimal sum", &sdk.Price{InstancePrice: hour(new(0.1), nil), BandwidthPrice: hour(new(0.2), nil)}, 5, 0.3, false},
		{"missing public bandwidth fee", &sdk.Price{InstancePrice: hour(new(0.2), nil)}, 5, 0, true},
		{"nonhourly network", &sdk.Price{InstancePrice: hour(new(0.2), nil), BandwidthPrice: &sdk.ItemPrice{ChargeUnit: new("GB"), UnitPrice: new(0.5)}}, 5, 0, true},
		{"zero instance quote", &sdk.Price{InstancePrice: hour(new(0.0), new(0.4))}, 0, 0, true},
		{"missing rate", &sdk.Price{InstancePrice: hour(nil, nil)}, 0, 0, true},
		{"nonfinite rate", &sdk.Price{InstancePrice: hour(new(math.Inf(1)), nil)}, 0, 0, true},
		{"no quote", nil, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, perGB, err := quotedRates(tc.price, model.Offer{BandwidthMbps: tc.bandwidth})
			if perGB != 0 || got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("got (%v, %v), want (%v, error=%t)", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestQuoteConcurrencyIsSharedAcrossRegions(t *testing.T) {
	const secondRegion = "ap-tokyo"
	_, region := fixture()
	var active, peak atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 2*quoteWorkers)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	client := mockClient(t, func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		n := active.Add(1)
		defer active.Add(-1)
		for previous := peak.Load(); n > previous; previous = peak.Load() {
			if peak.CompareAndSwap(previous, n) {
				break
			}
		}
		started <- struct{}{}
		select {
		case <-release:
			return reply(`{"Response":{"Price":{"InstancePrice":{"UnitPriceDiscount":0.1,"ChargeUnit":"HOUR"}}}}`)
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
	}, region.Name, secondRegion)
	results := make(chan error, 2*quoteWorkers)
	for _, regionName := range []string{region.Name, secondRegion} {
		regional, err := client.regionalClient(regionName)
		if err != nil {
			t.Fatal(err)
		}
		for range quoteWorkers {
			go func() {
				offer := testLease().Offer
				offer.Region = regionName
				offer.BandwidthMbps = 0
				_, err := client.quote(ctx, regional, offer)
				results <- err
			}()
		}
	}
	for range quoteWorkers {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("quote workers failed to start")
		}
	}
	select {
	case <-started:
		t.Error("started more than four simultaneous quote requests")
	case <-time.After(2 * client.quotes.interval):
	}
	close(release)
	for range 2 * quoteWorkers {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if got := peak.Load(); got != quoteWorkers {
		t.Fatalf("peak quote concurrency = %d, want %d", got, quoteWorkers)
	}
}

func testLease() model.Request {
	pool, region := fixture()
	return model.Request{
		Owner: "test-owner", Pool: "test-pool", Token: "test-lease", Expires: time.Unix(1800000000, 123),
		Offer: model.Offer{
			Region: region.Name, Zone: "ap-shanghai-2", Type: pool.InstanceTypes[0], ImageID: region.ImageID,
			VPCID: region.VPCID, SubnetID: "subnet-two", SecurityGroupID: region.SecurityGroupID,
			SpotMaxPrice: "0.125", HourlyPrice: 0.1, Disk: pool.SystemDisk, BandwidthMbps: pool.BandwidthMbps,
		},
	}
}

func TestCreateRepeatsExactPayloadAfterAmbiguousFailure(t *testing.T) {
	lease := testLease()
	var bodies []string
	client := mockClient(t, func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("X-TC-Action"); got != "RunInstances" {
			t.Errorf("action = %q, want RunInstances", got)
		}
		body, err := readBody[sdk.RunInstancesRequest](t, req, testRegion)
		if err != nil {
			return nil, err
		}
		bodies = append(bodies, body.ToJsonString())
		if len(bodies) == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		want := map[string]string{
			"spot-ci-owner": "test-owner", "spot-ci-pool": "test-pool",
			"spot-ci-lease": "test-lease", "spot-ci-expires": "1800000000",
		}
		got := make(map[string]string)
		if len(body.TagSpecification) == 1 {
			for _, tag := range body.TagSpecification[0].Tags {
				got[value(tag.Key)] = value(tag.Value)
			}
		}
		if !reflect.DeepEqual(got, want) || value(body.TagSpecification[0].ResourceType) != "instance" {
			t.Errorf("unexpected tag specification: %s", body.ToJsonString())
		}
		if value(body.ClientToken) != "test-lease" || value(body.InstanceChargeType) != "SPOTPAID" ||
			value(body.InstanceCount) != 1 || value(body.Placement.Zone) != "ap-shanghai-2" ||
			value(body.InstanceType) != "S5.MEDIUM4" || value(body.ImageId) != "img-mock" ||
			value(body.VirtualPrivateCloud.VpcId) != "vpc-mock" || value(body.VirtualPrivateCloud.SubnetId) != "subnet-two" ||
			len(body.SecurityGroupIds) != 1 || value(body.SecurityGroupIds[0]) != "sg-mock" ||
			value(body.SystemDisk.DiskSize) != 60 || value(body.SystemDisk.DiskType) != "CLOUD_SSD" ||
			value(body.InternetAccessible.InternetMaxBandwidthOut) != 5 || !value(body.InternetAccessible.PublicIpAssigned) ||
			value(body.InstanceMarketOptions.SpotOptions.MaxPrice) != "0.125" {
			t.Errorf("unexpected purchase: %s", body.ToJsonString())
		}
		return reply(`{"Response":{"InstanceIdSet":["ins-mock"],"RequestId":"req-create"}}`)
	}, testRegion)

	_, err := client.Create(t.Context(), lease)
	if err == nil || errors.Is(err, model.ErrCapacity) || errors.Is(err, model.ErrRejected) {
		t.Fatalf("expected ambiguous error, got %v", err)
	}
	if id, err := client.Create(t.Context(), lease); err != nil || id != "ins-mock" {
		t.Fatalf("second create = (%q, %v)", id, err)
	}
	if len(bodies) != 2 || bodies[0] != bodies[1] {
		t.Fatalf("create payload changed or was retried unexpectedly: %v", bodies)
	}
}

func TestCreateClassifiesOnlyDefinitiveFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"InvalidParameterValue.InsufficientOffering", model.ErrCapacity},
		{"ResourceInsufficient.SpecifiedInstanceType", model.ErrCapacity},
		{"ResourcesSoldOut.SpecifiedInstanceType", model.ErrCapacity},
		{"InvalidParameterValue.InsufficientPrice", model.ErrRejected},
		{"LimitExceeded.SpotQuota", model.ErrRejected},
		{"UnauthorizedOperation.PermissionDenied", model.ErrRejected},
		{"InvalidImageId.NotFound", model.ErrRejected},
		{"RequestLimitExceeded", nil},
		{"InternalError.TradeUnknownError", nil},
		{"ResourceInsufficient.NewError", nil},
		{"InvalidParameterValue.NewError", nil},
		{"IdempotentParameterMismatch", nil},
		{"empty instance set", nil},
		{"multiple instances", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := mockClient(t, func(req *http.Request) (*http.Response, error) {
				defer req.Body.Close()
				switch tc.name {
				case "empty instance set":
					return reply(`{"Response":{"InstanceIdSet":[],"RequestId":"req-empty"}}`)
				case "multiple instances":
					return reply(`{"Response":{"InstanceIdSet":["ins-one","ins-two"]}}`)
				default:
					return apiError(tc.name)
				}
			}, testRegion)
			id, err := client.Create(t.Context(), testLease())
			if id != "" || err == nil {
				t.Fatalf("got (%q, %v), want error", id, err)
			}
			if tc.want != nil && !errors.Is(err, tc.want) ||
				tc.want == nil && (errors.Is(err, model.ErrCapacity) || errors.Is(err, model.ErrRejected)) {
				t.Fatalf("got %v, want sentinel %v", err, tc.want)
			}
		})
	}
}

func TestListPaginatesAndChecksOwner(t *testing.T) {
	var offsets []int64
	client := mockClient(t, func(req *http.Request) (*http.Response, error) {
		if got := req.Header.Get("X-TC-Action"); got != "DescribeInstances" {
			t.Errorf("action = %q, want DescribeInstances", got)
		}
		body, err := readBody[sdk.DescribeInstancesRequest](t, req, testRegion)
		if err != nil {
			return nil, err
		}
		want := map[string][]string{"tag:spot-ci-owner": {"test-owner"}}
		if value(body.Limit) != 100 || !reflect.DeepEqual(filterMap(body.Filters), want) {
			t.Errorf("unexpected list request: %s", body.ToJsonString())
		}
		offsets = append(offsets, value(body.Offset))
		switch value(body.Offset) {
		case 0:
			return reply(`{"Response":{"TotalCount":5,"InstanceSet":[
				{"InstanceId":"ins-running","InstanceState":"RUNNING","Tags":[
					{"Key":"spot-ci-owner","Value":"test-owner"},{"Key":"spot-ci-pool","Value":"test-pool"},
					{"Key":"spot-ci-lease","Value":"test-lease"},{"Key":"spot-ci-expires","Value":"1800000000"}]},
				{"InstanceId":"ins-other","Tags":[{"Key":"spot-ci-owner","Value":"someone-else"}]}
			]}}`)
		case 2:
			return reply(`{"Response":{"TotalCount":5,"InstanceSet":[
				{"InstanceId":"ins-terminated","InstanceState":"TERMINATED","Tags":[
					{"Key":"spot-ci-owner","Value":"test-owner"},{"Key":"spot-ci-expires","Value":"invalid"}]},
				{"InstanceId":"ins-untagged"},
				{"InstanceId":"ins-running","InstanceState":"RUNNING","Tags":[{"Key":"spot-ci-owner","Value":"test-owner"}]}
			]}}`)
		default:
			return nil, fmt.Errorf("unexpected offset %d", value(body.Offset))
		}
	}, testRegion)

	got, err := client.List(t.Context(), testRegion, "test-owner")
	want := []model.Instance{
		{ID: "ins-running", Owner: "test-owner", Pool: "test-pool", Token: "test-lease", Region: testRegion,
			State: "RUNNING", Expires: time.Unix(1800000000, 0).UTC()},
		{ID: "ins-terminated", Owner: "test-owner", Region: testRegion, State: "TERMINATED"},
	}
	if err != nil || !slices.Equal(got, want) || !slices.Equal(offsets, []int64{0, 2}) {
		t.Fatalf("got %+v, %v with offsets %v, want %+v", got, err, offsets, want)
	}
}

func TestTerminate(t *testing.T) {
	for _, code := range []string{"", "InvalidInstanceId.NotFound", "ResourceNotFound.InvalidInstanceIdNotFound",
		"UnsupportedOperation.InstanceStateTerminated", "UnsupportedOperation.InstanceStateTerminating",
		"UnsupportedOperation.InstanceStatePending", "UnauthorizedOperation.PermissionDenied"} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			client := mockClient(t, func(req *http.Request) (*http.Response, error) {
				if got := req.Header.Get("X-TC-Action"); got != "TerminateInstances" {
					t.Errorf("action = %q, want TerminateInstances", got)
				}
				body, err := readBody[sdk.TerminateInstancesRequest](t, req, testRegion)
				if err != nil {
					return nil, err
				}
				if len(body.InstanceIds) != 1 || value(body.InstanceIds[0]) != "ins-mock" ||
					body.ReleaseAddress != nil || body.ReleasePrepaidDataDisks != nil {
					t.Errorf("unexpected termination request: %s", body.ToJsonString())
				}
				if code != "" {
					return apiError(code)
				}
				return reply(`{"Response":{"RequestId":"req-terminate"}}`)
			}, testRegion)

			wantErr := code == "UnsupportedOperation.InstanceStatePending" || code == "UnauthorizedOperation.PermissionDenied"
			if err := client.Terminate(t.Context(), testRegion, "ins-mock"); (err != nil) != wantErr {
				t.Fatalf("Terminate error = %v, want error=%t", err, wantErr)
			}
		})
	}
}

func TestRequestLimitCancelsWhileWaiting(t *testing.T) {
	limit := newRequestLimit(1, 1)
	limit.next = time.Now().Add(time.Hour)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	_, err := callAPI(ctx, limit, "", func(context.Context, string) (string, error) {
		t.Error("dispatched request after cancellation")
		return "", nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want context deadline exceeded", err)
	}
}

func TestTrafficBilling(t *testing.T) {
	pool, region := fixture()
	pool.BandwidthMbps, pool.InternetBilling = 20, model.BillingTraffic
	check := func(net *sdk.InternetAccessible) {
		t.Helper()
		if net == nil || value(net.InternetChargeType) != "TRAFFIC_POSTPAID_BY_HOUR" || value(net.InternetMaxBandwidthOut) != 20 || !value(net.PublicIpAssigned) {
			t.Errorf("unexpected traffic network: %+v", net)
		}
	}
	client := mockClient(t, func(req *http.Request) (*http.Response, error) {
		switch req.Header.Get("X-TC-Action") {
		case "DescribeZoneInstanceConfigInfos":
			req.Body.Close()
			return reply(`{"Response":{"InstanceTypeQuotaSet":[{"Zone":"ap-shanghai-2","InstanceType":"S5.MEDIUM4","InstanceChargeType":"SPOTPAID","Status":"SELL"}]}}`)
		case "InquiryPriceRunInstances":
			body, err := readBody[sdk.InquiryPriceRunInstancesRequest](t, req, testRegion)
			if err != nil {
				return nil, err
			}
			check(body.InternetAccessible)
			return reply(`{"Response":{"Price":{"InstancePrice":{"ChargeUnit":"HOUR","UnitPriceDiscount":0.11},"BandwidthPrice":{"ChargeUnit":"GB","UnitPrice":1.2,"UnitPriceDiscount":0.8}}}}`)
		case "RunInstances":
			body, err := readBody[sdk.RunInstancesRequest](t, req, testRegion)
			if err != nil {
				return nil, err
			}
			check(body.InternetAccessible)
			return reply(`{"Response":{"InstanceIdSet":["ins-mock"]}}`)
		}
		return nil, fmt.Errorf("unexpected API call")
	}, testRegion)
	offers, err := client.Offers(t.Context(), pool, region)
	if err != nil || len(offers) != 1 || offers[0].HourlyPrice != 0.11 || offers[0].TrafficPricePerGB != 0.8 {
		t.Fatalf("offers %+v: %v", offers, err)
	}
	lease := testLease()
	lease.Offer = offers[0]
	if id, err := client.Create(t.Context(), lease); err != nil || id != "ins-mock" {
		t.Fatalf("create %q: %v", id, err)
	}
	price := &sdk.Price{InstancePrice: &sdk.ItemPrice{ChargeUnit: new("HOUR"), UnitPrice: new(0.11)}}
	for _, network := range []*sdk.ItemPrice{nil, price.InstancePrice, {ChargeUnit: new("GB"), UnitPrice: new(-0.1)}} {
		price.BandwidthPrice = network
		if _, _, err := quotedRates(price, lease.Offer); err == nil {
			t.Fatalf("accepted invalid traffic price %+v", network)
		}
	}
}

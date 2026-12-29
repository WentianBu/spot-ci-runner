// Package ecs implements the Alibaba Cloud ECS spot and Cloud Assistant APIs.
package ecs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/client"
	"github.com/alibabacloud-go/tea/dara"
	"github.com/alibabacloud-go/tea/tea"
)

const (
	quoteConcurrency = 4
	spotStrategy     = "SpotWithPriceLimit"
	spotDuration     = "1"
	internetCharge   = "PayByTraffic"
	tagOwner         = "spot-ci-owner"
	tagPool          = "spot-ci-pool"
	tagLease         = "spot-ci-lease"
	tagExpires       = "spot-ci-expires"
)

var regionID = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)+$`)

// Client connects to the ECS public OpenAPI. It is safe for concurrent use.
type Client struct {
	sdk          *openapi.Client
	quoteSlots   chan struct{}
	pollInterval time.Duration
}

// New accepts a RAM AccessKey or an STS AccessKey with its security token.
func New(accessKeyID, accessKeySecret, securityToken string) (*Client, error) {
	if accessKeyID == "" || accessKeySecret == "" {
		return nil, errors.New("ecs: both AccessKey ID and secret are required")
	}
	sdk, err := openapi.NewClient(&openapi.Config{
		AccessKeyId:     &accessKeyID,
		AccessKeySecret: &accessKeySecret,
		SecurityToken:   &securityToken,
		Endpoint:        new("ecs.aliyuncs.com"),
		EndpointSuffix:  new("aliyuncs.com"),
		ConnectTimeout:  new(5000),
		ReadTimeout:     new(15000),
		// The controller owns purchase retries and preserves the idempotency token.
		RetryOptions: &dara.RetryOptions{},
	})
	if err != nil {
		return nil, errors.New("ecs: could not initialize OpenAPI client")
	}
	return &Client{sdk: sdk, quoteSlots: make(chan struct{}, quoteConcurrency), pollInterval: 2 * time.Second}, nil
}

func (c *Client) call(ctx context.Context, action, region string, parameters map[string]string, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !regionID.MatchString(region) {
		return errors.New("ecs: invalid region ID")
	}
	endpoint := "ecs." + region + ".aliyuncs.com"
	switch region {
	case "cn-hangzhou", "cn-shanghai-finance-1", "cn-shenzhen-finance-1":
		endpoint = "ecs-cn-hangzhou.aliyuncs.com"
	}
	query := make(map[string]*string, len(parameters)+1)
	query["RegionId"] = &region
	request := &openapi.OpenApiRequest{EndpointOverride: &endpoint, Query: query}
	for name, value := range parameters {
		if name == "CommandContent" {
			// RPC accepts form-encoded parameters. Keep scripts out of the URL.
			request.Body = map[string]any{name: value}
		} else {
			query[name] = new(value)
		}
	}
	// The SDK clears its per-request RPC headers on the client value. Keep
	// that mutation local while sharing transport and static credentials.
	sdk := *c.sdk
	resp, err := sdk.CallApiWithCtx(ctx, &openapi.Params{
		Action: &action, Version: new("2014-05-26"), Protocol: new("HTTPS"), Pathname: new("/"),
		Method: new("POST"), AuthType: new("AK"), Style: new("RPC"), ReqBodyType: new("formData"), BodyType: new("json"),
	}, request, &dara.RuntimeOptions{})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var sdkErr *tea.SDKError
		if errors.As(err, &sdkErr) && sdkErr.StatusCode != nil {
			return &apiError{action: action, status: *sdkErr.StatusCode, code: tea.StringValue(sdkErr.Code)}
		}
		// SDK errors can contain the linked request and raw response.
		return fmt.Errorf("ecs %s: OpenAPI request failed", action)
	}
	// The SDK decodes its response envelope with UseNumber.
	code, _ := resp["statusCode"].(json.Number)
	status, err := code.Int64()
	if err != nil || status < 200 || status >= 300 {
		return fmt.Errorf("ecs %s: unexpected HTTP status", action)
	}
	if dst != nil {
		body, ok := resp["body"].(map[string]any)
		if !ok || len(body) == 0 {
			return fmt.Errorf("ecs %s: missing response body", action)
		}
		data, err := json.Marshal(body)
		if err != nil || json.Unmarshal(data, dst) != nil {
			return fmt.Errorf("ecs %s: invalid response body", action)
		}
	}
	return nil
}

type apiError struct {
	action string
	status int
	code   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("ecs %s: HTTP %d (%s)", e.action, e.status, e.code)
}

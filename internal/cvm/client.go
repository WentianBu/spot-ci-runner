// Package cvm implements the spot instance operations used by the scheduler.
package cvm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	sdkerrors "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
	sdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cvm/v20170312"
)

const (
	spotChargeType = "SPOTPAID"
	tagOwner       = "spot-ci-owner"
	tagPool        = "spot-ci-pool"
	tagLease       = "spot-ci-lease"
	tagExpires     = "spot-ci-expires"
	quoteWorkers   = 4
)

// Client shares SDK clients and request limits across regions.
type Client struct {
	credential common.CredentialIface
	regions    map[string]*sdk.Client
	mu         sync.Mutex

	inventory *requestLimit
	quotes    *requestLimit
	create    *requestLimit
	list      *requestLimit
	terminate *requestLimit
}

func New(credential common.CredentialIface) (*Client, error) {
	if credential == nil {
		return nil, errors.New("cvm: credential is required")
	}
	return &Client{
		credential: credential,
		regions:    make(map[string]*sdk.Client),
		inventory:  newRequestLimit(32, 4),
		quotes:     newRequestLimit(8, quoteWorkers),
		create:     newRequestLimit(8, 4),
		list:       newRequestLimit(32, 4),
		terminate:  newRequestLimit(8, 4),
	}, nil
}

func (c *Client) regionalClient(region string) (*sdk.Client, error) {
	if region == "" {
		return nil, errors.New("cvm: region is required")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if client := c.regions[region]; client != nil {
		return client, nil
	}
	cfg := profile.NewClientProfile()
	cfg.HttpProfile.ReqTimeout = 15
	cfg.DisableRegionBreaker = true
	client, err := sdk.NewClient(c.credential, region, cfg)
	if err != nil {
		return nil, fmt.Errorf("cvm: SDK client for %s: %w", region, err)
	}
	c.regions[region] = client
	return client, nil
}

type requestLimit struct {
	interval time.Duration
	pacer    chan struct{}
	next     time.Time // Protected by pacer.
	inFlight chan struct{}
}

func newRequestLimit(perSecond, concurrent int) *requestLimit {
	return &requestLimit{
		interval: time.Second / time.Duration(perSecond),
		pacer:    make(chan struct{}, 1),
		inFlight: make(chan struct{}, concurrent),
	}
}

func (l *requestLimit) waitForTurn(ctx context.Context) error {
	select {
	case l.pacer <- struct{}{}:
		defer func() { <-l.pacer }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := wait(ctx, time.Until(l.next)); err != nil {
		return err
	}
	l.next = time.Now().Add(l.interval)
	return nil
}

func wait(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func callAPI[Request, Response any](ctx context.Context, limit *requestLimit, request Request,
	send func(context.Context, Request) (Response, error),
) (Response, error) {
	var zero Response
	select {
	case limit.inFlight <- struct{}{}:
		defer func() { <-limit.inFlight }()
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	if err := limit.waitForTurn(ctx); err != nil {
		return zero, err
	}
	return send(ctx, request)
}

func readAPI[Request, Response any](ctx context.Context, limit *requestLimit, request Request,
	send func(context.Context, Request) (Response, error),
) (Response, error) {
	for _, delay := range []time.Duration{200 * time.Millisecond, 400 * time.Millisecond} {
		response, err := callAPI(ctx, limit, request, send)
		code := errorCode(err)
		if code != "RequestLimitExceeded" && !strings.HasPrefix(code, "RequestLimitExceeded.") {
			return response, err
		}
		if err := wait(ctx, delay); err != nil {
			return response, err
		}
	}
	return callAPI(ctx, limit, request, send)
}

func errorCode(err error) string {
	var sdkErr *sdkerrors.TencentCloudSDKError
	if errors.As(err, &sdkErr) {
		return sdkErr.Code
	}
	return ""
}

func filter(name string, values ...string) *sdk.Filter {
	return &sdk.Filter{Name: new(name), Values: common.StringPtrs(values)}
}

func value[T any](field *T) T {
	if field != nil {
		return *field
	}
	var zero T
	return zero
}

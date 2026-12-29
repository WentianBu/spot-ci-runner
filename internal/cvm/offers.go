package cvm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"sync"

	sdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cvm/v20170312"

	"spot-ci-runner/internal/model"
)

// Offers returns the live quotes obtainable for a pool in one region.
// An error may accompany offers from the requests that succeeded.
func (c *Client) Offers(ctx context.Context, pool model.Pool, region model.Region) ([]model.Offer, error) {
	var zones []string
	for zone, subnet := range region.Subnets {
		if zone != "" && subnet != "" {
			zones = append(zones, zone)
		}
	}
	if len(zones) == 0 || len(pool.InstanceTypes) == 0 {
		return nil, nil
	}
	slices.Sort(zones)
	if !positivePrice(pool.Pricing.MaxHourlyPrice) {
		return nil, errors.New("cvm: a positive finite max hourly price is required for spot quotes")
	}
	bid := strconv.FormatFloat(pool.Pricing.MaxHourlyPrice, 'f', -1, 64)
	client, err := c.regionalClient(region.Name)
	if err != nil {
		return nil, err
	}

	candidates, inventoryErr := c.saleCandidates(ctx, client, pool, region, zones, bid)
	type result struct {
		offer model.Offer
		err   error
	}
	quotes := make([]result, len(candidates))
	workers := min(quoteWorkers, len(candidates))
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(candidates); i += workers {
				quotes[i].offer, quotes[i].err = c.quote(ctx, client, candidates[i])
			}
		})
	}
	wg.Wait()

	var offers []model.Offer
	errs := []error{inventoryErr}
	for _, quote := range quotes {
		if quote.err != nil {
			errs = append(errs, quote.err)
			continue
		}
		offers = append(offers, quote.offer)
	}
	return offers, errors.Join(errs...)
}

func (c *Client) saleCandidates(ctx context.Context, client *sdk.Client, pool model.Pool, region model.Region,
	zones []string, bid string,
) ([]model.Offer, error) {
	const filterValueLimit = 100
	instanceTypes := slices.Clone(pool.InstanceTypes)
	slices.Sort(instanceTypes)
	instanceTypes = slices.Compact(instanceTypes)
	seen := make(map[[2]string]bool)
	var offers []model.Offer
	var errs []error
	for zoneBatch := range slices.Chunk(zones, filterValueLimit) {
		for typeBatch := range slices.Chunk(instanceTypes, filterValueLimit) {
			if ctx.Err() != nil {
				return offers, errors.Join(append(errs, ctx.Err())...)
			}
			req := sdk.NewDescribeZoneInstanceConfigInfosRequest()
			req.Filters = []*sdk.Filter{
				filter("zone", zoneBatch...),
				filter("instance-type", typeBatch...),
				filter("instance-charge-type", spotChargeType),
			}
			res, err := readAPI(ctx, c.inventory, req, client.DescribeZoneInstanceConfigInfosWithContext)
			if err != nil {
				errs = append(errs, fmt.Errorf("cvm DescribeZoneInstanceConfigInfos %s for zones %v and types %v: %w",
					region.Name, zoneBatch, typeBatch, err))
				continue
			}
			if res == nil || res.Response == nil {
				errs = append(errs, fmt.Errorf("cvm DescribeZoneInstanceConfigInfos %s: missing response", region.Name))
				continue
			}
			for _, item := range res.Response.InstanceTypeQuotaSet {
				if item == nil || value(item.InstanceChargeType) != spotChargeType ||
					value(item.Status) != "SELL" || value(item.StatusCategory) == "WithoutStock" {
					continue
				}
				zone, instanceType := value(item.Zone), value(item.InstanceType)
				key := [2]string{zone, instanceType}
				if seen[key] || !slices.Contains(zoneBatch, zone) || !slices.Contains(typeBatch, instanceType) {
					continue
				}
				seen[key] = true
				offers = append(offers, model.Offer{
					Region: region.Name, Zone: zone, Type: instanceType, ImageID: region.ImageID,
					VPCID: region.VPCID, SubnetID: region.Subnets[zone], SecurityGroupID: region.SecurityGroupID,
					Disk: pool.SystemDisk, BandwidthMbps: pool.BandwidthMbps, InternetBilling: pool.InternetBilling, SpotMaxPrice: bid,
				})
			}
		}
	}
	return offers, errors.Join(errs...)
}

func (c *Client) quote(ctx context.Context, client *sdk.Client, offer model.Offer) (model.Offer, error) {
	options := purchaseOptions(offer)
	req := sdk.NewInquiryPriceRunInstancesRequest()
	req.InstanceChargeType = options.InstanceChargeType
	req.InstanceCount = options.InstanceCount
	req.InstanceType = options.InstanceType
	req.ImageId = options.ImageId
	req.Placement = options.Placement
	req.SystemDisk = options.SystemDisk
	req.VirtualPrivateCloud = options.VirtualPrivateCloud
	req.InternetAccessible = options.InternetAccessible
	req.InstanceMarketOptions = options.InstanceMarketOptions
	req.SecurityGroupIds = options.SecurityGroupIds

	res, err := readAPI(ctx, c.quotes, req, client.InquiryPriceRunInstancesWithContext)
	if err == nil {
		if res == nil || res.Response == nil {
			err = errors.New("missing response")
		} else {
			offer.HourlyPrice, offer.TrafficPricePerGB, err = quotedRates(res.Response.Price, offer)
			if err != nil && value(res.Response.RequestId) != "" {
				err = fmt.Errorf("request %s: %w", *res.Response.RequestId, err)
			}
		}
	}
	if err != nil {
		return model.Offer{}, fmt.Errorf("cvm InquiryPriceRunInstances %s/%s/%s: %w",
			offer.Region, offer.Zone, offer.Type, err)
	}
	return offer, nil
}

func quotedRates(price *sdk.Price, offer model.Offer) (hourly, perGB float64, err error) {
	if price == nil {
		return 0, 0, errors.New("missing price")
	}
	instance, err := unitPrice(price.InstancePrice, "HOUR")
	if err != nil {
		return 0, 0, fmt.Errorf("instance price: %w", err)
	}
	if instance <= 0 {
		return 0, 0, errors.New("instance price must be positive")
	}
	if offer.InternetBilling == model.BillingTraffic {
		traffic, err := unitPrice(price.BandwidthPrice, "GB")
		if err != nil {
			return 0, 0, fmt.Errorf("traffic price: %w", err)
		}
		return instance, traffic, nil
	}
	if price.BandwidthPrice == nil && offer.BandwidthMbps == 0 {
		return instance, 0, nil
	}
	bandwidth, err := unitPrice(price.BandwidthPrice, "HOUR")
	if err != nil {
		return 0, 0, fmt.Errorf("bandwidth price: %w", err)
	}
	// Add the JSON decimal rates before converting the total back to float64.
	// Otherwise 0.1 + 0.2 can sort above an equivalent quote of 0.3.
	base, _ := new(big.Rat).SetString(strconv.FormatFloat(instance, 'g', -1, 64))
	network, _ := new(big.Rat).SetString(strconv.FormatFloat(bandwidth, 'g', -1, 64))
	total, _ := base.Add(base, network).Float64()
	if math.IsInf(total, 0) {
		return 0, 0, errors.New("total hourly price is out of range")
	}
	return total, 0, nil
}

func unitPrice(price *sdk.ItemPrice, unit string) (float64, error) {
	if price == nil || value(price.ChargeUnit) != unit {
		return 0, fmt.Errorf("expected a %s quote", unit)
	}
	rate := price.UnitPriceDiscount
	if rate == nil {
		rate = price.UnitPrice
	}
	if rate == nil || *rate < 0 || math.IsNaN(*rate) || math.IsInf(*rate, 0) {
		return 0, fmt.Errorf("invalid %s rate", unit)
	}
	return *rate, nil
}

func positivePrice(price float64) bool {
	return price > 0 && !math.IsInf(price, 0)
}

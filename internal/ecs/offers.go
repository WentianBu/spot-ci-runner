package ecs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"sync"

	"spot-ci-runner/internal/model"
)

// Offers returns the in-stock spot offers within the pool's hourly price cap.
// An error can accompany offers when only part of the region could be quoted.
func (c *Client) Offers(ctx context.Context, pool model.Pool, region model.Region) ([]model.Offer, error) {
	if len(region.Subnets) == 0 || len(pool.InstanceTypes) == 0 {
		return nil, nil
	}
	cap := pool.Pricing.MaxHourlyPrice
	if !(cap > 0) || math.IsInf(cap, 0) {
		return nil, errors.New("ecs: a positive finite max hourly price is required for spot quotes")
	}
	maximum, _ := new(big.Rat).SetString(strconv.FormatFloat(cap, 'f', -1, 64))
	stock, err := c.availability(ctx, region.Name, "", "", "InstanceType")
	if err != nil {
		return nil, err
	}
	seen := make(map[[2]string]bool)
	var candidates []model.Offer
	for _, zone := range stock.AvailableZones.AvailableZone {
		subnet := region.Subnets[zone.ZoneId]
		if zone.ZoneId == "" || subnet == "" || !inStock(zone.Status, zone.StatusCategory) {
			continue
		}
		for _, instance := range zone.resources("InstanceType") {
			key := [2]string{zone.ZoneId, instance.Value}
			if instance.Value == "" || seen[key] || !slices.Contains(pool.InstanceTypes, instance.Value) || !inStock(instance.Status, instance.StatusCategory) {
				continue
			}
			seen[key] = true
			candidates = append(candidates, model.Offer{
				Region: region.Name, Zone: zone.ZoneId, Type: instance.Value, ImageID: region.ImageID,
				VPCID: region.VPCID, SubnetID: subnet, SecurityGroupID: region.SecurityGroupID,
				Disk: pool.SystemDisk, BandwidthMbps: pool.BandwidthMbps,
			})
		}
	}
	slices.SortFunc(candidates, func(a, b model.Offer) int {
		return cmp.Or(cmp.Compare(a.Zone, b.Zone), cmp.Compare(a.Type, b.Type))
	})

	type quote struct {
		offer model.Offer
		err   error
	}
	results := make([]quote, len(candidates))
	workers := min(quoteConcurrency, len(candidates))
	var wg sync.WaitGroup
	for worker := range workers {
		wg.Go(func() {
			for i := worker; i < len(candidates) && ctx.Err() == nil; i += workers {
				results[i].offer, results[i].err = c.quote(ctx, candidates[i], maximum)
			}
		})
	}
	wg.Wait()
	var offers []model.Offer
	errs := []error{ctx.Err()}
	for i, result := range results {
		candidate := candidates[i]
		if result.err != nil {
			errs = append(errs, fmt.Errorf("ecs offer %s/%s/%s: %w", candidate.Region, candidate.Zone, candidate.Type, result.err))
		} else if result.offer.SpotMaxPrice != "" {
			offers = append(offers, result.offer)
		}
	}
	return offers, errors.Join(errs...)
}

type availabilityResponse struct {
	AvailableZones struct{ AvailableZone []availableZone }
}

type availableZone struct {
	ZoneId, Status, StatusCategory string
	AvailableResources             struct {
		AvailableResource []struct {
			Type               string
			SupportedResources struct{ SupportedResource []availableResource }
		}
	}
}

type availableResource struct {
	Value, Status, StatusCategory string
	Min, Max                      int64
}

func (z availableZone) resources(resourceType string) []availableResource {
	var resources []availableResource
	for _, resource := range z.AvailableResources.AvailableResource {
		if resource.Type == resourceType {
			resources = append(resources, resource.SupportedResources.SupportedResource...)
		}
	}
	return resources
}

func inStock(status, category string) bool {
	if status == "SoldOut" || category == "WithoutStock" || category == "ClosedWithoutStock" {
		return false
	}
	return status == "Available" || category == "WithStock" || category == "ClosedWithStock"
}

func (c *Client) offerCall(ctx context.Context, action, region string, params map[string]string, dst any) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case c.quoteSlots <- struct{}{}:
		defer func() { <-c.quoteSlots }()
	}
	return c.call(ctx, action, region, params, dst)
}

func (c *Client) availability(ctx context.Context, region, zone, instanceType, destination string) (availabilityResponse, error) {
	params := map[string]string{
		"DestinationResource": destination, "ResourceType": "instance", "NetworkCategory": "vpc",
		"InstanceChargeType": "PostPaid", "SpotStrategy": spotStrategy, "SpotDuration": spotDuration,
	}
	if zone != "" {
		params["ZoneId"] = zone
		params["InstanceType"] = instanceType
	}
	var response availabilityResponse
	err := c.offerCall(ctx, "DescribeAvailableResource", region, params, &response)
	return response, err
}

func (c *Client) quote(ctx context.Context, offer model.Offer, maximum *big.Rat) (model.Offer, error) {
	if offer.Disk.Type != "" {
		availability, err := c.availability(ctx, offer.Region, offer.Zone, offer.Type, "SystemDisk")
		if err != nil {
			return model.Offer{}, err
		}
		if !availableDisk(availability, offer) {
			return model.Offer{}, nil
		}
	}
	params := map[string]string{
		"ResourceType": "instance", "PriceUnit": "Hour", "Period": "1", "Amount": "1",
		"ZoneId": offer.Zone, "InstanceType": offer.Type, "ImageId": offer.ImageID,
		"InstanceNetworkType": "vpc", "SpotStrategy": spotStrategy, "SpotDuration": spotDuration,
		"InternetChargeType": internetCharge, "InternetMaxBandwidthOut": strconv.FormatInt(offer.BandwidthMbps, 10),
	}
	setDisk(params, offer.Disk)
	var response struct {
		PriceInfo struct {
			Price struct {
				TradePrice  json.Number
				DetailInfos struct {
					DetailInfo []struct {
						Resource   string
						TradePrice json.Number
					}
				}
			}
		}
	}
	if err := c.offerCall(ctx, "DescribePrice", offer.Region, params, &response); err != nil {
		return model.Offer{}, err
	}
	price := response.PriceInfo.Price
	total, ok := new(big.Rat).SetString(price.TradePrice.String())
	if !ok || total.Sign() <= 0 {
		return model.Offer{}, errors.New("DescribePrice returned no positive hourly price")
	}
	if total.Cmp(maximum) > 0 {
		return model.Offer{}, nil
	}
	var compute *big.Rat
	for _, detail := range price.DetailInfos.DetailInfo {
		if detail.Resource == "instanceType" {
			compute, _ = new(big.Rat).SetString(detail.TradePrice.String())
			break
		}
	}
	if compute == nil || compute.Sign() <= 0 || compute.Cmp(total) > 0 {
		return model.Offer{}, errors.New("DescribePrice did not separate compute from the total price")
	}
	// The API bid covers compute only and accepts at most three decimal places.
	// Subtract the quoted extras, then round down without floating-point drift.
	extras := new(big.Rat).Sub(total, compute)
	bid := new(big.Rat).Sub(maximum, extras)
	scaled := new(big.Rat).Mul(bid, big.NewRat(1000, 1))
	millis := new(big.Int).Quo(scaled.Num(), scaled.Denom())
	bid.SetFrac(millis, big.NewInt(1000))
	if bid.Sign() <= 0 || bid.Cmp(compute) < 0 {
		return model.Offer{}, nil
	}
	offer.SpotMaxPrice = bid.FloatString(3)
	offer.HourlyPrice, _ = total.Float64()
	return offer, nil
}

func availableDisk(availability availabilityResponse, offer model.Offer) bool {
	for _, zone := range availability.AvailableZones.AvailableZone {
		if zone.ZoneId != offer.Zone || !inStock(zone.Status, zone.StatusCategory) {
			continue
		}
		for _, disk := range zone.resources("SystemDisk") {
			if disk.Value == offer.Disk.Type && inStock(disk.Status, disk.StatusCategory) &&
				(offer.Disk.SizeGB == 0 || (offer.Disk.SizeGB >= disk.Min && (disk.Max == 0 || offer.Disk.SizeGB <= disk.Max))) {
				return true
			}
		}
	}
	return false
}

func setDisk(params map[string]string, disk model.Disk) {
	if disk.Type != "" {
		params["SystemDisk.Category"] = disk.Type
	}
	if disk.SizeGB > 0 {
		params["SystemDisk.Size"] = strconv.FormatInt(disk.SizeGB, 10)
	}
}

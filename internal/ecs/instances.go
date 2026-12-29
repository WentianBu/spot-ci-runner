package ecs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"spot-ci-runner/internal/model"
)

var (
	spotBid     = regexp.MustCompile(`^[0-9]+(\.[0-9]{1,3})?$`)
	clientToken = regexp.MustCompile(`^[\x21-\x7e]{1,64}$`)
)

// Create requests one spot instance. Retrying the same request preserves both
// the Alibaba Cloud ClientToken and the lease tags.
func (c *Client) Create(ctx context.Context, req model.Request) (string, error) {
	offer := req.Offer
	if !regionID.MatchString(offer.Region) || offer.Zone == "" || offer.Type == "" || offer.SubnetID == "" ||
		offer.SecurityGroupID == "" || offer.ImageID == "" || req.Owner == "" || req.Pool == "" ||
		!clientToken.MatchString(req.Token) || req.Expires.Unix() <= 0 {
		return "", fmt.Errorf("%w: ecs RunInstances requires valid placement, lease and image", model.ErrRejected)
	}
	price, err := strconv.ParseFloat(offer.SpotMaxPrice, 64)
	if err != nil || price <= 0 || !spotBid.MatchString(offer.SpotMaxPrice) {
		return "", fmt.Errorf("%w: ecs RunInstances requires a positive spot bid with up to three decimal places", model.ErrRejected)
	}
	params := map[string]string{
		"ZoneId": offer.Zone, "VSwitchId": offer.SubnetID, "SecurityGroupId": offer.SecurityGroupID,
		"InstanceType": offer.Type, "ImageId": offer.ImageID, "Amount": "1", "InstanceChargeType": "PostPaid",
		"InternetChargeType": internetCharge, "InternetMaxBandwidthOut": strconv.FormatInt(offer.BandwidthMbps, 10),
		"SpotStrategy": spotStrategy, "SpotDuration": spotDuration, "SpotInterruptionBehavior": "Terminate",
		"SpotPriceLimit": offer.SpotMaxPrice, "ClientToken": req.Token,
		"Tag.1.Key": tagOwner, "Tag.1.Value": req.Owner,
		"Tag.2.Key": tagPool, "Tag.2.Value": req.Pool,
		"Tag.3.Key": tagLease, "Tag.3.Value": req.Token,
		"Tag.4.Key": tagExpires, "Tag.4.Value": strconv.FormatInt(req.Expires.Unix(), 10),
	}
	setDisk(params, offer.Disk)
	var response struct {
		InstanceIdSets struct{ InstanceIdSet []string }
	}
	if err := c.call(ctx, "RunInstances", offer.Region, params, &response); err != nil {
		return "", classifyPurchaseError(err)
	}
	ids := response.InstanceIdSets.InstanceIdSet
	if len(ids) != 1 || ids[0] == "" {
		return "", errors.New("ecs RunInstances: expected exactly one instance ID")
	}
	return ids[0], nil
}

func classifyPurchaseError(err error) error {
	var api *apiError
	if !errors.As(err, &api) || api.status < 400 || api.status >= 500 {
		return err
	}
	switch api.code {
	case "OperationDenied.NoStock", "Zone.NotOnSale", "InvalidOperation.PublicIpAddressNoStock", "QuotaExceeded.PrivateIpAddress":
		return fmt.Errorf("%w: %w", model.ErrCapacity, err)
	case "MissingParameter", "InvalidParameter", "InvalidSpotStrategy", "InvalidSpotPriceLimit",
		"InvalidSpotPriceLimit.LowerThanPublicPrice", "InvalidSpotDuration", "InvalidSpotAuthorized",
		"InvalidSpotPrepaid", "InvalidSpotAliUid", "InvalidAccount.NotSupportSpot", "VpcNotFound",
		"PaymentMethodNotFound", "RegionUnauthorized", "Zone.NotOpen", "InvalidInstanceChargeType.NotFound",
		"UnauthorizedOperation", "NoPermission", "Forbidden", "Forbbiden", "Forbidden.RAM", "AccessDenied", "SignatureDoesNotMatch",
		"InvalidSecurityToken.Expired", "InvalidSecurityToken.Malformed", "InvalidSecurityGroupId", "InvalidTagCount",
		"Account.Arrearage", "RealNameAuthenticationError", "InvalidAccountStatus.NotEnoughBalance", "InvalidPayMethod",
		"ImageNotSupportInstanceType", "OperationDenied.ImageNotValid", "OperationDenied.InconsistentNetwork",
		"OperationDenied.ZoneSystemCategoryNotMatch", "OperationDenied.QuotaExceed", "IoOptimized.NotSupported":
		return fmt.Errorf("%w: %w", model.ErrRejected, err)
	}
	// These documented namespaces reject allocation during validation. Leave
	// unknown codes and all idempotency/processing failures ambiguous.
	for _, prefix := range []string{
		"MissingParameter.", "InvalidParameter.", "InvalidParam.", "InvalidTag.", "InvalidClientToken.",
		"InvalidRegionId.", "InvalidZoneId.", "InvalidInstanceType.", "InvalidImageId.", "InvalidSystemDiskSize.", "InvalidDiskCategory.",
		"InvalidSecurityGroupId.", "InvalidSecurityGroup.", "InvalidVSwitchId.", "InvalidAccessKeyId.",
		"InvalidSpotParam.", "InsufficientBalance.", "QuotaExceed.", "QuotaExceeded.",
	} {
		if strings.HasPrefix(api.code, prefix) {
			return fmt.Errorf("%w: %w", model.ErrRejected, err)
		}
	}
	return err
}

// List enumerates an owner's instances without the 1,000-match limit of
// DescribeInstances tag filtering. Each instance's current owner is verified.
func (c *Client) List(ctx context.Context, region, owner string) ([]model.Instance, error) {
	if owner == "" {
		return nil, errors.New("ecs List: owner is required")
	}
	tags := map[string]string{"ResourceType": "instance", "Tag.1.Key": tagOwner, "Tag.1.Value": owner}
	seenPages := make(map[string]bool)
	seenIDs := make(map[string]bool)
	var instances []model.Instance
	for {
		var page struct {
			NextToken    string
			TagResources struct {
				TagResource []struct{ ResourceId, ResourceType, TagKey, TagValue string }
			}
		}
		if err := c.call(ctx, "ListTagResources", region, tags, &page); err != nil {
			return nil, err
		}
		var ids []string
		for _, tag := range page.TagResources.TagResource {
			if tag.ResourceType == "instance" && tag.TagKey == tagOwner && tag.TagValue == owner &&
				tag.ResourceId != "" && !seenIDs[tag.ResourceId] {
				seenIDs[tag.ResourceId] = true
				ids = append(ids, tag.ResourceId)
			}
		}
		for batch := range slices.Chunk(ids, 100) {
			items, err := c.describeInstances(ctx, region, owner, batch)
			if err != nil {
				return nil, err
			}
			instances = append(instances, items...)
		}
		if page.NextToken == "" {
			return instances, nil
		}
		if seenPages[page.NextToken] {
			return nil, errors.New("ecs ListTagResources: repeated page token")
		}
		seenPages[page.NextToken] = true
		tags["NextToken"] = page.NextToken
	}
}

func (c *Client) describeInstances(ctx context.Context, region, owner string, ids []string) ([]model.Instance, error) {
	// DescribeInstances accepts a JSON array with up to 100 IDs.
	encoded, _ := json.Marshal(ids)
	params := map[string]string{"InstanceIds": string(encoded), "MaxResults": "100"}
	var page struct {
		Instances struct {
			Instance []struct {
				InstanceId, RegionId, Status string
				Tags                         struct {
					Tag []struct{ TagKey, TagValue string }
				}
			}
		}
	}
	if err := c.call(ctx, "DescribeInstances", region, params, &page); err != nil {
		return nil, err
	}
	var instances []model.Instance
	for _, item := range page.Instances.Instance {
		if !slices.Contains(ids, item.InstanceId) || (item.RegionId != "" && item.RegionId != region) {
			continue
		}
		tags := make(map[string]string, len(item.Tags.Tag))
		for _, tag := range item.Tags.Tag {
			tags[tag.TagKey] = tag.TagValue
		}
		if tags[tagOwner] != owner {
			continue
		}
		var expires time.Time
		if seconds, err := strconv.ParseInt(tags[tagExpires], 10, 64); err == nil && seconds > 0 {
			expires = time.Unix(seconds, 0).UTC()
		}
		instances = append(instances, model.Instance{
			ID: item.InstanceId, Region: region, State: strings.ToUpper(item.Status),
			Owner: owner, Pool: tags[tagPool], Token: tags[tagLease], Expires: expires,
		})
	}
	return instances, nil
}

// Terminate releases the instance immediately, including if it is running.
func (c *Client) Terminate(ctx context.Context, region, id string) error {
	if id == "" {
		return errors.New("ecs DeleteInstance: instance ID is required")
	}
	err := c.call(ctx, "DeleteInstance", region, map[string]string{"InstanceId": id, "Force": "true"}, nil)
	var api *apiError
	if errors.As(err, &api) && api.status == 404 && api.code == "InvalidInstanceId.NotFound" {
		return nil
	}
	return err
}

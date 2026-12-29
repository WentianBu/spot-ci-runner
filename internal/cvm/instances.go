package cvm

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"

	sdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/cvm/v20170312"

	"spot-ci-runner/internal/model"
)

func purchaseOptions(offer model.Offer) *sdk.RunInstancesRequest {
	req := sdk.NewRunInstancesRequest()
	req.InstanceChargeType = new(spotChargeType)
	req.InstanceCount = new(int64(1))
	req.InstanceType = &offer.Type
	req.ImageId = &offer.ImageID
	req.Placement = &sdk.Placement{Zone: &offer.Zone}
	req.SystemDisk = &sdk.SystemDisk{DiskType: &offer.Disk.Type, DiskSize: &offer.Disk.SizeGB}
	req.VirtualPrivateCloud = &sdk.VirtualPrivateCloud{VpcId: &offer.VPCID, SubnetId: &offer.SubnetID}
	req.InternetAccessible = &sdk.InternetAccessible{
		InternetChargeType:      new("BANDWIDTH_POSTPAID_BY_HOUR"),
		InternetMaxBandwidthOut: &offer.BandwidthMbps,
	}
	if offer.InternetBilling == model.BillingTraffic {
		req.InternetAccessible.InternetChargeType = new("TRAFFIC_POSTPAID_BY_HOUR")
		req.InternetAccessible.PublicIpAssigned = new(true)
	}
	req.InstanceMarketOptions = &sdk.InstanceMarketOptionsRequest{
		MarketType: new("spot"),
		SpotOptions: &sdk.SpotMarketOptions{
			MaxPrice:         &offer.SpotMaxPrice,
			SpotInstanceType: new("one-time"),
		},
	}
	req.SecurityGroupIds = []*string{&offer.SecurityGroupID}
	return req
}

// Create submits one spot purchase and returns its assigned instance ID.
func (c *Client) Create(ctx context.Context, lease model.Request) (string, error) {
	if strings.TrimSpace(lease.Token) == "" || len(lease.Token) > 64 ||
		strings.IndexFunc(lease.Token, func(r rune) bool { return r > unicode.MaxASCII }) >= 0 {
		return "", fmt.Errorf("%w: cvm RunInstances requires a nonempty ASCII ClientToken of at most 64 bytes", model.ErrRejected)
	}
	if lease.Owner == "" || lease.Pool == "" || lease.Expires.IsZero() {
		return "", fmt.Errorf("%w: cvm RunInstances requires owner, pool and expiry tags", model.ErrRejected)
	}
	bid, err := strconv.ParseFloat(lease.Offer.SpotMaxPrice, 64)
	if err != nil || !positivePrice(bid) {
		return "", fmt.Errorf("%w: cvm RunInstances requires a positive finite spot bid", model.ErrRejected)
	}
	if lease.Offer.Region == "" {
		return "", fmt.Errorf("%w: cvm RunInstances requires a region", model.ErrRejected)
	}
	client, err := c.regionalClient(lease.Offer.Region)
	if err != nil {
		return "", err
	}

	req := purchaseOptions(lease.Offer)
	req.InternetAccessible.PublicIpAssigned = new(lease.Offer.BandwidthMbps > 0)
	req.ClientToken = &lease.Token
	req.TagSpecification = []*sdk.TagSpecification{{
		ResourceType: new("instance"),
		Tags: []*sdk.Tag{
			{Key: new(tagOwner), Value: &lease.Owner},
			{Key: new(tagPool), Value: &lease.Pool},
			{Key: new(tagLease), Value: &lease.Token},
			{Key: new(tagExpires), Value: new(strconv.FormatInt(lease.Expires.Unix(), 10))},
		},
	}}
	res, err := callAPI(ctx, c.create, req, client.RunInstancesWithContext)
	if err != nil {
		err = fmt.Errorf("cvm RunInstances %s/%s/%s: %w", lease.Offer.Region, lease.Offer.Zone, lease.Offer.Type, err)
		if classification := purchaseFailure(errorCode(err)); classification != nil {
			return "", fmt.Errorf("%w: %w", classification, err)
		}
		return "", err
	}
	if res == nil || res.Response == nil {
		return "", errors.New("cvm RunInstances: missing response")
	}
	ids := res.Response.InstanceIdSet
	if len(ids) != 1 || strings.TrimSpace(value(ids[0])) == "" {
		return "", fmt.Errorf("cvm RunInstances: expected one instance ID, request %q", value(res.Response.RequestId))
	}
	return *ids[0], nil
}

// purchaseFailure only classifies codes with clear pre-purchase meanings.
func purchaseFailure(code string) error {
	switch code {
	case sdk.INVALIDPARAMETER_INVALIDCLOUDDISKSOLDOUT,
		sdk.INVALIDPARAMETERVALUE_INSUFFICIENTOFFERING,
		sdk.RESOURCEINSUFFICIENT_AVAILABILITYZONESOLDOUT,
		sdk.RESOURCEINSUFFICIENT_CLOUDDISKSOLDOUT,
		sdk.RESOURCEINSUFFICIENT_INSUFFICIENTOFFERINGMINIMUM,
		sdk.RESOURCEINSUFFICIENT_SPECIFIEDINSTANCETYPE,
		sdk.RESOURCEINSUFFICIENT_ZONESOLDOUTFORSPECIFIEDINSTANCE,
		sdk.RESOURCESSOLDOUT_AVAILABLEZONE,
		sdk.RESOURCESSOLDOUT_EIPINSUFFICIENT,
		sdk.RESOURCESSOLDOUT_SPECIFIEDINSTANCETYPE:
		return model.ErrCapacity
	case "AuthFailure", "AuthFailure.InvalidAuthorization", "AuthFailure.SecretIdNotFound",
		"AuthFailure.SignatureExpire", "AuthFailure.SignatureFailure", "AuthFailure.TokenFailure",
		"AuthFailure.UnauthorizedOperation",
		sdk.ACCOUNTQUALIFICATIONRESTRICTIONS,
		sdk.FAILEDOPERATION_ILLEGALTAGKEY, sdk.FAILEDOPERATION_ILLEGALTAGVALUE,
		sdk.FAILEDOPERATION_NOAVAILABLEIPADDRESSCOUNTINSUBNET, sdk.FAILEDOPERATION_TAGKEYRESERVED,
		sdk.FAILEDOPERATION_SNAPSHOTSIZELARGERTHANDATASIZE, sdk.FAILEDOPERATION_SNAPSHOTSIZELESSTHANDATASIZE,
		sdk.INSTANCESQUOTALIMITEXCEEDED,
		sdk.INVALIDACCOUNT_INSUFFICIENTBALANCE, sdk.INVALIDACCOUNT_UNPAIDORDER, sdk.INVALIDCLIENTTOKEN_TOOLONG,
		sdk.INVALIDIMAGEID_MALFORMED, sdk.INVALIDIMAGEID_NOTFOUND, sdk.INVALIDINSTANCETYPE_MALFORMED,
		sdk.INVALIDPARAMETER, sdk.INVALIDPARAMETER_INSTANCETYPESUPPORTEDHOSTNOTFOUND,
		sdk.INVALIDPARAMETER_INTERNETACCESSIBLENOTSUPPORTED, sdk.INVALIDPARAMETERCOMBINATION,
		sdk.INVALIDPARAMETERVALUE, sdk.INVALIDPARAMETERVALUE_DUPLICATETAGS,
		sdk.INVALIDPARAMETERVALUE_INSTANCETYPENOTFOUND, sdk.INVALIDPARAMETERVALUE_INSUFFICIENTPRICE,
		sdk.INVALIDPARAMETERVALUE_INVALIDIMAGEFORGIVENINSTANCETYPE, sdk.INVALIDPARAMETERVALUE_INVALIDIMAGEID,
		sdk.INVALIDPARAMETERVALUE_INVALIDIMAGESTATE, sdk.INVALIDPARAMETERVALUE_INVALIDVPCIDSUBNETIDNOTFOUND,
		sdk.INVALIDPARAMETERVALUE_MUSTDHCPENABLEDVPC, sdk.INVALIDPARAMETERVALUE_RANGE,
		sdk.INVALIDPARAMETERVALUE_SUBNETIDMALFORMED, sdk.INVALIDPARAMETERVALUE_SUBNETIDZONEIDNOTMATCH,
		sdk.INVALIDPARAMETERVALUE_SUBNETNOTEXIST, sdk.INVALIDPARAMETERVALUE_TAGKEYNOTFOUND,
		sdk.INVALIDPARAMETERVALUE_TAGQUOTALIMITEXCEEDED, sdk.INVALIDPARAMETERVALUE_VPCIDMALFORMED,
		sdk.INVALIDPARAMETERVALUE_VPCIDNOTEXIST, sdk.INVALIDPARAMETERVALUE_VPCIDSUBNETIDNOTMATCH,
		sdk.INVALIDPARAMETERVALUE_VPCIDZONEIDNOTMATCH, sdk.INVALIDPARAMETERVALUE_ZONENOTSUPPORTED,
		sdk.INVALIDPERMISSION, sdk.INVALIDREGION_NOTFOUND, sdk.INVALIDSECURITYGROUPID_NOTFOUND,
		sdk.INVALIDZONE_MISMATCHREGION,
		sdk.LIMITEXCEEDED_CVMINSTANCEQUOTA, sdk.LIMITEXCEEDED_EIPNUMLIMIT, sdk.LIMITEXCEEDED_INSTANCEQUOTA,
		sdk.LIMITEXCEEDED_SPOTQUOTA, sdk.LIMITEXCEEDED_USERSPOTQUOTA, sdk.LIMITEXCEEDED_VPCSUBNETNUM,
		sdk.MISSINGPARAMETER, sdk.MISSINGPARAMETER_DPDKINSTANCETYPEREQUIREDVPC, sdk.MISSINGPARAMETER_MONITORSERVICE,
		sdk.OPERATIONDENIED_ACCOUNTNOTSUPPORTED,
		sdk.RESOURCEINSUFFICIENT_CIDRBLOCK, sdk.RESOURCEINSUFFICIENT_CLOUDDISKUNAVAILABLE,
		sdk.RESOURCEINSUFFICIENT_DISASTERRECOVERGROUPCVMQUOTA, sdk.RESOURCEINSUFFICIENT_INSUFFICIENTGROUPQUOTA,
		sdk.RESOURCEUNAVAILABLE_INSTANCETYPE,
		sdk.UNAUTHORIZEDOPERATION, sdk.UNAUTHORIZEDOPERATION_IMAGENOTBELONGTOACCOUNT,
		sdk.UNAUTHORIZEDOPERATION_INVALIDTOKEN, sdk.UNAUTHORIZEDOPERATION_PERMISSIONDENIED,
		sdk.UNSUPPORTEDOPERATION, sdk.UNSUPPORTEDOPERATION_BANDWIDTHPACKAGEIDNOTSUPPORTED,
		sdk.UNSUPPORTEDOPERATION_INVALIDDISK, sdk.UNSUPPORTEDOPERATION_NOINSTANCETYPESUPPORTSPOT,
		sdk.UNSUPPORTEDOPERATION_SPOTUNSUPPORTEDREGION, sdk.UNSUPPORTEDOPERATION_UNSUPPORTEDINTERNATIONALUSER:
		return model.ErrRejected
	default:
		return nil
	}
}

// List scans all pages for the owner and confirms the owner tag on each instance.
func (c *Client) List(ctx context.Context, region, owner string) ([]model.Instance, error) {
	if owner == "" {
		return nil, errors.New("cvm DescribeInstances: owner is required")
	}
	client, err := c.regionalClient(region)
	if err != nil {
		return nil, err
	}
	const pageSize = 100
	seen := make(map[string]bool)
	var instances []model.Instance
	var offset int64
	for {
		req := sdk.NewDescribeInstancesRequest()
		req.Filters = []*sdk.Filter{filter("tag:"+tagOwner, owner)}
		req.Limit = new(int64(pageSize))
		req.Offset = &offset
		res, err := readAPI(ctx, c.list, req, client.DescribeInstancesWithContext)
		if err != nil {
			return nil, fmt.Errorf("cvm DescribeInstances %s offset %d: %w", region, offset, err)
		}
		if res == nil || res.Response == nil {
			return nil, fmt.Errorf("cvm DescribeInstances %s offset %d: missing response", region, offset)
		}
		page := res.Response.InstanceSet
		for _, item := range page {
			if item == nil {
				continue
			}
			tags := make(map[string]string, len(item.Tags))
			for _, tag := range item.Tags {
				if tag != nil {
					tags[value(tag.Key)] = value(tag.Value)
				}
			}
			if tags[tagOwner] != owner {
				continue
			}
			id := value(item.InstanceId)
			if id == "" {
				return nil, fmt.Errorf("cvm DescribeInstances %s offset %d: owned instance has no ID", region, offset)
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			instance := model.Instance{
				ID: id, Owner: owner, Pool: tags[tagPool], Token: tags[tagLease],
				Region: region, State: value(item.InstanceState),
			}
			if epoch, err := strconv.ParseInt(tags[tagExpires], 10, 64); err == nil {
				instance.Expires = time.Unix(epoch, 0).UTC()
			}
			instances = append(instances, instance)
		}
		offset += int64(len(page))
		if total := res.Response.TotalCount; total != nil {
			if offset >= *total {
				return instances, nil
			}
			if len(page) == 0 {
				return nil, fmt.Errorf("cvm DescribeInstances %s: empty page at offset %d before total count %d",
					region, offset, *total)
			}
		} else if len(page) < pageSize {
			return instances, nil
		}
	}
}

// Terminate submits immediate release for a spot instance.
func (c *Client) Terminate(ctx context.Context, region, id string) error {
	if id == "" {
		return errors.New("cvm TerminateInstances: instance ID is required")
	}
	client, err := c.regionalClient(region)
	if err != nil {
		return err
	}
	req := sdk.NewTerminateInstancesRequest()
	req.InstanceIds = []*string{&id}
	res, err := callAPI(ctx, c.terminate, req, client.TerminateInstancesWithContext)
	switch errorCode(err) {
	case sdk.INVALIDINSTANCEID_NOTFOUND, sdk.RESOURCENOTFOUND_INVALIDINSTANCEIDNOTFOUND,
		sdk.UNSUPPORTEDOPERATION_INSTANCESTATETERMINATED, sdk.UNSUPPORTEDOPERATION_INSTANCESTATETERMINATING:
		return nil
	}
	if err != nil {
		return fmt.Errorf("cvm TerminateInstances %s/%s: %w", region, id, err)
	}
	if res == nil || res.Response == nil {
		return fmt.Errorf("cvm TerminateInstances %s/%s: missing response", region, id)
	}
	return nil
}

// Package scheduler owns the provider-independent scaling and recovery policy.
package scheduler

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"spot-ci-runner/internal/model"
)

type Cloud interface {
	Offers(context.Context, model.Pool, model.Region) ([]model.Offer, error)
	Create(context.Context, model.Request) (string, error)
	List(ctx context.Context, region, owner string) ([]model.Instance, error)
	Terminate(ctx context.Context, region, id string) error
}

type Guest interface {
	Ready(ctx context.Context, region, id string) error
	Start(ctx context.Context, region, id, name, jit string) error
	Status(ctx context.Context, region, id, name string) (string, error)
	Clean(ctx context.Context, region, id, name string) error
}

// CapacityGuest extends Guest for images that support concurrent runners.
type CapacityGuest interface {
	Capacity(ctx context.Context, region, id string) (int, error)
}

type Registry interface {
	JIT(ctx context.Context, name string) (string, error)
	Remove(ctx context.Context, name string) error
}

type Journal interface {
	Load(string) ([]model.Lease, error)
	Save(model.Lease, bool) error
}

// Rank fans out per region and returns a deterministic global order. A regional
// failure is a warning if another region has viable offers.
func Rank(ctx context.Context, cloud Cloud, p model.Pool) ([]model.Offer, error) {
	type result struct {
		region model.Region
		offers []model.Offer
		err    error
	}
	ch := make(chan result, len(p.Regions))
	for _, r := range p.Regions {
		go func() {
			c, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			offers, err := cloud.Offers(c, p, r)
			ch <- result{r, offers, err}
		}()
	}
	var offers []model.Offer
	var warnings []error
	for range p.Regions {
		res := <-ch
		r := res.region
		if res.err != nil {
			warnings = append(warnings, fmt.Errorf("%s: %w", r.Name, res.err))
		}
		for _, o := range res.offers {
			if o.Region != r.Name || o.ImageID != r.ImageID || o.VPCID != r.VPCID || o.SecurityGroupID != r.SecurityGroupID ||
				o.SubnetID == "" || r.Subnets[o.Zone] != o.SubnetID || !slices.Contains(p.InstanceTypes, o.Type) ||
				o.Disk != p.SystemDisk || o.BandwidthMbps != p.BandwidthMbps || o.InternetBilling != p.InternetBilling ||
				math.IsNaN(o.HourlyPrice) ||
				o.HourlyPrice <= 0 || o.HourlyPrice > p.Pricing.MaxHourlyPrice {
				continue
			}
			offers = append(offers, o)
		}
	}
	slices.SortFunc(offers, func(a, b model.Offer) int {
		return cmp.Or(cmp.Compare(a.HourlyPrice, b.HourlyPrice), cmp.Compare(a.Region, b.Region), cmp.Compare(a.Zone, b.Zone), cmp.Compare(a.Type, b.Type))
	})
	offers = slices.CompactFunc(offers, func(a, b model.Offer) bool { return a.Region == b.Region && a.Zone == b.Zone && a.Type == b.Type })
	return offers, errors.Join(warnings...)
}

func terminal(state string) bool {
	return state == "TERMINATED" || state == "DESTROYED" || state == "RECYCLED"
}

// Sweep is also usable from a separate timer without GitHub credentials or SQLite.
// Expiry is a hard lease deadline, including for busy instances.
func Sweep(ctx context.Context, cloud Cloud, owner, pool, region string, now time.Time, apply bool) ([]model.Instance, error) {
	items, err := cloud.List(ctx, region, owner)
	if err != nil {
		return nil, err
	}
	var expired []model.Instance
	var errs []error
	for _, v := range items {
		if v.Owner != owner || v.Pool != pool || v.Region != region || v.ID == "" || v.Token == "" || terminal(v.State) || v.Expires.IsZero() || now.Before(v.Expires) {
			continue
		}
		expired = append(expired, v)
		if apply {
			if err := cloud.Terminate(ctx, region, v.ID); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", v.ID, err))
			}
		}
	}
	return expired, errors.Join(errs...)
}

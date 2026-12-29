// Package sim is the offline cloud and GitHub used by the demo and fault tests.
package sim

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"spot-ci-runner/internal/model"
)

type World struct {
	Machines                                                                   []model.Instance
	Requests                                                                   []model.Request
	Starts, Removed, Terminated                                                []string
	Quotes                                                                     atomic.Int32
	Prices                                                                     map[string]float64
	CreateErrors                                                               []error
	ListError, ReadyError, StartError, StatusError, CleanError, TerminateError error
	StatusValue                                                                string
	Cleans                                                                     int
}

func Pool() model.Pool {
	return model.Pool{
		Name: "test-ci", MaxInstances: 2, StartupTimeout: 5 * time.Minute, MaxLifetime: 3 * time.Hour, IdleTimeout: 10 * time.Minute,
		InstanceTypes: []string{"8c16g"}, Pricing: model.Pricing{MaxHourlyPrice: 1},
		Regions: []model.Region{{Name: "sg", Subnets: map[string]string{"sg-1": "s1"}}, {Name: "hk", Subnets: map[string]string{"hk-1": "s2"}}},
	}
}

func (w *World) Offers(_ context.Context, p model.Pool, r model.Region) ([]model.Offer, error) {
	w.Quotes.Add(1)
	price := w.Prices[r.Name]
	if price == 0 {
		return nil, errors.New("pricing unavailable")
	}
	zone := r.Name + "-1"
	return []model.Offer{{Region: r.Name, Zone: zone, SubnetID: r.Subnets[zone], Type: p.InstanceTypes[0], HourlyPrice: price, Disk: p.SystemDisk}}, nil
}
func (w *World) Create(_ context.Context, r model.Request) (string, error) {
	w.Requests = append(w.Requests, r)
	if len(w.CreateErrors) > 0 {
		err := w.CreateErrors[0]
		w.CreateErrors = w.CreateErrors[1:]
		if err != nil {
			return "", err
		}
	}
	for _, v := range w.Machines {
		if v.Token == r.Token {
			return v.ID, nil
		}
	}
	id := fmt.Sprintf("vm-%d", len(w.Requests))
	w.Machines = append(w.Machines, model.Instance{ID: id, Region: r.Offer.Region, Owner: r.Owner, Pool: r.Pool, Token: r.Token, Expires: r.Expires, State: "RUNNING"})
	return id, nil
}
func (w *World) List(_ context.Context, region, owner string) ([]model.Instance, error) {
	var out []model.Instance
	for _, v := range w.Machines {
		if v.Region == region && v.Owner == owner {
			out = append(out, v)
		}
	}
	return out, w.ListError
}
func (w *World) Terminate(_ context.Context, region, id string) error {
	w.Terminated = append(w.Terminated, id)
	if w.TerminateError != nil {
		return w.TerminateError
	}
	w.Machines = slices.DeleteFunc(w.Machines, func(v model.Instance) bool { return v.ID == id && v.Region == region })
	return nil
}
func (w *World) Ready(context.Context, string, string) error { return w.ReadyError }
func (w *World) Start(_ context.Context, region, id, name, jit string) error {
	if jit != "fake-"+name {
		return errors.New("unexpected JIT")
	}
	w.Starts = append(w.Starts, name)
	w.StatusValue = "running"
	return w.StartError
}
func (w *World) Status(context.Context, string, string, string) (string, error) {
	return w.StatusValue, w.StatusError
}
func (w *World) Clean(context.Context, string, string, string) error { w.Cleans++; return w.CleanError }
func (w *World) JIT(_ context.Context, name string) (string, error)  { return "fake-" + name, nil }
func (w *World) Remove(_ context.Context, name string) error {
	w.Removed = append(w.Removed, name)
	return nil
}

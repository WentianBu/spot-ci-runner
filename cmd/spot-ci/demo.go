package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"spot-ci-runner/internal/model"
	"spot-ci-runner/internal/scheduler"
	"spot-ci-runner/internal/sim"
	"spot-ci-runner/internal/store"
)

func demo(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "spot-ci-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	db, err := store.Open(filepath.Join(dir, "demo.db"))
	if err != nil {
		return err
	}
	defer db.Close()
	p := sim.Pool()
	world := &sim.World{Prices: map[string]float64{"hk": 0.32, "sg": 0.35}, CreateErrors: []error{model.ErrCapacity}}
	now := time.Now()
	c := scheduler.New("demo", p, world, world, world, db)
	c.SetClock(func() time.Time { return now })
	fmt.Println("Offline demo · one job, HK sold out, fallback to SG")
	for _, step := range []struct {
		jobs    int
		status  string
		elapsed time.Duration
	}{
		{1, "", 0}, {1, "", 15 * time.Second}, {1, "busy", 15 * time.Second}, {0, "exited", time.Minute},
		{1, "", 2 * time.Minute}, {1, "busy", 15 * time.Second}, {0, "exited", time.Minute},
		{0, "", 11 * time.Minute}, {0, "", time.Second}, {0, "", time.Minute},
	} {
		now = now.Add(step.elapsed)
		world.StatusValue = step.status
		c.Update(step.jobs, nil, nil)
		if err = c.Step(ctx); err != nil {
			return err
		}
	}
	ls, err := db.Load(p.Name)
	if err != nil {
		return err
	}
	if len(ls) != 0 || len(world.Machines) != 0 || len(world.Requests) != 2 || world.Requests[0].Offer.Region != "hk" ||
		world.Requests[1].Offer.Region != "sg" || len(world.Starts) != 2 || world.Starts[0] == world.Starts[1] || world.Cleans != 2 || len(world.Terminated) != 1 {
		return errors.New("demo did not converge")
	}
	fmt.Println("OK · 2 jobs, 1 VM, 2 JIT registrations, 2 cleanups, 0 VMs remaining")
	return nil
}

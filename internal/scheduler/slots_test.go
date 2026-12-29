package scheduler

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"spot-ci-runner/internal/model"
	"spot-ci-runner/internal/sim"
)

type slotGuest struct {
	*sim.World
	capacity  int
	status    map[string]string
	cleaned   []string
	removed   []string
	cleanErr  map[string]error
	removeErr error
}

func (g *slotGuest) Capacity(context.Context, string, string) (int, error) {
	return g.capacity, nil
}

func (g *slotGuest) Start(ctx context.Context, region, id, name, jit string) error {
	if err := g.World.Start(ctx, region, id, name, jit); err != nil {
		return err
	}
	g.status[name] = "running"
	return nil
}

func (g *slotGuest) Status(_ context.Context, _, _, name string) (string, error) {
	if state, ok := g.status[name]; ok {
		return state, nil
	}
	return "failed", nil
}

func (g *slotGuest) Clean(_ context.Context, _, _, name string) error {
	g.cleaned = append(g.cleaned, name)
	if err := g.cleanErr[name]; err != nil {
		return err
	}
	delete(g.status, name)
	return nil
}

func (g *slotGuest) Remove(_ context.Context, name string) error {
	if g.removeErr != nil {
		return g.removeErr
	}
	g.removed = append(g.removed, name)
	return nil
}

func setupSlots(t *testing.T) (*rig, *slotGuest, func()) {
	r := setup(t)
	r.p.MaxInstances = 1
	r.p.RunnersPerInstance = model.FourRunnerCapacity
	g := &slotGuest{
		World: r.World, capacity: model.FourRunnerCapacity,
		status: make(map[string]string), cleanErr: make(map[string]error),
	}
	restart := func() {
		r.c = New("mine", r.p, g, g, g, r.db)
		r.c.SetClock(func() time.Time { return r.now })
	}
	restart()
	return r, g, restart
}

func TestFourSlotsReuseAndRelease(t *testing.T) {
	r, g, restart := setupSlots(t)
	r.phase(5, 0, model.Booting)
	l := r.phase(5, time.Second, model.Serving)
	if len(r.Starts) != 4 || len(r.Requests) != 1 || l.SlotCount() != 4 {
		t.Fatal(r.Starts, r.Requests, l.Slots)
	}
	first := append([]string(nil), r.Starts...)
	for _, name := range first {
		g.status[name] = "busy"
	}
	restart()
	l = r.phase(5, time.Second, model.Serving)
	for _, slot := range l.Slots {
		if slot.Phase != model.Busy || !slices.Contains(first, slot.Name) {
			t.Fatal(l.Slots)
		}
	}
	if len(r.Starts) != 4 {
		t.Fatal("restart replayed launch")
	}

	g.status[first[1]] = "exited"
	l = r.phase(4, time.Second, model.Serving)
	if len(r.Starts) != 5 || l.SlotCount() != 4 || len(r.Requests) != 1 ||
		!slices.Equal(g.cleaned, []string{first[1]}) || !slices.Equal(g.removed, []string{first[1]}) {
		t.Fatal(r.Starts, r.Requests, l.Slots, g.cleaned, g.removed)
	}
	last := r.Starts[4]
	if slices.Contains(first, last) {
		t.Fatal("reused a runner name")
	}
	g.status[last] = "busy"
	l = r.phase(0, r.p.IdleTimeout+time.Second, model.Serving)
	if len(r.Terminated) != 0 || l.SlotCount() != 4 {
		t.Fatal("idle timer ran with occupied slots")
	}
	for name := range g.status {
		g.status[name] = "exited"
	}
	idle := r.phase(0, time.Second, model.Idle)
	if idle.SlotCount() != 0 || len(g.cleaned) != 5 || len(g.removed) != 5 ||
		len(r.Terminated) != 0 || !idle.Changed.Equal(r.now) {
		t.Fatal(idle, g.cleaned, g.removed, r.Terminated)
	}
	r.phase(0, r.p.IdleTimeout-time.Second, model.Idle)
	r.phase(0, time.Second, model.Deleting)
	if len(r.Terminated) != 1 {
		t.Fatal(r.Terminated)
	}
	r.step(0, time.Second)
	if len(r.step(0, time.Minute)) != 0 {
		t.Fatal("retired VM remains journaled")
	}
}

func TestFourSlotsDrainAfterCleanupFailure(t *testing.T) {
	r, g, restart := setupSlots(t)
	r.phase(4, 0, model.Booting)
	r.phase(4, time.Second, model.Serving)
	names := append([]string(nil), r.Starts...)
	for _, name := range names {
		g.status[name] = "busy"
	}
	g.status[names[0]] = "exited"
	g.cleanErr[names[0]] = errors.New("slot cleanup failed")
	l := r.phase(4, time.Second, model.Draining)
	if l.Slots[0].Phase != model.Failed || len(r.Terminated) != 0 || len(r.Starts) != 4 {
		t.Fatal(l, r.Terminated, r.Starts)
	}

	restart()
	for _, name := range names[1:3] {
		g.status[name] = "exited"
	}
	r.phase(4, time.Second, model.Draining)
	if len(r.Terminated) != 0 || len(r.Starts) != 4 || !slices.Equal(g.removed, names[1:3]) {
		t.Fatal(r.Terminated, r.Starts, g.removed)
	}
	g.status[names[3]] = "exited"
	r.phase(0, time.Second, model.Deleting)
	r.step(0, time.Second)
	g.removeErr = errors.New("registry offline")
	retired := r.phase(0, time.Minute, model.Retired)
	if retired.SlotCount() != 1 || len(r.Terminated) != 1 {
		t.Fatal(retired, r.Terminated)
	}
	restart()
	g.removeErr = nil
	if ls := r.step(0, time.Second); len(ls) != 0 || !slices.Contains(g.removed, names[0]) {
		t.Fatal(ls, g.removed)
	}
}

func TestFourSlotsRejectUnsupportedCapacity(t *testing.T) {
	r, g, _ := setupSlots(t)
	g.capacity = 1
	r.phase(4, 0, model.Booting)
	r.phase(4, time.Second, model.Deleting)
	if len(r.Starts) != 0 || len(r.Terminated) != 1 {
		t.Fatal(r.Starts, r.Terminated)
	}
}

func TestFourSlotsLeaseRunwayAndExpiry(t *testing.T) {
	r, g, _ := setupSlots(t)
	r.phase(4, 0, model.Booting)
	l := r.phase(1, time.Second, model.Serving)
	g.status[r.Starts[0]] = "busy"
	remaining := r.p.StartupTimeout + model.MaxSlotJobDuration
	r.phase(4, l.Expires.Sub(r.now)-remaining, model.Draining)
	if len(r.Starts) != 1 || len(r.Terminated) != 0 {
		t.Fatal(r.Starts, r.Terminated)
	}
	r.phase(4, remaining, model.Deleting)
	if len(r.Terminated) != 1 {
		t.Fatal("hard expiry did not cut off the expired lease")
	}
}

func TestFourSlotsRecoverWithoutResendingLaunch(t *testing.T) {
	r, g, restart := setupSlots(t)
	r.phase(4, 0, model.Booting)
	l := r.phase(4, time.Second, model.Serving)
	first := l.Slots[0].Name
	// Model an exit between sending Start and committing the Waiting receipt.
	l.Slots[0].Phase = model.Starting
	if err := r.db.Save(l, false); err != nil {
		t.Fatal(err)
	}
	for _, name := range r.Starts {
		g.status[name] = "busy"
	}
	restart()
	l = r.phase(4, time.Second, model.Draining)
	if l.Slots[0].Name != first || l.Slots[0].Phase != model.Busy || len(r.Starts) != 4 {
		t.Fatal(l, r.Starts)
	}
	g.status[first] = "exited"
	r.phase(4, time.Second, model.Draining)
	if len(r.Terminated) != 0 || len(r.Starts) != 4 || !slices.Equal(g.removed, []string{first}) {
		t.Fatal(r.Terminated, r.Starts, g.removed)
	}
}

func TestFourSlotsZeroIdleTimeoutDrainsWithoutReuse(t *testing.T) {
	r, g, restart := setupSlots(t)
	r.p.IdleTimeout = 0
	restart()
	r.phase(4, 0, model.Booting)
	r.phase(4, time.Second, model.Serving)
	names := append([]string(nil), r.Starts...)
	for _, name := range names {
		g.status[name] = "busy"
	}
	g.status[names[0]] = "exited"
	r.phase(4, time.Second, model.Draining)
	if len(r.Starts) != 4 || len(r.Terminated) != 0 {
		t.Fatal(r.Starts, r.Terminated)
	}
	for _, name := range names[1:] {
		g.status[name] = "exited"
	}
	r.phase(4, time.Second, model.Deleting)
	if len(r.Starts) != 4 || len(r.Terminated) != 1 {
		t.Fatal(r.Starts, r.Terminated)
	}
}

func TestFourSlotsConfigChangeDrainsExistingLeases(t *testing.T) {
	r, g, restart := setupSlots(t)
	r.p.RunnersPerInstance = 0
	restart()
	r.phase(1, 0, model.Booting)
	old := r.phase(1, time.Second, model.Waiting)
	g.status[old.Runner] = "busy"
	r.p.RunnersPerInstance = 4
	restart()
	r.phase(4, time.Second, model.Busy)
	if len(r.Starts) != 1 || len(r.Terminated) != 0 {
		t.Fatal(r.Starts, r.Terminated)
	}
	g.status[old.Runner] = "exited"
	r.phase(4, time.Second, model.Deleting)
	r.phase(4, time.Second, model.Deleting)
	r.phase(4, time.Minute, model.Booting)
	r.phase(4, time.Second, model.Serving)
	for _, name := range r.Starts[1:] {
		g.status[name] = "busy"
	}
	r.p.RunnersPerInstance = 0
	restart()
	r.phase(4, time.Second, model.Draining)
	if len(r.Starts) != 5 || len(r.Terminated) != 1 {
		t.Fatal(r.Starts, r.Terminated)
	}
}

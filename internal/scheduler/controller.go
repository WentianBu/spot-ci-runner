package scheduler

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"spot-ci-runner/internal/model"
)

// Controller has one writer (Run/Step) per pool. Listener callbacks can arrive
// during slow API calls and only publish demand, never touch cloud resources.
type Controller struct {
	owner    string
	p        model.Pool
	cloud    Cloud
	guest    Guest
	registry Registry
	db       Journal
	log      *slog.Logger
	now      func() time.Time
	wake     chan struct{}
	mu       sync.Mutex
	assigned int
	received time.Time
	started  map[string]bool
	retryAt  time.Time
	nextScan time.Time
}

func New(owner string, p model.Pool, cloud Cloud, guest Guest, registry Registry, db Journal) *Controller {
	return &Controller{owner: owner, p: p, cloud: cloud, guest: guest, registry: registry, db: db,
		log: slog.With("pool", p.Name), now: time.Now, wake: make(chan struct{}, 1), assigned: -1, started: map[string]bool{}}
}

func (c *Controller) Update(n int, started, completed []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.assigned = n
	c.received = c.now()
	for _, name := range started {
		c.started[name] = true
	}
	// A completion wakes the reconciler, but only a confirmed guest exit allows reuse.
	if n >= 0 || len(completed) > 0 {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

func (c *Controller) demand() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.now().Sub(c.received) > 3*time.Minute {
		return -1
	}
	return min(c.assigned, c.p.RunnerCapacity())
}
func (c *Controller) Run(ctx context.Context, interval time.Duration) error {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		if err := c.Step(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		case <-c.wake:
		}
	}
}

func (c *Controller) move(l *model.Lease, to string) error {
	from := l.Phase
	l.Phase = to
	l.Changed = c.now()
	if err := c.db.Save(*l, true); err != nil {
		return err
	}
	c.log.Info("lease", "token", l.Token, "instance", l.ID, "runner", l.Runner, "from", from, "to", to, "zone", l.Offer.Zone, "type", l.Offer.Type, "hourly", l.Offer.HourlyPrice)
	return nil
}

type inventory struct {
	byToken  map[string]model.Instance
	observed map[string]bool
	extra    int
}

// Include regions removed from config while a recorded machine still lives there.
func (c *Controller) inventory(ctx context.Context, ls []model.Lease) inventory {
	regions := map[string]bool{}
	known := map[string]bool{}
	for _, l := range ls {
		if l.Phase != model.Retired {
			regions[l.Offer.Region] = true
			known[l.Token] = true
		}
	}
	if c.demand() > 0 || c.p.MinInstances > 0 || !c.now().Before(c.nextScan) {
		c.nextScan = c.now().Add(5 * time.Minute)
		for _, r := range c.p.Regions {
			regions[r.Name] = true
		}
	}
	type result struct {
		region string
		items  []model.Instance
		err    error
	}
	ch := make(chan result, len(regions))
	for r := range regions {
		go func() {
			call, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			items, err := c.cloud.List(call, r, c.owner)
			ch <- result{r, items, err}
		}()
	}
	var expired []model.Instance
	inv := inventory{byToken: map[string]model.Instance{}, observed: map[string]bool{}}
	for range regions {
		res := <-ch
		if res.err != nil {
			c.log.Warn("inventory unavailable", "region", res.region, "error", res.err)
			continue
		}
		inv.observed[res.region] = true
		for _, v := range res.items {
			if v.Region != res.region || v.Owner != c.owner || v.Pool != c.p.Name || v.ID == "" || v.Token == "" {
				continue
			}
			if known[v.Token] {
				inv.byToken[v.Token] = v
				continue
			}
			if terminal(v.State) {
				continue
			}
			// Quarantine unjournaled machines. Never run a job on an unknown disk.
			inv.extra++
			if !v.Expires.IsZero() && !c.now().Before(v.Expires) {
				expired = append(expired, v)
			} else {
				c.log.Warn("untracked instance reserved until expiry", "instance", v.ID)
			}
		}
	}
	// Finish all regional reads before mutating the cloud inventory.
	for _, v := range expired {
		call, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := c.cloud.Terminate(call, v.Region, v.ID)
		cancel()
		if err != nil {
			c.log.Warn("orphan termination", "instance", v.ID, "error", err)
		}
	}
	return inv
}

func (c *Controller) Step(ctx context.Context) error {
	ls, err := c.db.Load(c.p.Name)
	if err != nil {
		return err
	}
	inv := c.inventory(ctx, ls)
	c.mu.Lock()
	signals := c.started
	c.started = map[string]bool{}
	c.mu.Unlock()
	for i := range ls {
		l := &ls[i]
		if signals[l.Runner] && (l.Phase == model.Waiting || l.Phase == model.Starting) {
			if err = c.move(l, model.Busy); err != nil {
				return err
			}
		}
		if err = c.applySlotSignals(l, signals); err != nil {
			return err
		}
		if err = c.refresh(ctx, l, inv); err != nil {
			return err
		}
	}
	var idle []*model.Lease
	live, active, pending := inv.extra, 0, 0
	for i := range ls {
		l := &ls[i]
		if l.Phase != model.Retired {
			live++
		}
		if l.Capacity > 1 && (l.Phase == model.Idle || l.Phase == model.Serving || l.Phase == model.Draining) {
			active += l.SlotCount()
		}
		switch l.Phase {
		case model.Idle, model.Serving:
			if v, ok := inv.byToken[l.Token]; ok && v.State == "RUNNING" && v.ID == l.ID {
				idle = append(idle, l)
			}
		case model.Busy, model.Waiting, model.Starting:
			active++
		case model.Buying, model.Booting:
			pending += max(1, l.Capacity)
		}
	}
	// Prefer the warmest cache. Do not dispatch to a VM close to forced expiry.
	slices.SortStableFunc(idle, func(a, b *model.Lease) int { return b.Changed.Compare(a.Changed) })
	for _, l := range idle {
		if l.Capacity > 1 {
			started, e := c.fillSlots(ctx, l, active, live)
			if e != nil {
				return e
			}
			active += started
			continue
		}
		if c.p.RunnersPerInstance > 1 {
			// Legacy idle guests have no validated multi-runner capacity.
			if err = c.destroy(ctx, l); err != nil {
				return err
			}
			continue
		}
		if c.now().Add(c.p.StartupTimeout).After(l.Expires) {
			if err = c.destroy(ctx, l); err != nil {
				return err
			}
			continue
		}
		if active < c.demand() {
			if err = c.dispatch(ctx, l, active); err != nil {
				return err
			}
			active++
			continue
		}
		if live > c.p.MaxInstances || (live > c.p.MinInstances && c.now().Sub(l.Changed) >= c.p.IdleTimeout) {
			if err = c.destroy(ctx, l); err != nil {
				return err
			}
			live--
		}
	}
	// Deleting VMs still count against the cap until cloud inventory confirms release.
	reserved := inv.extra
	for _, l := range ls {
		if l.Phase != model.Retired {
			reserved++
		}
	}
	return c.expand(ctx, reserved, active+pending, inv.observed)
}

func (c *Controller) expand(ctx context.Context, reserved, serving int, observed map[string]bool) error {
	need := func() bool {
		n := c.demand()
		return n >= 0 && reserved < c.p.MaxInstances && (n > serving || reserved < c.p.MinInstances) && ctx.Err() == nil
	}
	if !need() || c.now().Before(c.retryAt) {
		return nil
	}
	// An unavailable inventory API cannot establish ownership or recover a
	// lost purchase response. Restrict new purchases to observable regions.
	eligible := c.p
	eligible.Regions = nil
	for _, r := range c.p.Regions {
		if observed[r.Name] {
			eligible.Regions = append(eligible.Regions, r)
		}
	}
	if len(eligible.Regions) == 0 {
		return nil
	}
	offers, warn := Rank(ctx, c.cloud, eligible)
	if warn != nil {
		c.log.Warn("pricing incomplete", "error", warn)
	}
	for need() {
		if len(offers) == 0 {
			c.log.Warn("no eligible spot capacity")
			c.retryAt = c.now().Add(30 * time.Second)
			break
		}
		now := c.now()
		l := model.Lease{Request: model.Request{Owner: c.owner, Pool: c.p.Name, Token: rand.Text(), Expires: now.Add(c.p.MaxLifetime).Truncate(time.Second), Offer: offers[0]}, Created: now}
		if c.p.RunnersPerInstance > 1 {
			l.Capacity = c.p.RunnersPerInstance
		}
		if err := c.move(&l, model.Buying); err != nil {
			return err
		}
		err := c.purchase(ctx, &l)
		if errors.Is(err, model.ErrCapacity) {
			offers = offers[1:]
			continue
		}
		if errors.Is(err, model.ErrRejected) {
			c.retryAt = c.now().Add(time.Minute)
			break
		}
		if err != nil {
			return err
		}
		reserved++
		serving += max(1, l.Capacity)
		if l.ID == "" {
			break
		}
	}
	return nil
}

func (c *Controller) purchase(ctx context.Context, l *model.Lease) error {
	call, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	id, err := c.cloud.Create(call, l.Request)
	if err == nil && id != "" {
		l.ID = id
		return c.move(l, model.Booting)
	}
	c.log.Warn("purchase", "token", l.Token, "error", err)
	if errors.Is(err, model.ErrCapacity) || errors.Is(err, model.ErrRejected) {
		if e := c.move(l, model.Retired); e != nil {
			return e
		}
		return err
	}
	// Preserve identical intent on ambiguous transport errors.
	return nil
}

func (c *Controller) refresh(ctx context.Context, l *model.Lease, inv inventory) error {
	if l.Phase == model.Retired {
		return c.removeRetiredRegistrations(ctx, l)
	}
	v, found := inv.byToken[l.Token]
	now := c.now()
	if found && (v.Region != l.Offer.Region || (l.ID != "" && l.ID != v.ID)) {
		return fmt.Errorf("lease %s: cloud identity mismatch", l.Token)
	}
	if found && terminal(v.State) {
		return c.retire(ctx, l)
	}
	if l.Phase == model.Buying {
		if found {
			l.ID = v.ID
			if err := c.move(l, model.Booting); err != nil {
				return err
			}
		} else {
			if !inv.observed[l.Offer.Region] {
				return nil
			}
			if now.Sub(l.Created) >= c.p.StartupTimeout {
				return c.retire(ctx, l)
			}
			if c.demand() <= 0 || now.Sub(l.Created) < 15*time.Second || l.Offer.HourlyPrice > c.p.Pricing.MaxHourlyPrice {
				return nil
			}
			err := c.purchase(ctx, l)
			if errors.Is(err, model.ErrCapacity) || errors.Is(err, model.ErrRejected) {
				return nil
			}
			return err
		}
	}
	if !found && inv.observed[l.Offer.Region] {
		// A successful but empty list can be eventual consistency, especially after creation.
		if l.MissingSince.IsZero() {
			l.MissingSince = now
			return c.db.Save(*l, false)
		}
		if now.Sub(l.MissingSince) >= time.Minute {
			return c.retire(ctx, l)
		}
		return nil
	}
	if found && !l.MissingSince.IsZero() {
		l.MissingSince = time.Time{}
		if err := c.db.Save(*l, false); err != nil {
			return err
		}
	}
	// Tencent can drop tag-based authorization while a release is in progress.
	// Keep the lease reserved and wait for inventory to confirm disappearance.
	if found && v.State == "TERMINATING" && l.Phase == model.Deleting {
		return nil
	}
	if l.Phase == model.Deleting || !now.Before(l.Expires) {
		return c.destroy(ctx, l)
	}
	if l.Phase == model.Booting && now.Sub(l.Created) >= c.p.StartupTimeout {
		c.retryAt = now.Add(time.Minute)
		return c.destroy(ctx, l)
	}
	if !found {
		return nil
	}
	switch v.State {
	case "STOPPED", "SHUTDOWN", "FAILED", "LAUNCH_FAILED", "STOPPING":
		return c.destroy(ctx, l)
	case "RUNNING":
	default:
		return nil
	}
	if l.Capacity > 1 {
		return c.refreshSlots(ctx, l)
	}
	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	switch l.Phase {
	case model.Booting:
		if err := c.guest.Ready(call, v.Region, l.ID); err != nil {
			c.log.Warn("guest not ready", "instance", l.ID, "error", err)
			return nil
		}
		return c.move(l, model.Idle)
	case model.Starting, model.Waiting, model.Busy:
		status, err := c.guest.Status(call, v.Region, l.ID, l.Runner)
		if err != nil {
			c.log.Warn("guest status", "instance", l.ID, "error", err)
			if l.UnhealthySince.IsZero() {
				l.UnhealthySince = now
				return c.db.Save(*l, false)
			}
			if now.Sub(l.UnhealthySince) >= c.p.StartupTimeout && l.Phase != model.Busy {
				return c.destroy(ctx, l)
			}
			return nil
		}
		if !l.UnhealthySince.IsZero() {
			l.UnhealthySince = time.Time{}
			if err = c.db.Save(*l, false); err != nil {
				return err
			}
		}
		switch status {
		case "exited":
			if l.Discard || c.p.IdleTimeout == 0 {
				return c.destroy(ctx, l)
			}
			if err = c.move(l, model.Cleaning); err != nil {
				return err
			}
			return c.clean(ctx, l)
		case "busy":
			if l.Phase != model.Busy {
				return c.move(l, model.Busy)
			}
		case "running":
			if l.Phase == model.Busy {
				return nil
			}
			if now.Sub(l.Changed) >= c.p.StartupTimeout {
				return c.destroy(ctx, l)
			}
			if l.Phase == model.Starting {
				return c.move(l, model.Waiting)
			}
		default:
			c.retryAt = now.Add(time.Minute)
			return c.destroy(ctx, l)
		}
	case model.Cleaning:
		return c.clean(ctx, l)
	case model.Idle:
	default:
		return fmt.Errorf("invalid phase %q", l.Phase)
	}
	return nil
}

func (c *Controller) dispatch(ctx context.Context, l *model.Lease, active int) error {
	// If we crash after sending the command but before recording its
	// receipt, let any running job finish but never recycle that machine.
	l.Discard = true
	l.Runner = "spot-" + rand.Text()
	if err := c.move(l, model.Starting); err != nil {
		return err
	}
	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	jit, err := c.registry.JIT(call, l.Runner)
	if err != nil || jit == "" {
		c.log.Warn("JIT request failed", "runner", l.Runner)
		c.retryAt = c.now().Add(time.Minute)
		return c.destroy(ctx, l)
	}
	if c.demand() <= active {
		return c.destroy(ctx, l)
	}
	if err = c.guest.Start(call, l.Offer.Region, l.ID, l.Runner, jit); err != nil {
		// The guest may already be executing. Recover via Status instead of resending JIT.
		c.log.Warn("runner launch unconfirmed", "instance", l.ID)
		return nil
	}
	l.Discard = false
	return c.move(l, model.Waiting)
}

func (c *Controller) clean(ctx context.Context, l *model.Lease) error {
	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := c.guest.Clean(call, l.Offer.Region, l.ID, l.Runner); err != nil {
		c.retryAt = c.now().Add(time.Minute)
		c.log.Warn("cleanup failed", "instance", l.ID, "error", err)
		return c.destroy(ctx, l)
	}
	if err := c.unregister(ctx, l); err != nil {
		return err
	}
	if l.Runner != "" {
		return c.destroy(ctx, l)
	}
	return c.move(l, model.Idle)
}

func (c *Controller) destroy(ctx context.Context, l *model.Lease) error {
	if l.Phase != model.Deleting {
		if err := c.move(l, model.Deleting); err != nil {
			return err
		}
	}
	call, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := c.cloud.Terminate(call, l.Offer.Region, l.ID); err != nil {
		c.log.Warn("terminate", "instance", l.ID, "error", err)
	}
	return nil
}

func (c *Controller) retire(ctx context.Context, l *model.Lease) error {
	if err := c.move(l, model.Retired); err != nil {
		return err
	}
	return c.removeRetiredRegistrations(ctx, l)
}
func (c *Controller) unregister(ctx context.Context, l *model.Lease) error {
	if l.Runner == "" {
		return nil
	}
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := c.registry.Remove(call, l.Runner); err != nil {
		c.log.Warn("runner removal pending", "runner", l.Runner)
		return nil
	}
	l.Runner = ""
	if l.Phase == model.Retired {
		return c.db.Save(*l, false)
	}
	return nil
}

// SetClock selects the simulation clock before starting the controller.
func (c *Controller) SetClock(now func() time.Time) { c.now = now }

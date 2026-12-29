package scheduler

import (
	"context"
	"crypto/rand"
	"fmt"
	"slices"
	"time"

	"spot-ci-runner/internal/model"
)

func (c *Controller) applySlotSignals(l *model.Lease, started map[string]bool) error {
	if l.Phase != model.Serving && l.Phase != model.Draining {
		return nil
	}
	changed := false
	for i := range l.Slots {
		slot := &l.Slots[i]
		if started[slot.Name] && (slot.Phase == model.Starting || slot.Phase == model.Waiting) {
			// A pending launch still needs to quarantine the guest if its receipt was lost.
			if slot.Phase == model.Starting {
				l.Phase = model.Draining
			}
			slot.Phase = model.Busy
			slot.Changed = c.now()
			changed = true
		}
	}
	if changed {
		return c.db.Save(*l, true)
	}
	return nil
}

func (c *Controller) refreshSlots(ctx context.Context, l *model.Lease) error {
	switch l.Phase {
	case model.Booting:
		if l.Capacity != c.p.RunnersPerInstance {
			return c.destroy(ctx, l)
		}
		guest, ok := c.guest.(CapacityGuest)
		if !ok {
			c.log.Warn("guest client does not support querying capacity", "instance", l.ID)
			if err := c.drainSlots(l); err != nil {
				return err
			}
			return c.destroy(ctx, l)
		}
		call, cancel := context.WithTimeout(ctx, 60*time.Second)
		capacity, err := guest.Capacity(call, l.Offer.Region, l.ID)
		cancel()
		if err != nil {
			c.log.Warn("guest capacity unavailable", "instance", l.ID, "error", err)
			return nil
		}
		if capacity != l.Capacity {
			c.log.Warn("guest capacity mismatch", "instance", l.ID, "configured", l.Capacity, "received", capacity)
			if err := c.drainSlots(l); err != nil {
				return err
			}
			return c.destroy(ctx, l)
		}
		call, cancel = context.WithTimeout(ctx, 60*time.Second)
		err = c.guest.Ready(call, l.Offer.Region, l.ID)
		cancel()
		if err != nil {
			c.log.Warn("guest not ready", "instance", l.ID, "error", err)
			return nil
		}
		return c.move(l, model.Idle)
	case model.Idle, model.Serving, model.Draining:
	default:
		return fmt.Errorf("invalid multi-runner lease phase %q", l.Phase)
	}

	if l.Capacity != c.p.RunnersPerInstance {
		if err := c.drainSlots(l); err != nil {
			return err
		}
	}
	before := l.SlotCount()
	for i := range l.Slots {
		if l.Slots[i].Name != "" {
			if err := c.refreshSlot(ctx, l, &l.Slots[i]); err != nil {
				return err
			}
		}
	}
	if slotsStopped(l) {
		switch l.Phase {
		case model.Draining:
			return c.destroy(ctx, l)
		case model.Serving:
			return c.move(l, model.Idle)
		}
	}
	if l.SlotCount() != before {
		return c.db.Save(*l, false)
	}
	return nil
}

// A pending registration removal does not occupy a guest slot after cleanup.
func slotsStopped(l *model.Lease) bool {
	for _, slot := range l.Slots {
		if slot.Name != "" && slot.Phase != model.Failed && slot.Phase != model.Removing {
			return false
		}
	}
	return true
}

func (c *Controller) drainSlots(l *model.Lease) error {
	if l.Phase == model.Draining {
		return nil
	}
	c.retryAt = c.now().Add(time.Minute)
	return c.move(l, model.Draining)
}

func (c *Controller) refreshSlot(ctx context.Context, l *model.Lease, slot *model.RunnerSlot) error {
	switch slot.Phase {
	case model.Starting:
		// Recovery never resends a launch whose durable intent outlived its receipt.
		if err := c.drainSlots(l); err != nil {
			return err
		}
	case model.Waiting, model.Busy:
	case model.Cleaning:
		return c.cleanSlot(ctx, l, slot)
	case model.Removing:
		c.removeSlotRegistration(ctx, slot)
		return nil
	case model.Failed:
		return nil
	default:
		return fmt.Errorf("invalid runner slot phase %q", slot.Phase)
	}

	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	status, err := c.guest.Status(call, l.Offer.Region, l.ID, slot.Name)
	cancel()
	if err != nil {
		c.log.Warn("guest slot status", "instance", l.ID, "runner", slot.Name, "error", err)
		if slot.UnhealthySince.IsZero() {
			slot.UnhealthySince = c.now()
			return c.db.Save(*l, false)
		}
		if c.now().Sub(slot.UnhealthySince) >= c.p.StartupTimeout {
			// An unreachable guest does not prove that a runner has stopped.
			return c.drainSlots(l)
		}
		return nil
	}

	wasUnhealthy := !slot.UnhealthySince.IsZero()
	slot.UnhealthySince = time.Time{}
	switch status {
	case "exited":
		if c.p.IdleTimeout == 0 && l.Phase != model.Draining {
			if err := c.move(l, model.Draining); err != nil {
				return err
			}
		}
		if err := c.moveSlot(l, slot, model.Cleaning); err != nil {
			return err
		}
		return c.cleanSlot(ctx, l, slot)
	case "busy":
		if slot.Phase != model.Busy {
			return c.moveSlot(l, slot, model.Busy)
		}
	case "running":
		startupExpired := c.now().Sub(slot.Changed) >= c.p.StartupTimeout
		jobWindowExpired := l.Expires.Sub(c.now()) <= model.MaxSlotJobDuration
		if slot.Phase != model.Busy && (startupExpired || jobWindowExpired) {
			// Withdraw an unassigned listener before treating it as stopped.
			// On an ambiguous removal, keep polling for a possible running job.
			if err := c.drainSlots(l); err != nil {
				return err
			}
			call, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := c.registry.Remove(call, slot.Name)
			cancel()
			if err == nil {
				return c.moveSlot(l, slot, model.Failed)
			}
			c.log.Warn("runner removal pending", "runner", slot.Name)
		}
	case "failed":
		// Leave time for a late TAT receipt if launch confirmation was lost.
		if slot.Phase != model.Starting || c.now().Sub(slot.Changed) >= c.p.StartupTimeout {
			return c.failSlot(l, slot)
		}
	default:
		return c.drainSlots(l)
	}
	if wasUnhealthy {
		return c.db.Save(*l, false)
	}
	return nil
}

func (c *Controller) moveSlot(l *model.Lease, slot *model.RunnerSlot, phase string) error {
	slot.Phase = phase
	slot.Changed = c.now()
	if err := c.db.Save(*l, true); err != nil {
		return err
	}
	c.log.Info("runner slot", "instance", l.ID, "runner", slot.Name, "phase", phase)
	return nil
}

func (c *Controller) failSlot(l *model.Lease, slot *model.RunnerSlot) error {
	if err := c.drainSlots(l); err != nil {
		return err
	}
	return c.moveSlot(l, slot, model.Failed)
}

func (c *Controller) fillSlots(ctx context.Context, l *model.Lease, active, live int) (int, error) {
	deadline := c.now().Add(c.p.StartupTimeout + model.MaxSlotJobDuration)
	if !deadline.Before(l.Expires) {
		if slotsStopped(l) {
			return 0, c.destroy(ctx, l)
		}
		return 0, c.drainSlots(l)
	}
	started := 0
	for l.SlotCount() < l.Capacity && active+started < c.demand() &&
		(l.Phase == model.Idle || l.Phase == model.Serving) && ctx.Err() == nil {
		if !c.now().Add(c.p.StartupTimeout + model.MaxSlotJobDuration).Before(l.Expires) {
			break
		}
		if err := c.dispatchSlot(ctx, l, active+started); err != nil {
			return started, err
		}
		started++
	}
	if l.Phase == model.Idle && live > c.p.MinInstances && c.now().Sub(l.Changed) >= c.p.IdleTimeout {
		return started, c.destroy(ctx, l)
	}
	return started, nil
}

func (c *Controller) dispatchSlot(ctx context.Context, l *model.Lease, active int) error {
	slot := model.RunnerSlot{Name: "spot-" + rand.Text(), Phase: model.Starting, Changed: c.now()}
	index := slices.IndexFunc(l.Slots[:], func(s model.RunnerSlot) bool { return s.Name == "" })
	if index < 0 {
		return fmt.Errorf("lease %s has no free runner slot", l.Token)
	}
	current := &l.Slots[index]
	*current = slot
	if l.Phase != model.Serving {
		if err := c.move(l, model.Serving); err != nil {
			return err
		}
	} else if err := c.db.Save(*l, true); err != nil {
		return err
	}

	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	jit, err := c.registry.JIT(call, current.Name)
	if err != nil || jit == "" {
		c.log.Warn("JIT request failed", "runner", current.Name)
		return c.failSlot(l, current)
	}
	if c.demand() <= active || !c.now().Add(c.p.StartupTimeout+model.MaxSlotJobDuration).Before(l.Expires) {
		return c.moveSlot(l, current, model.Removing)
	}
	if err = c.guest.Start(call, l.Offer.Region, l.ID, current.Name, jit); err != nil {
		c.log.Warn("runner launch unconfirmed", "instance", l.ID, "runner", current.Name)
		return c.drainSlots(l)
	}
	return c.moveSlot(l, current, model.Waiting)
}

func (c *Controller) cleanSlot(ctx context.Context, l *model.Lease, slot *model.RunnerSlot) error {
	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	err := c.guest.Clean(call, l.Offer.Region, l.ID, slot.Name)
	cancel()
	if err != nil {
		c.log.Warn("guest slot cleanup failed", "instance", l.ID, "runner", slot.Name, "error", err)
		return c.failSlot(l, slot)
	}
	if err := c.moveSlot(l, slot, model.Removing); err != nil {
		return err
	}
	c.removeSlotRegistration(ctx, slot)
	return nil
}

func (c *Controller) removeSlotRegistration(ctx context.Context, slot *model.RunnerSlot) {
	if slot.Name == "" {
		return
	}
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := c.registry.Remove(call, slot.Name); err != nil {
		c.log.Warn("runner removal pending", "runner", slot.Name)
		return
	}
	*slot = model.RunnerSlot{}
}

func (c *Controller) removeRetiredRegistrations(ctx context.Context, l *model.Lease) error {
	if err := c.unregister(ctx, l); err != nil {
		return err
	}
	if l.SlotCount() == 0 {
		return nil
	}
	for i := range l.Slots {
		c.removeSlotRegistration(ctx, &l.Slots[i])
	}
	return c.db.Save(*l, false)
}

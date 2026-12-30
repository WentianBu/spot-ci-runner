package gh

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
)

const queueRecoveryCooldown = time.Hour

var errQueueRecovery = errors.New("rebuild listener after persistent GitHub queue mismatch")

type queueObservation struct {
	first   time.Time
	samples int
}

// queueMonitor is carried across sessions, but only one session's worker owns
// it at a time. A failed read breaks the observation streak, not the recovery budget.
type queueMonitor struct {
	observed                map[queueJobID]queueObservation
	nextCheck, lastRecovery time.Time
	recovered, alerted      queueJobID
}

func (m *queueMonitor) observe(now time.Time, jobs map[queueJobID]struct{}, empty bool, interval time.Duration) (id queueJobID, recover, alert bool) {
	if !empty || len(jobs) == 0 {
		m.observed = nil
		m.recovered, m.alerted = queueJobID{}, queueJobID{}
		return
	}
	// A different job can replace a stalled one between two scans.
	// Preserve the pool cooldown, but retire the old incident.
	if _, ok := jobs[m.recovered]; !ok {
		m.recovered = queueJobID{}
	}
	if _, ok := jobs[m.alerted]; !ok {
		m.alerted = queueJobID{}
	}
	next := make(map[queueJobID]queueObservation, len(jobs))
	for job := range jobs {
		observation := m.observed[job]
		if observation.samples == 0 {
			observation.first = now
		}
		observation.samples++
		next[job] = observation
		if observation.samples >= 4 && now.Sub(observation.first) >= 3*interval && id.job == 0 {
			id = job
		}
	}
	m.observed = next
	if id.job == 0 {
		return
	}
	if m.recovered.job == 0 && (m.lastRecovery.IsZero() || now.Sub(m.lastRecovery) >= queueRecoveryCooldown) {
		m.lastRecovery, m.recovered = now, id
		return id, true, false
	}
	if m.alerted.job == 0 {
		m.alerted = id
		return id, false, true
	}
	return
}

func (c *Client) checkQueue(ctx context.Context, m *queueMonitor, activity *atomic.Bool, recover context.CancelCauseFunc) {
	interval := c.queue.interval
	if m.nextCheck.IsZero() {
		m.nextCheck = time.Now().Add(interval)
	}
	for {
		timer := time.NewTimer(time.Until(m.nextCheck))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}

		active := activity.Swap(false)
		check, cancel := context.WithTimeout(ctx, time.Minute)
		jobs, err := c.queue.queued(check)
		var empty bool
		if err == nil && len(jobs) > 0 {
			// Take a fresh independent snapshot after the Actions scan. This
			// read can only veto or request recovery, never publish demand.
			var stats *scaleset.RunnerScaleSetStatistic
			stats, err = c.readStats(check)
			empty = err == nil && noScaleSetJobs(stats) && !active && !activity.Load()
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		m.nextCheck = now.Add(interval)
		if err != nil {
			m.observed = nil
			var status *queueStatusError
			var limit *scaleset.RateLimitError
			switch {
			case errors.As(err, &status) && status.retryAt.After(m.nextCheck):
				m.nextCheck = status.retryAt
			case errors.As(err, &limit) && limit.RetryAfter > interval:
				m.nextCheck = now.Add(limit.RetryAfter)
			}
			slog.Warn("GitHub queue cross-check unavailable", "scale_set_id", c.scaleSetID, "error", safeQueueError(err))
			continue
		}
		id, rebuild, alert := m.observe(now, jobs, empty, interval)
		if rebuild || alert {
			message := "GitHub Actions job still queued with no scale set jobs"
			if rebuild {
				message = "GitHub Actions queue mismatch requests listener recovery"
			}
			slog.Warn(message, "scale_set_id", c.scaleSetID, "run_id", id.run, "actions_job_id", id.job)
		}
		if rebuild {
			recover(errQueueRecovery)
			return
		}
	}
}

func safeQueueError(err error) error {
	var status *queueStatusError
	if errors.As(err, &status) {
		return status
	}
	// Errors from the REST client have already been sanitized. Raw Scale Set
	// errors are wrapped in queueStatsError and reduced to known categories.
	var stats *queueStatsError
	if errors.As(err, &stats) {
		return githubError("read GitHub scale set stats", stats.error)
	}
	return err
}

type queueStatsError struct{ error }

func (e *queueStatsError) Unwrap() error { return e.error }

func noScaleSetJobs(s *scaleset.RunnerScaleSetStatistic) bool {
	return s.TotalAvailableJobs == 0 && s.TotalAcquiredJobs == 0 &&
		s.TotalAssignedJobs == 0 && s.TotalRunningJobs == 0
}

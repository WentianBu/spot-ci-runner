package gh

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	rand "math/rand/v2"
	"slices"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

const (
	sessionOpenTimeout      = 30 * time.Second
	sessionOperationTimeout = 15 * time.Second
	minReconnectDelay       = time.Second
	maxReconnectDelay       = 30 * time.Second
)

var errInvalidStatistics = errors.New("invalid assigned-job statistics")

// Run drives one listener until ctx ends. The callback is serialized and may
// see repeated runner events. An assigned count of -1 freezes new starts.
func (c *Client) Run(ctx context.Context, update func(assigned int, started, completed []string)) error {
	if update == nil {
		return errors.New("GitHub scale set update callback is required")
	}
	if !c.running.CompareAndSwap(false, true) {
		return errors.New("GitHub scale set listener is already running")
	}
	defer c.running.Store(false)

	frozen := false
	backoff := minReconnectDelay
	var monitor queueMonitor
	var pending handledBatch
	var sessionNumber int
	for ctx.Err() == nil {
		operation := "open GitHub scale set session"
		openCtx, cancel := context.WithTimeout(ctx, sessionOpenTimeout)
		session, err := c.api.MessageSessionClient(withoutRetries(openCtx), c.scaleSetID, c.owner)
		cancel()
		if err == nil && ctx.Err() == nil {
			operation = "listen for GitHub scale set jobs"
			sessionNumber++
			log := slog.With("scale_set_id", c.scaleSetID, "listener_session", sessionNumber)
			pollCtx, stopPoll := context.WithCancelCause(ctx)
			var active atomic.Bool
			monitorDone := make(chan struct{})
			if c.queue == nil || c.maxRunners == 0 {
				close(monitorDone)
			} else {
				go func() {
					defer close(monitorDone)
					c.checkQueue(pollCtx, &monitor, &active, stopPoll)
				}()
			}
			queue := &listenerSession{
				MessageSessionClient: session, pollCtx: pollCtx, pending: &pending, log: log,
			}
			scaler := &jobScaler{
				client:  c,
				session: session,
				log:     log,
				pending: &pending,
				active:  &active,
				update: func(assigned int, started, completed []string) {
					frozen = false
					update(assigned, started, completed)
				},
			}
			l, listenErr := listener.New(queue, listener.Config{
				ScaleSetID: c.scaleSetID,
				MaxRunners: c.maxRunners,
			})
			if listenErr == nil {
				listenErr = l.Run(ctx, scaler)
			}
			stopPoll(nil)
			<-monitorDone
			err = listenErr
			if errors.Is(context.Cause(pollCtx), errQueueRecovery) {
				err = errors.Join(errQueueRecovery, listenErr)
			} else {
				monitor.observed = nil
			}
			if scaler.polled {
				backoff = minReconnectDelay
			}
		}

		if ctx.Err() == nil && !frozen {
			frozen = true
			update(-1, nil, nil)
			slog.Warn("GitHub scale set disconnected", "scale_set_id", c.scaleSetID,
				"error", githubError(operation, err))
		}
		if session != nil {
			c.closeSession(ctx, session)
		}
		if ctx.Err() != nil {
			break
		}

		delay := min(maxReconnectDelay, backoff+rand.N(backoff/2))
		var limit *scaleset.RateLimitError
		if errors.As(err, &limit) {
			delay = max(delay, limit.RetryAfter)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		backoff = min(maxReconnectDelay, 2*backoff)
	}
	return ctx.Err()
}

func (c *Client) closeSession(ctx context.Context, session *scaleset.MessageSessionClient) {
	// A canceled poll must still release this listener's session. An invalid
	// create response has no session ID that we can safely delete.
	if session.Session().SessionID == [16]byte{} {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionOperationTimeout)
	defer cancel()
	if err := session.Close(ctx); err != nil && !errors.Is(err, scaleset.NotFoundError) {
		slog.Warn("GitHub scale set session cleanup failed", "scale_set_id", c.scaleSetID,
			"error", githubError("close GitHub scale set session", err))
	}
}

type listenerSession struct {
	*scaleset.MessageSessionClient
	pollCtx context.Context
	pending *handledBatch
	log     *slog.Logger
}

func (s listenerSession) GetMessage(_ context.Context, lastID, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	// Let Run freeze scaling on a failed poll before waiting to retry. The
	// SDK still refreshes expired queue credentials and retries with them.
	if err := context.Cause(s.pollCtx); err != nil {
		return nil, err
	}
	return s.MessageSessionClient.GetMessage(withoutRetries(s.pollCtx), lastID, capacity)
}

func (s listenerSession) DeleteMessage(ctx context.Context, id int) error {
	// The SDK listener acknowledges handled batches with cancellation removed.
	ctx, cancel := context.WithTimeout(ctx, sessionOperationTimeout)
	defer cancel()
	err := s.MessageSessionClient.DeleteMessage(withoutRetries(ctx), id)
	if err != nil {
		s.log.Warn("GitHub scale set message acknowledgement failed", "message_id", id, "error", githubError("acknowledge message", err))
	} else {
		s.log.Info("GitHub scale set message acknowledged", "message_id", id)
		*s.pending = handledBatch{}
	}
	return err
}

// The SDK processes one batch at a time. Retain a successfully handled but
// unacknowledged batch across reconnects, including a successful partial acquire.
type handledBatch struct {
	valid, acquired, delivered bool
	id                         int
	offered                    []int64
	started, completed         []string
}

type jobScaler struct {
	client   *Client
	session  *scaleset.MessageSessionClient
	update   func(assigned int, started, completed []string)
	assigned int
	polled   bool
	pending  *handledBatch
	log      *slog.Logger
	active   *atomic.Bool
}

func (s *jobScaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if msg == nil {
		return s.refreshStats(ctx)
	}
	if err := s.recordStats(msg.Statistics); err != nil {
		return err
	}

	if msg.MessageID == listener.InitialMessageID {
		s.update(s.assigned, nil, nil)
		return nil
	}

	var ids []int64
	if s.client.maxRunners > 0 {
		seen := make(map[int64]bool, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			if job != nil && job.RunnerRequestID > 0 && !seen[job.RunnerRequestID] {
				ids = append(ids, job.RunnerRequestID)
				seen[job.RunnerRequestID] = true
			}
		}
	}
	slices.Sort(ids)
	batch := s.pending
	if !batch.valid || batch.id != msg.MessageID || !slices.Equal(batch.offered, ids) {
		*batch = handledBatch{valid: true, id: msg.MessageID, offered: ids}
	}
	if len(ids) > 0 || len(msg.JobAssignedMessages) > 0 || len(msg.JobStartedMessages) > 0 {
		s.active.Store(true)
	}
	log := s.log.With("message_id", msg.MessageID)
	for _, job := range msg.JobAvailableMessages {
		if job != nil {
			logJob(log, "available", job.JobMessageBase)
		}
	}
	if len(ids) > 0 && !batch.acquired {
		log.Info("GitHub scale set acquire requested", "request_ids", ids)
		acquireCtx, cancel := context.WithTimeout(ctx, sessionOperationTimeout)
		accepted, err := s.session.AcquireJobs(withoutRetries(acquireCtx), ids)
		cancel()
		if err != nil {
			log.Warn("GitHub scale set acquire failed", "request_ids", ids, "error", githubError("acquire jobs", err))
			return fmt.Errorf("acquire offered jobs: %w", err)
		}
		batch.acquired = true
		outcome := "full"
		if len(accepted) != len(ids) {
			outcome = "partial"
		}
		log.Info("GitHub scale set acquire returned", "request_ids", ids, "acquired_ids", accepted, "outcome", outcome)
	} else if len(ids) > 0 {
		log.Info("GitHub scale set acquire already handled", "request_ids", ids)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	var started, completed []string
	for _, job := range msg.JobAssignedMessages {
		if job != nil {
			logJob(log, "assigned", job.JobMessageBase)
		}
	}
	for _, job := range msg.JobStartedMessages {
		if job == nil {
			continue
		}
		logJob(log, "started", job.JobMessageBase)
		if job.RunnerName != "" {
			started = append(started, job.RunnerName)
		}
	}
	for _, job := range msg.JobCompletedMessages {
		if job == nil {
			continue
		}
		event := "completed"
		if job.Result == "canceled" || job.Result == "cancelled" {
			event = "canceled"
		}
		logJob(log, event, job.JobMessageBase)
		if job.RunnerName != "" {
			completed = append(completed, job.RunnerName)
		}
	}
	if batch.delivered && slices.Equal(batch.started, started) && slices.Equal(batch.completed, completed) {
		s.update(s.assigned, nil, nil)
	} else {
		batch.started, batch.completed = slices.Clone(started), slices.Clone(completed)
		batch.delivered = true
		s.update(s.assigned, started, completed)
	}
	s.polled = true
	return nil
}

func logJob(log *slog.Logger, event string, job scaleset.JobMessageBase) {
	log.Info("GitHub scale set job", "event", event, "request_id", job.RunnerRequestID, "run_id", job.WorkflowRunID)
}

func (c *Client) readStats(ctx context.Context) (*scaleset.RunnerScaleSetStatistic, error) {
	refreshCtx, cancel := context.WithTimeout(ctx, sessionOperationTimeout)
	defer cancel()
	set, err := c.api.GetRunnerScaleSetByID(withoutRetries(refreshCtx), c.scaleSetID)
	if err != nil {
		return nil, &queueStatsError{err}
	}
	if set == nil || set.ID != c.scaleSetID || set.Statistics == nil {
		return nil, &queueStatsError{errInvalidStatistics}
	}
	stats := set.Statistics
	if stats.TotalAvailableJobs < 0 || stats.TotalAcquiredJobs < 0 || stats.TotalAssignedJobs < 0 || stats.TotalRunningJobs < 0 {
		return nil, &queueStatsError{errInvalidStatistics}
	}
	return stats, nil
}

func (s *jobScaler) refreshStats(ctx context.Context) error {
	// An idle poll carries no statistics. A refresh catches demand changes
	// that happened after the previous message's job acquisition.
	stats, err := s.client.readStats(ctx)
	if err != nil {
		return fmt.Errorf("refresh GitHub scale set statistics: %w", err)
	}
	if err := s.recordStats(stats); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.update(s.assigned, nil, nil)
	s.polled = true
	return nil
}

func (s *jobScaler) recordStats(stats *scaleset.RunnerScaleSetStatistic) error {
	if stats != nil {
		if stats.TotalAssignedJobs < 0 {
			return errInvalidStatistics
		}
		s.assigned = stats.TotalAssignedJobs
		if !noScaleSetJobs(stats) {
			s.active.Store(true)
		}
	}
	return nil
}

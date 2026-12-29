package gh

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	rand "math/rand/v2"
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
	for ctx.Err() == nil {
		operation := "open GitHub scale set session"
		openCtx, cancel := context.WithTimeout(ctx, sessionOpenTimeout)
		session, err := c.api.MessageSessionClient(withoutRetries(openCtx), c.scaleSetID, c.owner)
		cancel()
		if err == nil && ctx.Err() == nil {
			operation = "listen for GitHub scale set jobs"
			scaler := &jobScaler{
				client:  c,
				session: session,
				update: func(assigned int, started, completed []string) {
					frozen = false
					update(assigned, started, completed)
				},
			}
			l, listenErr := listener.New(listenerSession{session}, listener.Config{
				ScaleSetID: c.scaleSetID,
				MaxRunners: c.maxRunners,
			})
			if listenErr == nil {
				listenErr = l.Run(ctx, scaler)
			}
			err = listenErr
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
}

func (s listenerSession) GetMessage(ctx context.Context, lastID, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	// Let Run freeze scaling on a failed poll before waiting to retry. The
	// SDK still refreshes expired queue credentials and retries with them.
	return s.MessageSessionClient.GetMessage(withoutRetries(ctx), lastID, capacity)
}

func (s listenerSession) DeleteMessage(ctx context.Context, id int) error {
	// The SDK listener acknowledges handled batches with cancellation removed.
	ctx, cancel := context.WithTimeout(ctx, sessionOperationTimeout)
	defer cancel()
	return s.MessageSessionClient.DeleteMessage(withoutRetries(ctx), id)
}

type jobScaler struct {
	client   *Client
	session  *scaleset.MessageSessionClient
	update   func(assigned int, started, completed []string)
	assigned int
	polled   bool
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

	if s.client.maxRunners > 0 && len(msg.JobAvailableMessages) > 0 {
		// The service enforces the capacity sent with the poll. A successful
		// acquire may return only a subset and never supplies a demand count.
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		seen := make(map[int64]struct{}, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			if job == nil || job.RunnerRequestID <= 0 {
				continue
			}
			if _, duplicate := seen[job.RunnerRequestID]; !duplicate {
				ids = append(ids, job.RunnerRequestID)
				seen[job.RunnerRequestID] = struct{}{}
			}
		}
		if len(ids) > 0 {
			acquireCtx, cancel := context.WithTimeout(ctx, sessionOperationTimeout)
			_, err := s.session.AcquireJobs(withoutRetries(acquireCtx), ids)
			cancel()
			if err != nil {
				return fmt.Errorf("acquire offered jobs: %w", err)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	var started, completed []string
	for _, job := range msg.JobStartedMessages {
		if job != nil && job.RunnerName != "" {
			started = append(started, job.RunnerName)
		}
	}
	for _, job := range msg.JobCompletedMessages {
		if job != nil && job.RunnerName != "" {
			completed = append(completed, job.RunnerName)
		}
	}
	s.update(s.assigned, started, completed)
	s.polled = s.polled || msg.MessageID != listener.InitialMessageID
	return nil
}

func (s *jobScaler) refreshStats(ctx context.Context) error {
	// An idle poll carries no statistics. A refresh also catches demand
	// changes that happened after the previous message's job acquisition.
	refreshCtx, cancel := context.WithTimeout(ctx, sessionOperationTimeout)
	defer cancel()
	set, err := s.client.api.GetRunnerScaleSetByID(withoutRetries(refreshCtx), s.client.scaleSetID)
	if err != nil {
		return fmt.Errorf("refresh GitHub scale set statistics: %w", err)
	}
	if set == nil || set.ID != s.client.scaleSetID {
		return errInvalidStatistics
	}
	if err := s.recordStats(set.Statistics); err != nil {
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
	}
	return nil
}

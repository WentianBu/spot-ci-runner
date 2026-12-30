package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

const (
	sessionPath = setPath + "/17/sessions"
	firstID     = "5bb7d2cf-3a97-4062-a6db-42150258eca2"
	secondID    = "aea2a9b6-54cf-4528-9b36-71dc6dd53533"
)

func TestRunAcquiresBeforeAcknowledgingAndReconnects(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", pat)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var opens, polls, retriedAcquire atomic.Int32
	var owner atomic.Value
	trace := make(chan string, 40)
	c := defaultGroupClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == sessionPath:
			var session scaleset.RunnerScaleSetSession
			if err := json.NewDecoder(r.Body).Decode(&session); err != nil || session.OwnerName == "" {
				t.Error("expected a listener owner")
			}
			switch opens.Add(1) {
			case 1:
				owner.Store(session.OwnerName)
				trace <- "open first session"
				writeSession(w, firstID, r.Host, "first", "first-queue-token", 2)
			case 2:
				if session.OwnerName != owner.Load() {
					t.Error("listener owner changed during reconnect")
				}
				trace <- "open second session"
				writeSession(w, secondID, r.Host, "second", "expired-queue-token", 7)
			default:
				unexpected(t, w, r)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/queue/first":
			if r.Header.Get(scaleset.HeaderScaleSetMaxCapacity) != "5" || r.Header.Get("Authorization") != "Bearer first-queue-token" {
				t.Error("poll omitted capacity or session authorization")
			}
			if polls.Load() > 0 && r.URL.Query().Get("lastMessageId") != "41" {
				t.Error("poll cursor did not track the acknowledged batch")
			}
			switch polls.Add(1) {
			case 1:
				writeMessage(w, 41, 3, `[
					{"messageType":"JobAvailable","runnerRequestId":11},
					{"messageType":"JobAvailable","runnerRequestId":12},
					{"messageType":"JobAvailable","runnerRequestId":11},
					{"messageType":"JobAssigned","runnerRequestId":13},
					{"messageType":"JobStarted","runnerName":"worker-in-use"},
					{"messageType":"JobCompleted","runnerName":"finished-worker"},
					{"messageType":"JobCompleted","result":"canceled"}
				]`)
			case 2:
				w.WriteHeader(http.StatusAccepted)
			case 3:
				writeMessage(w, 42, 5, `[{"messageType":"JobAvailable","runnerRequestId":14}]`)
			default:
				unexpected(t, w, r)
			}
		case r.Method == http.MethodGet && r.URL.Path == setPath+"/17":
			trace <- "refresh stats"
			writeResponse(w, http.StatusOK, `{"id":17,"statistics":{"totalAssignedJobs":4}}`)
		case r.Method == http.MethodPost && r.URL.Path == setPath+"/17/acquirejobs":
			var ids []int64
			if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
				t.Error(err)
			}
			switch {
			case slices.Equal(ids, []int64{11, 12}):
				trace <- "acquire 11 and 12"
				writeResponse(w, http.StatusOK, `{"count":1,"value":[11]}`)
			case slices.Equal(ids, []int64{14}) && retriedAcquire.Add(1) == 1:
				trace <- "acquire 14 fails"
				writeResponse(w, http.StatusServiceUnavailable, `{"message":"`+secret+`"}`)
			case slices.Equal(ids, []int64{14}):
				if r.Header.Get("Authorization") != "Bearer refreshed-queue-token" {
					t.Error("acquisition did not use the refreshed session token")
				}
				trace <- "acquire 14 succeeds"
				writeResponse(w, http.StatusOK, `{"count":1,"value":[14]}`)
			default:
				t.Errorf("acquired unexpected job IDs %v", ids)
				w.WriteHeader(http.StatusBadRequest)
			}
		case r.Method == http.MethodDelete && r.URL.Path == "/queue/first/41":
			trace <- "ack 41"
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/queue/second":
			if r.URL.Query().Has("lastMessageId") {
				t.Error("message cursor from the former session was reused")
			}
			switch r.Header.Get("Authorization") {
			case "Bearer expired-queue-token":
				w.WriteHeader(http.StatusUnauthorized)
			case "Bearer refreshed-queue-token":
				writeMessage(w, 42, 5, `[{"messageType":"JobAvailable","runnerRequestId":14}]`)
			default:
				unexpected(t, w, r)
			}
		case r.Method == http.MethodPatch && r.URL.Path == sessionPath+"/"+secondID:
			trace <- "refresh queue token"
			writeSession(w, secondID, r.Host, "second", "refreshed-queue-token", 7)
		case r.Method == http.MethodDelete && r.URL.Path == "/queue/second/42":
			trace <- "ack 42"
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == sessionPath+"/"+firstID:
			trace <- "close first session"
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == sessionPath+"/"+secondID:
			trace <- "close second session"
			w.WriteHeader(http.StatusNoContent)
		default:
			unexpected(t, w, r)
		}
	})

	err := c.Run(ctx, func(assigned int, started, completed []string) {
		if assigned == 3 {
			if !slices.Equal(started, []string{"worker-in-use"}) || !slices.Equal(completed, []string{"finished-worker"}) {
				t.Errorf("runner lifecycle updates: %v, %v", started, completed)
			}
		} else if started != nil || completed != nil {
			t.Errorf("unexpected runner lifecycle updates: %v, %v", started, completed)
		}
		trace <- "update " + strconv.Itoa(assigned)
		if assigned == 5 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v, want cancellation", err)
	}
	close(trace)
	var observed []string
	for event := range trace {
		observed = append(observed, event)
	}
	want := []string{
		"open first session", "update 2", "acquire 11 and 12", "update 3", "ack 41", "refresh stats", "update 4",
		"acquire 14 fails", "update -1", "close first session", "open second session", "update 7", "refresh queue token",
		"acquire 14 succeeds", "update 5", "ack 42", "close second session",
	}
	if !slices.Equal(observed, want) {
		t.Errorf("event order:\n got %q\nwant %q", observed, want)
	}
}

func TestRunCancelsLongPollAndClosesOnlyItsOwnSession(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", pat)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var opens, closes atomic.Int32
	pollStarted := make(chan struct{})
	c := defaultGroupClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == sessionPath:
			if opens.Add(1) == 1 {
				// There is no session ID owned by this client on conflict.
				writeResponse(w, http.StatusConflict, `{"message":"session owned elsewhere"}`)
				return
			}
			writeSession(w, firstID, r.Host, "first", "queue-token", 9)
		case r.Method == http.MethodGet && r.URL.Path == "/queue/first":
			close(pollStarted)
			<-r.Context().Done()
		case r.Method == http.MethodDelete && r.URL.Path == sessionPath+"/"+firstID:
			closes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			unexpected(t, w, r)
		}
	})
	done := make(chan error, 1)
	var updates []int
	go func() {
		done <- c.Run(ctx, func(assigned int, _, _ []string) { updates = append(updates, assigned) })
	}()
	select {
	case <-pollStarted:
	case <-ctx.Done():
		t.Error("listener did not reach the long poll")
	}
	if err := c.Run(ctx, func(int, []string, []string) {}); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("expected concurrent listener to be rejected, got %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run returned %v, want cancellation", err)
	}
	if opens.Load() != 2 || closes.Load() != 1 || !slices.Equal(updates, []int{-1, 9}) {
		t.Errorf("opens = %d, closes = %d, updates = %v", opens.Load(), closes.Load(), updates)
	}
}

func writeSession(w http.ResponseWriter, id, host, queue, token string, assigned int) {
	writeResponse(w, http.StatusOK, fmt.Sprintf(
		`{"sessionId":%q,"messageQueueUrl":%q,"messageQueueAccessToken":%q,"statistics":{"totalAssignedJobs":%d}}`,
		id, "https://"+host+"/queue/"+queue, token, assigned,
	))
}

func writeMessage(w http.ResponseWriter, messageID, assigned int, events string) {
	writeResponse(w, http.StatusOK, fmt.Sprintf(
		`{"messageId":%d,"messageType":"RunnerScaleSetJobMessages","statistics":{"totalAssignedJobs":%d},"body":%q}`,
		messageID, assigned, events,
	))
}

func TestRunRedeliveryAfterAckFailureDoesNotRepeatSuccessfulPartialAcquire(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", pat)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var opens, acquisitions, acknowledgements atomic.Int32
	c := defaultGroupClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == sessionPath:
			if opens.Add(1) == 1 {
				writeSession(w, firstID, r.Host, "first", "token-1", 0)
			} else {
				writeSession(w, secondID, r.Host, "second", "token-2", 1)
			}
		case r.Method == http.MethodGet && (r.URL.Path == "/queue/first" || r.URL.Path == "/queue/second"):
			writeMessage(w, 51, 1, `[
				{"messageType":"JobAvailable","runnerRequestId":12},
				{"messageType":"JobAvailable","runnerRequestId":11},
				{"messageType":"JobStarted","runnerRequestId":11,"runnerName":"started-runner"}
			]`)
		case r.Method == http.MethodPost && r.URL.Path == setPath+"/17/acquirejobs":
			acquisitions.Add(1)
			writeResponse(w, http.StatusOK, `{"count":1,"value":[11]}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/queue/first/51":
			acknowledgements.Add(1)
			writeResponse(w, http.StatusServiceUnavailable, secret)
		case r.Method == http.MethodDelete && r.URL.Path == "/queue/second/51":
			acknowledgements.Add(1)
			w.WriteHeader(http.StatusNoContent)
			cancel()
		case r.Method == http.MethodDelete && (r.URL.Path == sessionPath+"/"+firstID || r.URL.Path == sessionPath+"/"+secondID):
			w.WriteHeader(http.StatusNoContent)
		default:
			unexpected(t, w, r)
		}
	})
	starts, freezes := 0, 0
	err := c.Run(ctx, func(assigned int, started, _ []string) {
		starts += len(started)
		if assigned == -1 {
			freezes++
		}
	})
	if !errors.Is(err, context.Canceled) || opens.Load() != 2 || acquisitions.Load() != 1 || acknowledgements.Load() != 2 ||
		starts != 1 || freezes != 1 {
		t.Fatalf("opens=%d acquires=%d acks=%d starts=%d freezes=%d err=%v",
			opens.Load(), acquisitions.Load(), acknowledgements.Load(), starts, freezes, err)
	}
}

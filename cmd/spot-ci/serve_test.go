package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"spot-ci-runner/internal/config"
	"spot-ci-runner/internal/gh"
	"spot-ci-runner/internal/model"
	"spot-ci-runner/internal/sim"
	"spot-ci-runner/internal/store"
)

type jobUpdate struct {
	assigned           int
	started, completed []string
}

type simulatedGitHub struct {
	*sim.World
	updates            chan jobUpdate
	listening, stopped bool
	jitNames           []string
}

func (s *simulatedGitHub) Run(ctx context.Context, update func(int, []string, []string)) error {
	s.listening = true
	defer func() { s.stopped = true }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event := <-s.updates:
			update(event.assigned, event.started, event.completed)
		}
	}
}

func (s *simulatedGitHub) JIT(ctx context.Context, name string) (string, error) {
	s.jitNames = append(s.jitNames, name)
	return s.World.JIT(ctx, name)
}

func TestServeLifecycleAndPoolRecovery(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Config{
			Owner: "offline", Database: filepath.Join(dir, "serve.db"), Interval: time.Hour,
		}
		providers := map[string]backend{}
		clients := map[string]*simulatedGitHub{}
		for _, name := range []string{"healthy", "recovering"} {
			p := config.Pool{Pool: sim.Pool(), Provider: name, GitHub: gh.Config{URL: "https://example.invalid/" + name}}
			p.Name, p.MaxInstances, p.IdleTimeout = name, 1, 0
			cfg.Pools = append(cfg.Pools, p)
			world := &sim.World{Prices: map[string]float64{"sg": .2, "hk": .3}}
			clients[name] = &simulatedGitHub{World: world, updates: make(chan jobUpdate, 1)}
			providers[name] = backend{cloud: world, guest: world}
		}

		attempts := 0
		recovered := make(chan time.Time, 1)
		begin := time.Now()
		open := func(ctx context.Context, cfg gh.Config, name string, capacity int) (githubListener, error) {
			if deadline, ok := ctx.Deadline(); !ok || deadline.Sub(time.Now()) != time.Minute {
				t.Errorf("GitHub initialization deadline = %v (set: %v)", deadline, ok)
			}
			if cfg.URL != "https://example.invalid/"+name || capacity != 1 {
				t.Errorf("unexpected GitHub initialization for %q: %+v, capacity %d", name, cfg, capacity)
			}
			if name == "recovering" {
				attempts++
				if attempts == 1 {
					return nil, errors.New("simulated GitHub initialization failure")
				}
				recovered <- time.Now()
			}
			return clients[name], nil
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- serve(ctx, cfg, providers, open) }()
		synctest.Wait()
		healthy, recovering := clients["healthy"], clients["recovering"]
		if !healthy.listening || recovering.listening || attempts != 1 {
			t.Fatalf("expected only the healthy pool to listen after startup, attempts=%d", attempts)
		}
		send := func(s *simulatedGitHub, event jobUpdate) {
			t.Helper()
			s.updates <- event
			synctest.Wait()
		}
		send(healthy, jobUpdate{assigned: 1})
		if len(healthy.Requests) != 1 || len(recovering.Requests) != 0 {
			t.Fatalf("purchase requests healthy=%v recovering=%v", healthy.Requests, recovering.Requests)
		}
		send(healthy, jobUpdate{assigned: 1})
		if len(healthy.Starts) != 1 || !slices.Equal(healthy.jitNames, healthy.Starts) {
			t.Fatalf("JIT requests %v, guest starts %v", healthy.jitNames, healthy.Starts)
		}
		runner := healthy.Starts[0]
		send(healthy, jobUpdate{assigned: 1, started: []string{runner}})
		send(healthy, jobUpdate{assigned: 0, completed: []string{runner}})
		if len(healthy.Terminated) != 0 {
			t.Fatalf("completion released a guest still reporting running: %v", healthy.Terminated)
		}

		healthy.StatusValue = "exited"
		send(healthy, jobUpdate{assigned: -1, completed: []string{runner}})
		if !slices.Equal(healthy.Terminated, []string{"vm-1"}) || len(healthy.Removed) != 0 {
			t.Fatalf("expected termination before registration removal: %v, %v", healthy.Terminated, healthy.Removed)
		}
		healthy.Machines = []model.Instance{{
			ID: "vm-1", State: "TERMINATED", Owner: cfg.Owner, Pool: "healthy",
			Region: healthy.Requests[0].Offer.Region, Token: healthy.Requests[0].Token,
		}}
		send(healthy, jobUpdate{assigned: 0})
		if !slices.Equal(healthy.Removed, []string{runner}) || len(healthy.Requests) != 1 {
			t.Fatalf("retirement removed %v, purchase requests %v", healthy.Removed, healthy.Requests)
		}
		if elapsed := time.Since(begin); elapsed != 0 {
			t.Fatalf("lifecycle should reconcile from events without advancing time, advanced %v", elapsed)
		}

		select {
		case at := <-recovered:
			if at.Sub(begin) != 30*time.Second {
				t.Errorf("GitHub retry occurred after %v", at.Sub(begin))
			}
		case <-time.After(time.Minute):
			t.Fatal("GitHub initialization did not retry")
		}
		send(recovering, jobUpdate{assigned: 1})
		if !recovering.listening || len(recovering.Requests) != 1 || attempts != 2 {
			t.Fatalf("recovered pool requests=%v, initialization attempts=%d", recovering.Requests, attempts)
		}

		cancel()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) || !healthy.stopped || !recovering.stopped {
				t.Fatalf("serve returned %v; listeners stopped healthy=%t recovering=%t", err, healthy.stopped, recovering.stopped)
			}
		default:
			t.Fatal("serve did not exit after cancellation")
		}
		assertServeJournal(t, cfg.Database)
	})
}

func assertServeJournal(t *testing.T, path string) {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	healthy, err := db.Load("healthy")
	if err != nil || len(healthy) != 0 {
		t.Fatalf("retired pool still has leases: %v, err=%v", healthy, err)
	}
	recovering, err := db.Load("recovering")
	if err != nil || len(recovering) != 1 || recovering[0].Phase != model.Booting {
		t.Fatalf("expected a recoverable lease after shutdown: %v, err=%v", recovering, err)
	}

	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	rows, err := sqlDB.Query("SELECT phase FROM history WHERE pool = ? ORDER BY rowid", "healthy")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var phases []string
	for rows.Next() {
		var phase string
		if err := rows.Scan(&phase); err != nil {
			t.Fatal(err)
		}
		phases = append(phases, phase)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{model.Buying, model.Booting, model.Idle, model.Starting, model.Waiting, model.Busy, model.Deleting, model.Retired}
	if !slices.Equal(phases, want) {
		t.Fatalf("healthy lease phases = %v, want %v", phases, want)
	}
}

func TestServeStopsListenerOnJournalError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.db")
	synctest.Test(t, func(t *testing.T) {
		p := config.Pool{Pool: sim.Pool(), Provider: "offline"}
		unavailable := p
		unavailable.Name = "unavailable"
		cfg := config.Config{
			Owner: "offline", Database: path, Interval: time.Hour, Pools: []config.Pool{p, unavailable},
		}
		world := &sim.World{}
		client := &simulatedGitHub{World: world, updates: make(chan jobUpdate, 1)}
		providers := map[string]backend{p.Provider: {cloud: world, guest: world}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		openFailed := make(chan struct{}, 1)
		go func() {
			done <- serve(ctx, cfg, providers, func(_ context.Context, _ gh.Config, name string, _ int) (githubListener, error) {
				if name == unavailable.Name {
					openFailed <- struct{}{}
					return nil, errors.New("simulated GitHub initialization failure")
				}
				return client, nil
			})
		}()
		synctest.Wait()
		if !client.listening {
			t.Fatal("listener did not start")
		}
		select {
		case <-openFailed:
		default:
			t.Fatal("unavailable pool did not attempt GitHub initialization")
		}

		// Insert malformed persisted data while the controller is waiting for an event.
		sqlDB, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer sqlDB.Close()
		if _, err := sqlDB.Exec("INSERT INTO leases(token, pool, data) VALUES (?, ?, ?)", "bad-lease", p.Name, []byte("{")); err != nil {
			t.Fatal(err)
		}
		client.updates <- jobUpdate{assigned: 1}
		synctest.Wait()
		select {
		case err := <-done:
			var syntax *json.SyntaxError
			if !errors.As(err, &syntax) || !client.stopped {
				t.Fatalf("serve returned %v, listener stopped=%t", err, client.stopped)
			}
		default:
			t.Fatal("serve did not exit after a journal read failure")
		}
		if len(world.Requests) != 0 {
			t.Fatalf("requested capacity despite failed journal read: %v", world.Requests)
		}
		db, err := store.Open(path)
		if err != nil {
			t.Fatalf("serve did not release the database lock: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

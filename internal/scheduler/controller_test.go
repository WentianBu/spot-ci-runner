package scheduler

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"spot-ci-runner/internal/model"
	"spot-ci-runner/internal/sim"
	"spot-ci-runner/internal/store"
)

type rig struct {
	*sim.World
	c   *Controller
	db  *store.DB
	p   model.Pool
	now time.Time
	t   *testing.T
}

func setup(t *testing.T) *rig {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	r := &rig{World: &sim.World{Prices: map[string]float64{"hk": .5, "sg": .3}}, p: sim.Pool(), db: db, now: time.Unix(1800000000, 0), t: t}
	r.restart()
	return r
}
func (r *rig) restart() {
	r.c = New("mine", r.p, r.World, r.World, r.World, r.db)
	r.c.SetClock(func() time.Time { return r.now })
}
func (r *rig) step(n int, d time.Duration) []model.Lease {
	r.t.Helper()
	r.now = r.now.Add(d)
	r.c.Update(n, nil, nil)
	if err := r.c.Step(r.t.Context()); err != nil {
		r.t.Fatal(err)
	}
	ls, err := r.db.Load(r.p.Name)
	if err != nil {
		r.t.Fatal(err)
	}
	return ls
}
func (r *rig) phase(n int, d time.Duration, want string) model.Lease {
	r.t.Helper()
	ls := r.step(n, d)
	if len(ls) != 1 || ls[0].Phase != want {
		r.t.Fatalf("want one %s, got %+v", want, ls)
	}
	return ls[0]
}

type inventoryOutage struct {
	*sim.World
	unavailable atomic.Bool
}

func (cloud *inventoryOutage) List(ctx context.Context, region, owner string) ([]model.Instance, error) {
	if cloud.unavailable.Load() {
		return nil, errors.New("simulated inventory outage")
	}
	return cloud.World.List(ctx, region, owner)
}

func TestRunRetriesInventoryOnTick(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := setup(t)
		cloud := &inventoryOutage{World: r.World}
		cloud.unavailable.Store(true)
		c := New("mine", r.p, cloud, r.World, r.World, r.db)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx, time.Minute) }()
		synctest.Wait()

		c.Update(1, nil, nil)
		synctest.Wait()
		if r.Quotes.Load() != 0 {
			t.Fatal("controller requested capacity while inventory was unavailable")
		}
		cloud.unavailable.Store(false)
		// Advance precisely one ticker interval on the synctest clock.
		time.Sleep(time.Minute)
		synctest.Wait()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v, want cancellation", err)
		}
		leases, err := r.db.Load(r.p.Name)
		if err != nil || len(leases) != 1 || leases[0].Phase != model.Booting || len(r.Requests) != 1 {
			t.Fatalf("tick did not recover purchase: leases=%v requests=%v err=%v", leases, r.Requests, err)
		}
	})
}

func TestFallbackReuseAndRelease(t *testing.T) {
	r := setup(t)
	r.CreateErrors = []error{model.ErrCapacity}
	r.phase(1, 0, model.Booting)
	if len(r.Requests) != 2 || r.Requests[0].Offer.Region != "sg" || r.Requests[1].Offer.Region != "hk" || r.Requests[0].Token == r.Requests[1].Token {
		t.Fatal(r.Requests)
	}
	first := r.phase(1, time.Second, model.Waiting)
	r.c.Update(1, []string{first.Runner}, nil)
	r.phase(1, time.Second, model.Busy)
	// Neither cancellation nor a premature completion may interrupt a running job.
	r.c.Update(0, nil, []string{first.Runner})
	r.phase(0, 10*time.Minute, model.Busy)
	r.StatusValue = "exited"
	idle := r.phase(0, time.Second, model.Idle)
	if idle.Runner != "" || r.Cleans != 1 || len(r.Removed) != 1 {
		t.Fatal(idle)
	}
	second := r.phase(1, 9*time.Minute, model.Waiting)
	if second.ID != first.ID || second.Runner == first.Runner || r.Quotes.Load() != 2 {
		t.Fatal(second)
	}
	r.StatusValue = "exited"
	r.phase(0, time.Minute, model.Idle)
	r.phase(0, 10*time.Minute, model.Deleting)
	if len(r.Terminated) != 1 {
		t.Fatal(r.Terminated)
	}
	r.step(0, time.Second)
	if ls := r.step(0, time.Minute); len(ls) != 0 {
		t.Fatal(ls)
	}
}

func TestUnknownCreateReconcilesOrRetriesIdentically(t *testing.T) {
	for _, visible := range []bool{false, true} {
		r := setup(t)
		r.CreateErrors = []error{context.DeadlineExceeded}
		l := r.phase(1, 0, model.Buying)
		r.restart()
		r.ListError = errors.New("unavailable")
		r.phase(1, time.Minute, model.Buying)
		if len(r.Requests) != 1 {
			t.Fatal("retried without inventory")
		}
		r.ListError = nil
		if visible {
			r.Machines = []model.Instance{{ID: "lost", State: "RUNNING", Region: "sg", Owner: "mine", Pool: r.p.Name, Token: l.Token}}
			if r.phase(1, time.Second, model.Waiting).ID != "lost" || len(r.Requests) != 1 {
				t.Fatal("did not adopt")
			}
		} else {
			r.phase(1, time.Second, model.Booting)
			if len(r.Requests) != 2 {
				t.Fatalf("got %d create requests, want 2", len(r.Requests))
			}
			// A JSON round trip can change time.Local to time.UTC for the same instant.
			first, retry := r.Requests[0], r.Requests[1]
			first.Expires = first.Expires.UTC()
			retry.Expires = retry.Expires.UTC()
			if first != retry {
				t.Fatalf("create request changed on retry: first=%+v retry=%+v", first, retry)
			}
		}
	}
}

func TestCapDisconnectAndCancellation(t *testing.T) {
	r := setup(t)
	r.step(-1, 0)
	if len(r.Requests) != 0 {
		t.Fatal("purchased while disconnected")
	}
	r.step(9, 0)
	r.step(0, time.Second)
	if len(r.Requests) != 2 || len(r.Starts) != 0 {
		t.Fatal(r.Requests, r.Starts)
	}
	r.step(8, time.Second)
	r.step(8, time.Second)
	if len(r.Starts) != 2 || len(r.Requests) != 2 {
		t.Fatal("cap breached")
	}
	r.step(-1, time.Second)
	if len(r.Terminated) != 0 {
		t.Fatal("killed on disconnect")
	}
}

func TestCrashRecoveryAndFailedCleanup(t *testing.T) {
	r := setup(t)
	r.StartError = context.DeadlineExceeded
	r.step(1, 0)
	l := r.phase(1, time.Second, model.Starting)
	r.restart()
	r.StatusValue = "busy"
	if r.phase(1, time.Minute, model.Busy).Runner != l.Runner || len(r.Starts) != 1 {
		t.Fatal("replayed launch")
	}
	r.StatusValue = "exited"
	r.CleanError = errors.New("dirty machine")
	r.TerminateError = errors.New("retry")
	r.phase(0, time.Second, model.Deleting)
	r.restart()
	r.Machines[0].State = "TERMINATING"
	r.phase(0, time.Second, model.Deleting)
	if len(r.Terminated) != 1 {
		t.Fatal("release repeated while terminating")
	}
	r.Machines[0].State = "RUNNING"
	r.TerminateError = nil
	r.phase(0, time.Second, model.Deleting)
	if len(r.Terminated) != 2 || len(r.Machines) != 0 {
		t.Fatal("termination not retried")
	}
}

func TestMissingGraceAndHardDeadline(t *testing.T) {
	r := setup(t)
	r.step(1, 0)
	r.step(1, time.Second)
	r.Machines = nil
	r.phase(1, time.Second, model.Waiting)
	r.phase(1, 59*time.Second, model.Waiting)
	r.phase(1, time.Second, model.Booting)
	if len(r.Requests) != 2 || len(r.Removed) != 1 {
		t.Fatal("preemption not reconciled")
	}
	r.step(1, time.Second)
	r.StatusValue = "busy"
	r.phase(1, time.Minute, model.Busy)
	r.phase(0, r.p.MaxLifetime, model.Deleting)
	if len(r.Terminated) != 1 {
		t.Fatal("deadline missed")
	}
}

func TestTimeLimits(t *testing.T) {
	r := setup(t)
	r.ReadyError = errors.New("agent offline")
	r.step(1, 0)
	r.phase(1, time.Minute, model.Booting)
	r.phase(1, 4*time.Minute, model.Deleting)
	r = setup(t)
	r.step(1, 0)
	r.phase(1, time.Second, model.Waiting)
	r.phase(0, r.p.StartupTimeout, model.Deleting)
}

func TestMultipleRepositories(t *testing.T) {
	r := setup(t)
	a := r.phase(1, 0, model.Booting)
	r.p.Name = "other"
	r.restart()
	b := r.phase(1, 0, model.Booting)
	if a.ID == b.ID || len(r.Machines) != 2 {
		t.Fatal("cross-pool adoption")
	}
	r.phase(1, time.Second, model.Waiting)
	r.p = sim.Pool()
	r.restart()
	r.phase(0, time.Second, model.Idle)
	if len(r.Starts) != 1 {
		t.Fatal("wrong repo dispatched")
	}
}

func TestSweepScope(t *testing.T) {
	r := setup(t)
	good := model.Instance{ID: "managed", Owner: "mine", Region: "hk", Pool: "test-ci", Token: "abc", Expires: r.now}
	foreign, missing, future := good, good, good
	foreign.Pool = "another"
	missing.Expires = time.Time{}
	future.Expires = r.now.Add(time.Minute)
	r.Machines = []model.Instance{foreign, missing, future, good}
	for _, apply := range []bool{false, true} {
		got, err := Sweep(t.Context(), r.World, "mine", "test-ci", "hk", r.now, apply)
		if err != nil || len(got) != 1 || got[0] != good || (len(r.Terminated) == 1) != apply {
			t.Fatal(got, err, r.Terminated)
		}
	}
}

type quotes struct{ *sim.World }

func (q quotes) Offers(_ context.Context, p model.Pool, r model.Region) ([]model.Offer, error) {
	base := model.Offer{Region: r.Name, Zone: r.Name + "-1", Type: p.InstanceTypes[0], SubnetID: r.Subnets[r.Name+"-1"], HourlyPrice: .35}
	over, bad, zero, nan, missing, invalid := base, base, base, base, base, base
	over.HourlyPrice = 1.01
	bad.Type = "other"
	zero.HourlyPrice = 0
	nan.HourlyPrice = math.NaN()
	missing.SubnetID = ""
	invalid.ImageID = "other"
	return []model.Offer{base, over, bad, zero, nan, missing, invalid, base}, errors.New("partial")
}
func TestStrictOfferFilterAndStableTieBreak(t *testing.T) {
	got, err := Rank(t.Context(), quotes{}, sim.Pool())
	if err == nil || len(got) != 2 || got[0].Region != "hk" || got[1].Region != "sg" {
		t.Fatal(got, err)
	}
}

func TestCleanupFailureDoesNotReturnMachine(t *testing.T) {
	r := setup(t)
	r.step(1, 0)
	r.phase(1, time.Second, model.Waiting)
	r.CleanError = errors.New("worktree still mounted")
	r.StatusValue = "exited"
	r.phase(1, time.Second, model.Deleting)
	if r.Cleans != 1 || len(r.Terminated) != 1 || len(r.Starts) != 1 {
		t.Fatal("reused dirty guest")
	}
}

func TestNoDemandAndNoReuse(t *testing.T) {
	r := setup(t)
	r.p.IdleTimeout = 0
	r.p.MaxInstances = 1
	r.restart()
	r.step(1, 0)
	r.phase(1, time.Second, model.Waiting)
	r.StatusValue = "exited"
	r.phase(1, time.Second, model.Deleting)
	if len(r.Starts) != 1 || r.Cleans != 0 || len(r.Machines) != 0 {
		t.Fatal("reused single-job machine")
	}
	r = setup(t)
	r.p.MinInstances = 1
	r.restart()
	r.phase(0, 0, model.Booting)
	r.phase(0, time.Second, model.Idle)
	r.phase(0, time.Hour, model.Idle)
	if len(r.Starts) != 0 {
		t.Fatal("registered idle runner")
	}
}

func TestLostInventoryAndRejectedPurchase(t *testing.T) {
	r := setup(t)
	r.ListError = context.DeadlineExceeded
	r.step(1, 0)
	if len(r.Requests) > 0 {
		t.Fatal("bought without inventory")
	}
	r.ListError = nil
	r.CreateErrors = []error{model.ErrRejected}
	r.step(1, time.Second)
	if len(r.Requests) != 1 || len(r.Machines) != 0 {
		t.Fatal("switched candidates on rejected credentials")
	}
}

func TestOrphanIsQuarantined(t *testing.T) {
	r := setup(t)
	r.p.MaxInstances = 1
	r.restart()
	r.Machines = []model.Instance{{Owner: "mine", Pool: r.p.Name, Token: "stray", Region: "sg", ID: "stray", State: "RUNNING", Expires: r.now.Add(time.Minute)}}
	r.step(1, 0)
	if len(r.Terminated) != 0 || len(r.Starts) != 0 || len(r.Requests) != 0 {
		t.Fatal("orphan not quarantined")
	}
	r.step(0, 6*time.Minute)
	if len(r.Machines) != 0 {
		t.Fatal("expired orphan left behind")
	}
}

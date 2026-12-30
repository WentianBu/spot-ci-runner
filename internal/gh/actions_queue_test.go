package gh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestQueueScanPaginationAndPoolMatching(t *testing.T) {
	root := "/api/v3/repos/team/project/actions/runs"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+pat {
			t.Error("unexpected queue scan method or authorization")
		}
		page := r.URL.Query().Get("page")
		switch {
		case r.URL.Path == root && r.URL.Query().Get("status") == "queued":
			writeResponse(w, http.StatusOK, `{"workflow_runs":[]}`)
		case r.URL.Path == root && page == "1":
			w.Header().Set("Link", `<https://untrusted.invalid/not-used>; rel="next"`)
			writeResponse(w, http.StatusOK, `{"workflow_runs":[{"id":9}]}`)
		case r.URL.Path == root && page == "2":
			writeResponse(w, http.StatusOK, `{"workflow_runs":[{"id":10}]}`)
		case r.URL.Path == root+"/9/jobs":
			writeResponse(w, http.StatusOK, `{"jobs":[]}`)
		case r.URL.Path == root+"/10/jobs" && page == "1":
			w.Header().Set("Link", `<https://untrusted.invalid/not-used>; rel="next"`)
			writeResponse(w, http.StatusOK, `{"jobs":[
				{"id":11,"status":"queued","labels":["other"]},
				{"id":12,"status":"queued","labels":["spot","other"]},
				{"id":13,"status":"in_progress","labels":["spot"]},
				{"id":14,"status":"queued","labels":["spot"],"runner_group_name":"Other"},
				{"id":15,"status":"queued","labels":["spot"],"runner_group_id":1234}
			]}`)
		case r.URL.Path == root+"/10/jobs" && page == "2" && r.URL.Query().Get("filter") == "latest":
			writeResponse(w, http.StatusOK, `{"jobs":[{"id":16,"status":"queued","labels":["SPOT"]}]}`)
		default:
			unexpected(t, w, r)
		}
	}))
	defer server.Close()
	q := newActionsQueue(Config{URL: server.URL + "/team/project"}, []string{"team/project"}, "spot")
	q.http, q.token, q.groupID = server.Client(), pat, 1
	jobs, err := q.queued(t.Context())
	if _, ok := jobs[queueJobID{"team/project", 10, 16}]; err != nil || !ok || len(jobs) != 1 {
		t.Fatalf("queue scan = %v, %v", jobs, err)
	}
}

func TestQueueScanDiscardsFailedReadAndHonorsRateLimit(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "900")
		writeResponse(w, http.StatusTooManyRequests, secret)
	}))
	defer server.Close()
	q := newActionsQueue(Config{URL: server.URL + "/team/project"}, []string{"team/project"}, "spot")
	q.http, q.token = server.Client(), pat
	jobs, err := q.queued(t.Context())
	var status *queueStatusError
	if jobs != nil || !errors.As(err, &status) || time.Until(status.retryAt) < 14*time.Minute || strings.Contains(err.Error(), secret) {
		t.Fatalf("queue scan = %v, %v", jobs, err)
	}
}

func TestQueueRepositories(t *testing.T) {
	for _, tc := range []struct {
		url              string
		configured, want []string
		reject           bool
	}{
		{url: "https://github.com/team/project", want: []string{"team/project"}},
		{url: "https://github.com/team"},
		{url: "https://github.com/team", configured: []string{"team/a", "TEAM/A"}, want: []string{"team/a"}},
		{url: "https://github.com/team", configured: []string{"other/a"}, reject: true},
		{url: "https://github.com/team/project", configured: []string{"team/other"}, reject: true},
		{url: "https://github.com/enterprises/company"},
	} {
		got, err := queueRepositories(Config{URL: tc.url, QueueRepositories: tc.configured})
		if (err != nil) != tc.reject || !slices.Equal(got, tc.want) {
			t.Errorf("scope %s/%v = %v, %v", tc.url, tc.configured, got, err)
		}
	}
}

func TestQueueMonitorRequiresSameJobAndLimitsRecovery(t *testing.T) {
	now := time.Now()
	job := queueJobID{"team/project", 20, 30}
	m := queueMonitor{}
	for n := range 3 {
		changing := queueJobID{"team/project", 20, int64(n + 1)}
		if _, recover, alert := m.observe(now.Add(time.Duration(n)*queueInterval), map[queueJobID]struct{}{changing: {}}, true, queueInterval); recover || alert {
			t.Fatal("changing queue produced a recovery")
		}
	}
	jobs := map[queueJobID]struct{}{job: {}}
	for n := range 4 {
		_, recover, alert := m.observe(now.Add(time.Duration(n+3)*queueInterval), jobs, true, queueInterval)
		if recover != (n == 3) || alert {
			t.Fatalf("sample %d: recovery=%t alert=%t", n, recover, alert)
		}
	}
	if _, recover, alert := m.observe(now.Add(7*queueInterval), jobs, true, queueInterval); recover || !alert {
		t.Fatal("persistent mismatch after recovery should alert once")
	}
	if _, recover, alert := m.observe(now.Add(2*time.Hour), jobs, true, queueInterval); recover || alert {
		t.Fatal("a continuing mismatch must not repeatedly rebuild")
	}
	if _, recover, alert := m.observe(now.Add(2*time.Hour), jobs, false, queueInterval); recover || alert || len(m.observed) != 0 {
		t.Fatal("valid Scale Set activity should clear the mismatch")
	}
}

func TestQueueRecoveryClosesThenReopensListener(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", pat)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	var state atomic.Int32
	c := defaultGroupClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == sessionPath:
			switch {
			case state.CompareAndSwap(0, 1):
				writeSession(w, firstID, r.Host, "first", "token-1", 0)
			case state.CompareAndSwap(2, 3):
				writeSession(w, secondID, r.Host, "second", "token-2", 0)
			default:
				t.Error("session opened out of order or retried after recovery")
				w.WriteHeader(http.StatusConflict)
			}
		case r.Method == http.MethodGet && r.URL.Path == "/queue/first":
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == "/queue/second":
			<-r.Context().Done()
		case r.Method == http.MethodGet && r.URL.Path == setPath+"/17":
			writeResponse(w, http.StatusOK, `{"id":17,"statistics":{"totalAvailableJobs":0,"totalAssignedJobs":0,"totalRunningJobs":0}}`)
		case r.Method == http.MethodDelete && r.URL.Path == sessionPath+"/"+firstID && state.CompareAndSwap(1, 2):
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == sessionPath+"/"+secondID && state.CompareAndSwap(3, 4):
			w.WriteHeader(http.StatusNoContent)
		default:
			unexpected(t, w, r)
		}
	})
	root := "/api/v3/repos/team/project/actions/runs"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == root && r.URL.Query().Get("status") == "queued":
			writeResponse(w, http.StatusOK, `{"workflow_runs":[{"id":20}]}`)
		case r.URL.Path == root && r.URL.Query().Get("status") == "in_progress":
			writeResponse(w, http.StatusOK, `{"workflow_runs":[]}`)
		case r.URL.Path == root+"/20/jobs":
			writeResponse(w, http.StatusOK, `{"jobs":[{"id":30,"status":"queued","labels":["spot"]}]}`)
		default:
			unexpected(t, w, r)
		}
	}))
	defer server.Close()
	c.queue = newActionsQueue(Config{URL: server.URL + "/team/project"}, []string{"team/project"}, "spot")
	c.queue.http, c.queue.token, c.queue.interval = server.Client(), pat, 20*time.Millisecond
	var updates []int
	err := c.Run(ctx, func(n int, _, _ []string) {
		updates = append(updates, n)
		if len(updates) == 3 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) || state.Load() != 4 || !slices.Equal(updates, []int{0, -1, 0}) {
		t.Fatalf("listener state %d, updates %v, error %v", state.Load(), updates, err)
	}
}

func TestQueueAppInstallationTokenCached(t *testing.T) {
	var exchanges atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v3/app/installations/45/access_tokens" ||
			r.Header.Get("Authorization") != "Bearer fake-signed-app-jwt" {
			unexpected(t, w, r)
			return
		}
		exchanges.Add(1)
		writeResponse(w, http.StatusCreated, fmt.Sprintf(`{"token":"installation","expires_at":%q}`, time.Now().Add(time.Hour).Format(time.RFC3339)))
	}))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/api/v3")
	q := actionsQueue{http: server.Client(), base: *base, jwt: testJWTProvider{}, installation: 45}
	for range 2 {
		if token, err := q.accessToken(t.Context()); err != nil || token != "installation" {
			t.Fatal("invalid App installation token exchange", err)
		}
	}
	if exchanges.Load() != 1 {
		t.Fatalf("token exchanges = %d", exchanges.Load())
	}
}

type testJWTProvider struct{}

func (testJWTProvider) Token(context.Context) (string, error) { return "fake-signed-app-jwt", nil }

func TestQueueReplacementKeepsCooldownButCanRecover(t *testing.T) {
	now := time.Now()
	var m queueMonitor
	for n := 0; n <= 15; n++ {
		job := queueJobID{"team/project", 20, 30}
		if n >= 4 {
			job.job++
		}
		_, rebuild, alert := m.observe(now.Add(time.Duration(n)*queueInterval), map[queueJobID]struct{}{job: {}}, true, queueInterval)
		if rebuild != (n == 3 || n == 15) || alert != (n == 7) {
			t.Fatalf("sample %d: recovery=%t alert=%t", n, rebuild, alert)
		}
	}
}

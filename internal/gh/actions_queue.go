package gh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"
)

const (
	queueInterval    = 5 * time.Minute
	maxQueueRequests = 80
	queuePageSize    = 100
)

var repoName = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

func queueRepositories(cfg Config) ([]string, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, errors.New("invalid GitHub URL")
	}
	scope := strings.Trim(u.Path, "/")
	if strings.HasPrefix(strings.ToLower(scope), "enterprises/") || strings.Contains(scope, "/") {
		if len(cfg.QueueRepositories) != 0 {
			return nil, errors.New("queue_repositories is only supported for organization registrations")
		}
		if strings.HasPrefix(strings.ToLower(scope), "enterprises/") {
			return nil, nil
		}
		return []string{scope}, nil
	}
	repos := make([]string, 0, len(cfg.QueueRepositories))
	seen := map[string]bool{}
	for _, repo := range cfg.QueueRepositories {
		owner, name, ok := strings.Cut(repo, "/")
		if !ok || !strings.EqualFold(owner, scope) || !repoName.MatchString(name) || name == "." || name == ".." {
			return nil, errors.New("queue_repositories must contain owner/repository names in the registration organization")
		}
		if key := strings.ToLower(repo); !seen[key] {
			seen[key] = true
			repos = append(repos, repo)
		}
	}
	return repos, nil
}

// ValidateQueueRepositories validates the repository scope of the Actions check.
func ValidateQueueRepositories(cfg Config) error {
	_, err := queueRepositories(cfg)
	return err
}

type actionsQueue struct {
	interval     time.Duration
	groupID      int
	base         url.URL
	http         *http.Client
	repos        []string
	label, group string
	installation int64
	jwt          scaleset.JWTProvider
	token        string
	expires      time.Time
}

func newActionsQueue(cfg Config, repos []string, label string) *actionsQueue {
	if len(repos) == 0 {
		return nil
	}
	u, _ := url.Parse(cfg.URL)
	base := url.URL{Scheme: u.Scheme, Host: u.Host, Path: "/api/v3"}
	if _, forceGHES := os.LookupEnv("GITHUB_ACTIONS_FORCE_GHES"); !forceGHES {
		switch host := strings.ToLower(u.Host); {
		case host == "github.com", host == "www.github.com":
			base.Host, base.Path = "api.github.com", ""
		case strings.HasSuffix(host, ".ghe.com"), host == "github.localhost":
			base.Host, base.Path = "api."+host, ""
		}
	}
	group := strings.TrimSpace(cfg.Group)
	if group == "" {
		group = scaleset.DefaultRunnerGroup
	}
	return &actionsQueue{
		interval: queueInterval, base: base, repos: repos, label: label, group: group, installation: cfg.InstallationID,
		http: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

type queueStatusError struct {
	status  int
	retryAt time.Time
}

func (e *queueStatusError) Error() string {
	return fmt.Sprintf("GitHub Actions API HTTP %d", e.status)
}

func (q *actionsQueue) request(ctx context.Context, method, path string, params url.Values, token string, want int, dst any) (bool, error) {
	u := q.base
	u.Path += path
	u.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return false, errors.New("invalid GitHub Actions request")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := q.http.Do(req)
	if err != nil {
		return false, errors.New("GitHub Actions request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		status := &queueStatusError{status: resp.StatusCode}
		now := time.Now()
		if delay, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && delay > 0 {
			status.retryAt = now.Add(time.Duration(min(delay, 86400)) * time.Second)
		} else if retryAt, err := http.ParseTime(resp.Header.Get("Retry-After")); err == nil {
			status.retryAt = retryAt
		}
		if resp.Header.Get("X-RateLimit-Remaining") == "0" {
			if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && time.Unix(reset, 0).After(status.retryAt) {
				status.retryAt = time.Unix(reset, 0)
			}
		}
		if (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden) && status.retryAt.IsZero() {
			status.retryAt = now.Add(15 * time.Minute)
		}
		if resp.StatusCode == http.StatusUnauthorized && method == http.MethodGet && q.jwt != nil {
			q.expires = time.Time{}
		}
		return false, status
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(dst); err != nil {
		return false, errors.New("invalid GitHub Actions response")
	}
	for _, line := range resp.Header.Values("Link") {
		for _, link := range strings.Split(line, ",") {
			if strings.Contains(link, `rel="next"`) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (q *actionsQueue) accessToken(ctx context.Context) (string, error) {
	if q.jwt == nil || (q.token != "" && time.Until(q.expires) > time.Minute) {
		return q.token, nil
	}
	signed, err := q.jwt.Token(ctx)
	if err != nil {
		return "", errors.New("cannot sign GitHub App authentication token")
	}
	var auth struct {
		Token   string    `json:"token"`
		Expires time.Time `json:"expires_at"`
	}
	_, err = q.request(ctx, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", q.installation), nil, signed, http.StatusCreated, &auth)
	if err != nil {
		return "", err
	}
	if auth.Token == "" || !auth.Expires.After(time.Now()) {
		return "", errors.New("invalid GitHub App installation token response")
	}
	q.token, q.expires = auth.Token, auth.Expires
	return auth.Token, nil
}

type queuedJob struct {
	ID      int64    `json:"id"`
	Status  string   `json:"status"`
	Labels  []string `json:"labels"`
	Group   string   `json:"runner_group_name"`
	GroupID int      `json:"runner_group_id"`
}

func (q *actionsQueue) matches(job queuedJob) bool {
	return job.ID > 0 && job.Status == "queued" && len(job.Labels) == 1 &&
		(job.GroupID == 0 || job.GroupID == q.groupID) &&
		strings.EqualFold(job.Labels[0], q.label) &&
		(job.Group == "" || strings.EqualFold(job.Group, q.group))
}

type queueJobID struct {
	repo     string
	run, job int64
}

func (q *actionsQueue) queued(ctx context.Context) (map[queueJobID]struct{}, error) {
	token, err := q.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	remaining := maxQueueRequests
	getPage := func(path string, params url.Values, page int, dst any) (bool, error) {
		if remaining == 0 {
			return false, errors.New("GitHub Actions scan exceeded its request budget")
		}
		remaining--
		params.Set("per_page", strconv.Itoa(queuePageSize))
		params.Set("page", strconv.Itoa(page))
		return q.request(ctx, http.MethodGet, path, params, token, http.StatusOK, dst)
	}

	result := map[queueJobID]struct{}{}
	for _, repo := range q.repos {
		base := "/repos/" + repo + "/actions/runs"
		runs := map[int64]bool{}
		for _, status := range []string{"in_progress", "queued"} {
			params := url.Values{"status": {status}}
			for page := 1; ; page++ {
				var response struct {
					Total int `json:"total_count"`
					Runs  []struct {
						ID int64 `json:"id"`
					} `json:"workflow_runs"`
				}
				more, err := getPage(base, params, page, &response)
				if err != nil {
					return nil, err
				}
				// GitHub caps status-filtered run listings at 1000 results.
				if response.Runs == nil || response.Total >= 1000 {
					return nil, errors.New("incomplete GitHub Actions run listing")
				}
				for _, run := range response.Runs {
					if run.ID <= 0 {
						return nil, errors.New("invalid GitHub Actions run ID")
					}
					runs[run.ID] = true
				}
				if !more {
					break
				}
			}
		}
		for run := range runs {
			path := fmt.Sprintf("%s/%d/jobs", base, run)
			params := url.Values{"filter": {"latest"}}
			for page := 1; ; page++ {
				var response struct {
					Jobs []queuedJob `json:"jobs"`
				}
				more, err := getPage(path, params, page, &response)
				if err != nil {
					return nil, err
				}
				if response.Jobs == nil {
					return nil, errors.New("incomplete GitHub Actions job listing")
				}
				for _, job := range response.Jobs {
					if q.matches(job) {
						result[queueJobID{repo, run, job.ID}] = struct{}{}
					}
				}
				if !more {
					break
				}
			}
		}
	}
	return result, nil
}

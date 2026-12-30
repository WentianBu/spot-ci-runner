// Package gh connects a pool of ephemeral runners to GitHub Actions.
package gh

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/actions/scaleset"
	"github.com/golang-jwt/jwt/v5"
)

// Config selects the registration scope, group, and credentials for one pool.
type Config struct {
	URL               string   `yaml:"url"`
	Group             string   `yaml:"group"`
	TokenEnv          string   `yaml:"token_env"`
	AppID             int64    `yaml:"app_id"`
	InstallationID    int64    `yaml:"installation_id"`
	PrivateKeyFile    string   `yaml:"private_key_file"`
	QueueRepositories []string `yaml:"queue_repositories"`
}

// Client manages a single GitHub Actions runner scale set.
type Client struct {
	api        *scaleset.Client
	scaleSetID int
	maxRunners int
	owner      string
	running    atomic.Bool
	queue      *actionsQueue
}

// New finds or creates the named scale set in the configured runner group.
func New(ctx context.Context, cfg Config, name string, maxRunners int) (*Client, error) {
	return newClient(ctx, cfg, name, maxRunners)
}

func newClient(ctx context.Context, cfg Config, name string, maxRunners int, options ...scaleset.HTTPOption) (*Client, error) {
	if strings.TrimSpace(name) == "" {
		return nil, errors.New("GitHub scale set name is required")
	}
	if maxRunners < 0 || maxRunners > math.MaxInt32 {
		return nil, errors.New("GitHub scale set capacity must be between 0 and MaxInt32")
	}
	if !ValidRegistrationURL(cfg.URL) {
		return nil, errors.New("GitHub URL must be an HTTPS organization, repository, or enterprise URL without credentials, query, or fragment")
	}
	repos, err := queueRepositories(cfg)
	if err != nil {
		return nil, err
	}
	queue := newActionsQueue(cfg, repos, name)
	api, err := authenticatedClient(cfg, queue, options...)
	if err != nil {
		return nil, err
	}

	groupID := 1 // The SDK example uses group 1 for the default group, including repository scope.
	groupName := strings.TrimSpace(cfg.Group)
	if groupName != "" && !strings.EqualFold(groupName, scaleset.DefaultRunnerGroup) {
		group, err := api.GetRunnerGroupByName(ctx, groupName)
		if err != nil {
			return nil, githubError("resolve GitHub runner group", err)
		}
		if group == nil || group.ID <= 0 || !strings.EqualFold(group.Name, groupName) {
			return nil, errors.New("GitHub returned an unexpected runner group")
		}
		groupID = group.ID
	}

	if queue != nil {
		queue.groupID = groupID
	}
	set, err := findOrCreateScaleSet(ctx, api, groupID, name)
	if err != nil {
		return nil, err
	}
	api.SetSystemInfo(scaleset.SystemInfo{System: "spot-ci-runner", ScaleSetID: set.ID})
	return &Client{
		api:        api,
		queue:      queue,
		scaleSetID: set.ID,
		maxRunners: maxRunners,
		owner:      "spot-ci-runner-" + rand.Text(),
	}, nil
}

// ValidRegistrationURL accepts HTTPS registration scopes without embedded credentials.
func ValidRegistrationURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	path := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), "/")
	parts := strings.Split(path, "/")
	if len(parts) > 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\%?#\t\r\n ") {
			return false
		}
	}
	return true
}

func authenticatedClient(cfg Config, queue *actionsQueue, options ...scaleset.HTTPOption) (*scaleset.Client, error) {
	info := scaleset.SystemInfo{System: "spot-ci-runner"}
	if cfg.AppID != 0 || cfg.InstallationID != 0 || cfg.PrivateKeyFile != "" {
		if cfg.TokenEnv != "" {
			return nil, errors.New("choose token_env or GitHub App authentication")
		}
		if cfg.AppID <= 0 || cfg.InstallationID <= 0 || strings.TrimSpace(cfg.PrivateKeyFile) == "" {
			return nil, errors.New("GitHub App authentication requires app_id, installation_id, and private_key_file")
		}
		key, err := os.ReadFile(cfg.PrivateKeyFile)
		if err != nil {
			return nil, errors.New("read GitHub App private_key_file: unable to read the file")
		}
		signer, err := jwt.ParseRSAPrivateKeyFromPEM(key)
		if err != nil {
			return nil, errors.New("initialize GitHub App authentication: check the RSA private key")
		}
		provider := &scaleset.SignerJWTProvider{ClientID: strconv.FormatInt(cfg.AppID, 10), Signer: signer}
		if queue != nil {
			queue.jwt = provider
		}
		api, err := scaleset.NewClientWithJWTProvider(scaleset.ClientWithJWTProviderConfig{
			GitHubConfigURL: cfg.URL,
			InstallationID:  cfg.InstallationID,
			SystemInfo:      info,
		}, provider, options...)
		if err != nil {
			return nil, errors.New("initialize GitHub App authentication: check the URL and RSA private key")
		}
		return api, nil
	}

	tokenEnv := cfg.TokenEnv
	if tokenEnv == "" {
		tokenEnv = "GITHUB_TOKEN"
	}
	token := strings.TrimSpace(os.Getenv(tokenEnv))
	if token == "" {
		return nil, errors.New("GitHub PAT is missing from the configured token environment variable")
	}
	if queue != nil {
		queue.token = token
	}
	api, err := scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     cfg.URL,
		PersonalAccessToken: token,
		SystemInfo:          info,
	}, options...)
	if err != nil {
		return nil, errors.New("initialize GitHub PAT authentication: check the registration URL")
	}
	return api, nil
}

func findOrCreateScaleSet(ctx context.Context, api *scaleset.Client, groupID int, name string) (*scaleset.RunnerScaleSet, error) {
	set, err := api.GetRunnerScaleSet(ctx, groupID, name)
	if err != nil {
		return nil, githubError("look up GitHub scale set", err)
	}
	if set == nil {
		set, err = api.CreateRunnerScaleSet(withoutRetries(ctx), &scaleset.RunnerScaleSet{
			Name:          name,
			RunnerGroupID: groupID,
			Labels:        []scaleset.Label{{Name: name, Type: "System"}},
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			// A competing creator or a lost response can leave the set present.
			// Reconcile with a read before allowing another create attempt.
			found, lookupErr := api.GetRunnerScaleSet(ctx, groupID, name)
			if lookupErr != nil || found == nil {
				return nil, githubError("create GitHub scale set", err)
			}
			set = found
		}
	}
	if set.ID <= 0 || !strings.EqualFold(set.Name, name) || (set.RunnerGroupID != 0 && set.RunnerGroupID != groupID) {
		return nil, errors.New("GitHub returned an unexpected scale set")
	}
	return set, nil
}

// JIT registers an ephemeral runner in this scale set and returns its secret configuration.
func (c *Client) JIT(ctx context.Context, name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("GitHub runner name is required")
	}
	config, err := c.api.GenerateJitRunnerConfig(withoutRetries(ctx), &scaleset.RunnerScaleSetJitRunnerSetting{
		Name:       name,
		WorkFolder: "_work",
	}, c.scaleSetID)
	if err != nil {
		return "", githubError("generate GitHub runner JIT configuration", err)
	}
	if config == nil || config.EncodedJITConfig == "" {
		return "", errors.New("GitHub returned an empty runner JIT configuration")
	}
	return config.EncodedJITConfig, nil
}

// Remove deletes a runner registration only when GitHub confirms scale set membership.
func (c *Client) Remove(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		return errors.New("GitHub runner name is required")
	}
	runner, err := c.api.GetRunnerByName(ctx, name)
	if errors.Is(err, scaleset.RunnerNotFoundError) {
		return nil
	}
	if err != nil {
		return githubError("look up GitHub runner", err)
	}
	if runner == nil {
		return nil
	}
	if runner.ID <= 0 || runner.Name != name || runner.RunnerScaleSetID != c.scaleSetID {
		return errors.New("GitHub runner lookup did not confirm membership in this scale set")
	}
	err = c.api.RemoveRunner(ctx, int64(runner.ID))
	if err == nil || errors.Is(err, scaleset.RunnerNotFoundError) || errors.Is(err, scaleset.NotFoundError) {
		return nil
	}
	return githubError("remove GitHub runner", err)
}

func withoutRetries(ctx context.Context) context.Context {
	return scaleset.WithRequestRetry(ctx, func(retry *scaleset.RetryConfig) { retry.Max = 0 })
}

// The SDK can include response bodies and credential-bearing URLs in errors.
// Preserve only recognized error categories when returning or logging them.
func githubError(operation string, err error) error {
	var limit *scaleset.RateLimitError
	if errors.As(err, &limit) {
		return fmt.Errorf("%s: GitHub rate limit exceeded", operation)
	}
	for _, reason := range []error{
		context.Canceled, context.DeadlineExceeded,
		scaleset.RunnerExistsError, scaleset.RunnerNotFoundError, scaleset.JobStillRunningError,
		scaleset.MessageQueueTokenExpiredError, errInvalidStatistics, errQueueRecovery,
		scaleset.UnauthorizedError, scaleset.BadRequestError, scaleset.NotFoundError, scaleset.ConflictError,
	} {
		if errors.Is(err, reason) {
			return fmt.Errorf("%s: %w", operation, reason)
		}
	}
	return fmt.Errorf("%s: GitHub request failed", operation)
}

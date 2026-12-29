// Command spot-ci runs the autoscaler or one of its read-only diagnostics.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	"spot-ci-runner/internal/config"
	"spot-ci-runner/internal/cvm"
	"spot-ci-runner/internal/ecs"
	"spot-ci-runner/internal/gh"
	"spot-ci-runner/internal/model"
	"spot-ci-runner/internal/scheduler"
	"spot-ci-runner/internal/store"
	"spot-ci-runner/internal/tat"
)

const usage = `Usage: spot-ci COMMAND [-config config.yaml]
  demo     offline lifecycle simulation, no configuration or credentials
  check    validate local YAML only
  plan     query live spot quotes without purchasing
  run      listen for GitHub jobs and manage billable instances
  sweep    list expired instances (add -apply to terminate them)`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := execute(ctx, os.Args[1:]); err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("spot-ci", "error", err)
		os.Exit(1)
	}
}

func execute(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println(usage)
		return nil
	}
	cmd := args[0]
	if cmd == "demo" && len(args) == 1 {
		return demo(ctx)
	}
	if cmd != "run" && cmd != "check" && cmd != "plan" && cmd != "sweep" {
		return errors.New(usage)
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	path := fs.String("config", "config.yaml", "YAML configuration")
	apply := false
	if cmd == "sweep" {
		fs.BoolVar(&apply, "apply", false, "terminate expired managed instances")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New(usage)
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return err
	}
	if cmd == "check" {
		for _, p := range cfg.Pools {
			fmt.Printf("%s  %s  %s  max=%d\n", p.Name, p.Provider, p.GitHub.URL, p.MaxInstances)
		}
		return nil
	}
	providers := map[string]backend{}
	for _, p := range cfg.Pools {
		if _, ok := providers[p.Provider]; ok {
			continue
		}
		b, err := connect(p.Provider)
		if err != nil {
			return err
		}
		providers[p.Provider] = b
	}
	if cmd == "run" {
		return serve(ctx, cfg, providers, func(ctx context.Context, cfg gh.Config, name string, capacity int) (githubListener, error) {
			return gh.New(ctx, cfg, name, capacity)
		})
	}
	var errs []error
	for _, p := range cfg.Pools {
		cloud := providers[p.Provider].cloud
		if cmd == "plan" {
			offers, err := scheduler.Rank(ctx, cloud, p.Pool)
			if err != nil {
				slog.Warn("partial quote failure", "pool", p.Name, "error", err)
			}
			if len(offers) == 0 {
				errs = append(errs, fmt.Errorf("%s: no eligible offers", p.Name))
			}
			for i, o := range offers {
				extra := ""
				if o.InternetBilling == model.BillingTraffic {
					extra = fmt.Sprintf(" + %g/GB", o.TrafficPricePerGB)
				}
				fmt.Printf("%s %d. %s %s %s %g/h%s\n", p.Name, i+1, o.Region, o.Zone, o.Type, o.HourlyPrice, extra)
			}
			continue
		}
		for _, r := range p.Regions {
			items, err := scheduler.Sweep(ctx, cloud, cfg.Owner, p.Name, r.Name, time.Now(), apply)
			for _, v := range items {
				fmt.Printf("expired pool=%s region=%s id=%s expiry=%s apply=%t\n", p.Name, r.Name, v.ID, v.Expires.UTC().Format(time.RFC3339), apply)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s/%s: %w", p.Name, r.Name, err))
			}
		}
	}
	return errors.Join(errs...)
}

type backend struct {
	cloud scheduler.Cloud
	guest scheduler.Guest
}

type githubListener interface {
	scheduler.Registry
	Run(context.Context, func(int, []string, []string)) error
}

type openGitHub func(context.Context, gh.Config, string, int) (githubListener, error)

func connect(provider string) (backend, error) {
	switch provider {
	case "tencent":
		id, key := os.Getenv("TENCENTCLOUD_SECRET_ID"), os.Getenv("TENCENTCLOUD_SECRET_KEY")
		if id == "" || key == "" {
			return backend{}, errors.New("set TENCENTCLOUD_SECRET_ID and TENCENTCLOUD_SECRET_KEY")
		}
		cred := common.NewTokenCredential(id, key, os.Getenv("TENCENTCLOUD_SESSION_TOKEN"))
		cloud, err := cvm.New(cred)
		if err != nil {
			return backend{}, err
		}
		guest, err := tat.New(cred)
		return backend{cloud, guest}, err
	case "aliyun":
		id, key := os.Getenv("ALIBABA_CLOUD_ACCESS_KEY_ID"), os.Getenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET")
		if id == "" || key == "" {
			return backend{}, errors.New("set ALIBABA_CLOUD_ACCESS_KEY_ID and ALIBABA_CLOUD_ACCESS_KEY_SECRET")
		}
		cloud, err := ecs.New(id, key, os.Getenv("ALIBABA_CLOUD_SECURITY_TOKEN"))
		if err != nil {
			return backend{}, err
		}
		return backend{cloud, tat.NewWithExecutor(cloud)}, nil
	}
	return backend{}, fmt.Errorf("unknown provider %q", provider)
}

func serve(ctx context.Context, cfg config.Config, providers map[string]backend, open openGitHub) error {
	db, err := store.Open(cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()
	for _, p := range cfg.Pools {
		identity := strings.Join([]string{cfg.Owner, p.Provider, p.GitHub.URL, p.GitHub.Group}, "\n")
		if err = db.Bind(p.Name, identity); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	done := make(chan error, len(cfg.Pools)*2)
	for _, p := range cfg.Pools {
		b := providers[p.Provider]
		if p.LegacyFourSlot {
			client, ok := b.guest.(*tat.Client)
			if !ok {
				return errors.New("legacy_four_slot requires the TAT guest client")
			}
			b.guest = client.WithLegacyFourSlot()
		}
		registry := &connection{}
		c := scheduler.New(cfg.Owner, p.Pool, b.cloud, b.guest, registry, db)
		wg.Go(func() { done <- registry.listen(ctx, p, c, open) })
		wg.Go(func() { done <- c.Run(ctx, cfg.Interval) })
	}
	err = <-done
	cancel()
	wg.Wait()
	return err
}

// A temporarily unavailable GitHub repository must not block cleanup or other pools.
type connection struct {
	api atomic.Pointer[githubListener]
}

var disconnected = errors.New("GitHub unavailable")

func (r *connection) JIT(ctx context.Context, name string) (string, error) {
	if client := r.api.Load(); client != nil {
		return (*client).JIT(ctx, name)
	}
	return "", disconnected
}
func (r *connection) Remove(ctx context.Context, name string) error {
	if client := r.api.Load(); client != nil {
		return (*client).Remove(ctx, name)
	}
	return disconnected
}
func (r *connection) listen(ctx context.Context, p config.Pool, c *scheduler.Controller, open openGitHub) error {
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, time.Minute)
		client, err := open(attempt, p.GitHub, p.Name, p.RunnerCapacity())
		cancel()
		if err == nil {
			r.api.Store(&client)
			return client.Run(ctx, c.Update)
		}
		slog.Error("GitHub initialization failed, retry in 30s", "pool", p.Name, "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(30 * time.Second):
		}
	}
	return ctx.Err()
}

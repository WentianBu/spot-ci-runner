package config

import (
	"errors"
	"fmt"
	"io"
	"math"

	"os"
	"regexp"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"spot-ci-runner/internal/gh"
	"spot-ci-runner/internal/model"
)

type Config struct {
	Owner    string        `yaml:"owner"`
	Database string        `yaml:"database"`
	Interval time.Duration `yaml:"interval"`
	Pools    []Pool        `yaml:"pools"`
}

type Pool struct {
	model.Pool     `yaml:",inline"`
	Provider       string    `yaml:"provider"`
	LegacyFourSlot bool      `yaml:"legacy_four_slot"`
	GitHub         gh.Config `yaml:"github"`
}

func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	return Decode(f)
}

var label = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)
var envName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
var regionName = regexp.MustCompile(`^[a-z][a-z0-9-]+$`)

func Decode(r io.Reader) (Config, error) {
	cfg := Config{Database: "spot-ci.db", Interval: 15 * time.Second}
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return cfg, err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return cfg, errors.New("expected one YAML document")
	}
	if !label.MatchString(cfg.Owner) || len(cfg.Pools) == 0 || cfg.Database == "" || strings.ContainsAny(cfg.Database, "?#") || strings.HasPrefix(cfg.Database, "file:") || cfg.Database == ":memory:" || cfg.Interval < time.Second || cfg.Interval > time.Minute {
		return cfg, errors.New("require a unique owner, at least one pool, local database path and interval between 1s and 1m")
	}
	names := map[string]bool{}
	for i := range cfg.Pools {
		p := &cfg.Pools[i]
		k := strings.ToLower(p.Name)
		if !label.MatchString(p.Name) || names[k] {
			return cfg, fmt.Errorf("invalid or duplicate pool name %q", p.Name)
		}
		names[k] = true
		if err := p.validate(); err != nil {
			return cfg, fmt.Errorf("pool %q: %w", p.Name, err)
		}
	}
	return cfg, nil
}

func (p *Pool) validate() error {
	if p.Provider == "" {
		p.Provider = "tencent"
	}
	if p.Provider != "tencent" && p.Provider != "aliyun" {
		return errors.New("provider must be tencent or aliyun")
	}
	g := p.GitHub
	if !gh.ValidRegistrationURL(g.URL) {
		return errors.New("github.url must be an HTTPS organization or repository URL")
	}
	if err := gh.ValidateQueueRepositories(g); err != nil {
		return err
	}
	if g.AppID != 0 || g.InstallationID != 0 || g.PrivateKeyFile != "" {
		if g.TokenEnv != "" || g.AppID <= 0 || g.InstallationID <= 0 || g.PrivateKeyFile == "" {
			return errors.New("choose token_env or a complete GitHub App configuration")
		}
	} else if g.TokenEnv != "" && !envName.MatchString(g.TokenEnv) {
		return errors.New("invalid token_env")
	}
	if p.StartupTimeout == 0 {
		p.StartupTimeout = 5 * time.Minute
	}
	if p.MaxLifetime == 0 {
		p.MaxLifetime = 3 * time.Hour
	}
	if p.MinInstances < 0 || p.MaxInstances < 1 || p.MinInstances > p.MaxInstances || p.MaxInstances > math.MaxInt32 ||
		p.IdleTimeout < 0 || p.StartupTimeout <= 0 || p.MaxLifetime <= p.StartupTimeout {
		return errors.New("check instance limits or timeouts (max_lifetime must exceed startup_timeout)")
	}
	if p.LegacyFourSlot && (p.Provider != "tencent" || p.RunnersPerInstance != model.FourRunnerCapacity) {
		return errors.New("legacy_four_slot requires a trusted Tencent four-slot pool")
	}
	switch p.RunnersPerInstance {
	case 0, 1:
	case model.FourRunnerCapacity:
		if p.Provider != "tencent" || p.MaxInstances != 1 {
			return errors.New("four runners per instance require provider tencent and max_instances: 1")
		}
		if p.MaxLifetime-p.StartupTimeout <= model.MaxSlotJobDuration {
			return errors.New("four runners per instance require max_lifetime to exceed startup_timeout plus 30m")
		}
	default:
		return errors.New("runners_per_instance must be 1 or 4")
	}
	if p.Pricing.Market == "" {
		p.Pricing.Market = "spot"
	}
	if p.Pricing.Strategy == "" {
		p.Pricing.Strategy = "lowest_price"
	}
	if p.Pricing.Market != "spot" || p.Pricing.Strategy != "lowest_price" || !(p.Pricing.MaxHourlyPrice > 0) || math.IsInf(p.Pricing.MaxHourlyPrice, 0) {
		return errors.New("only spot / lowest_price with finite positive max_hourly_price is supported")
	}
	if len(p.InstanceTypes) == 0 || len(p.Regions) == 0 || p.SystemDisk.Type == "" || p.SystemDisk.SizeGB <= 0 || p.BandwidthMbps < 0 {
		return errors.New("require instance_types, regions, system_disk and nonnegative bandwidth_mbps")
	}
	if p.InternetBilling != "" {
		if p.Provider != "tencent" || (p.InternetBilling != "bandwidth" && p.InternetBilling != model.BillingTraffic) {
			return errors.New("internet_billing must be bandwidth or traffic and is only supported for tencent")
		}
		if p.InternetBilling == model.BillingTraffic && p.BandwidthMbps == 0 {
			return errors.New("traffic billing requires positive bandwidth_mbps")
		}
	}
	for _, t := range p.InstanceTypes {
		if strings.TrimSpace(t) == "" {
			return errors.New("empty instance type")
		}
	}
	regions := map[string]bool{}
	for _, r := range p.Regions {
		if !regionName.MatchString(r.Name) || regions[r.Name] || r.ImageID == "" || r.VPCID == "" || r.SecurityGroupID == "" || len(r.Subnets) == 0 {
			return fmt.Errorf("invalid, duplicate or incomplete region %q", r.Name)
		}
		regions[r.Name] = true
		for z, s := range r.Subnets {
			if !strings.HasPrefix(z, r.Name) || len(z) == len(r.Name) || s == "" {
				return fmt.Errorf("invalid zone or subnet %q", z)
			}
		}
	}
	return nil
}

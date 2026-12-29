package config

import (
	"os"
	"strings"
	"testing"
)

func TestExamples(t *testing.T) {
	for path, n := range map[string]int{"../../config.example.yaml": 1, "../../examples/aliyun.yaml": 1, "../../examples/multi-repo.yaml": 3} {
		c, err := Load(path)
		if err != nil || len(c.Pools) != n {
			t.Fatalf("%s: %v", path, err)
		}
		if n == 3 && (c.Pools[1].IdleTimeout != 0 || c.Pools[1].GitHub.TokenEnv != "PROJECT_B_PAT" || c.Pools[2].GitHub.Group != "trusted-repositories") {
			t.Fatalf("unexpected inherited configuration: %+v", c)
		}
	}
}

func TestInvalidConfig(t *testing.T) {
	raw, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][2]string{
		{"max_instances: 3", "max_instances: 0"}, {"min_instances: 0", "min_instances: 4"},
		{"market: spot", "market: regular"}, {"max_hourly_price: 1.0", "max_hourly_price: .nan"},
		{"startup_timeout: 5m", "startup_timeout: 4h"}, {"max_hourly_price:", "max_price:"},
		{"provider: tencent", "provider: typo"}, {"GITHUB_TOKEN", "invalid env"}, {"10m", "-1m"},
		{"https://github.com", "http://github.com"}, {"ap-hongkong-2", "other-1"},
		{"token_env: GITHUB_TOKEN", "app_id: 42"},
		{"bandwidth_mbps: 0", "bandwidth_mbps: 0\n    internet_billing: traffic"},
		{"bandwidth_mbps: 0", "bandwidth_mbps: 20\n    internet_billing: typo"},
		{"provider: tencent", "provider: aliyun\n    internet_billing: bandwidth"},
	} {
		if _, err := Decode(strings.NewReader(strings.Replace(string(raw), tc[0], tc[1], 1))); err == nil {
			t.Errorf("accepted %s", tc[1])
		}
	}
}

func TestRunnersPerInstance(t *testing.T) {
	raw, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	base := string(raw)
	for _, tc := range []struct {
		name, from, to string
		capacity       int
	}{
		{"default", "max_instances: 3", "max_instances: 3", 3},
		{"legacy opt-in", "max_instances: 3", "max_instances: 1\n    runners_per_instance: 4\n    legacy_four_slot: true", 4},
		{"legacy single rejected", "max_instances: 3", "max_instances: 1\n    legacy_four_slot: true", 0},
		{"explicit single", "max_instances: 3", "max_instances: 3\n    runners_per_instance: 1", 3},
		{"four slots", "max_instances: 3", "max_instances: 1\n    runners_per_instance: 4", 4},
		{"too many instances", "max_instances: 3", "max_instances: 3\n    runners_per_instance: 4", 0},
		{"unsupported slot count", "max_instances: 3", "max_instances: 1\n    runners_per_instance: 2", 0},
		{"unsupported provider", "provider: tencent", "provider: aliyun", 0},
		{"insufficient lifetime", "max_lifetime: 3h", "max_lifetime: 35m", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := base
			if tc.name == "unsupported provider" || tc.name == "insufficient lifetime" {
				input = strings.Replace(input, "max_instances: 3", "max_instances: 1\n    runners_per_instance: 4", 1)
			}
			cfg, err := Decode(strings.NewReader(strings.Replace(input, tc.from, tc.to, 1)))
			if tc.capacity == 0 {
				if err == nil {
					t.Fatal("expected invalid configuration")
				}
				return
			}
			if err != nil || cfg.Pools[0].RunnerCapacity() != tc.capacity {
				t.Fatalf("want capacity %d, got %+v / %v", tc.capacity, cfg, err)
			}
		})
	}
}

package main

import "testing"

func TestOfflineCommands(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("TENCENTCLOUD_SECRET_ID", "")
	for _, args := range [][]string{{"demo"}, {"check", "-config", "../../examples/multi-repo.yaml"}} {
		if err := execute(t.Context(), args); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"plan", "-config", "../../config.example.yaml"}, {"run", "-apply"}, {"unknown"}} {
		if err := execute(t.Context(), args); err == nil {
			t.Fatal("unexpected success", args)
		}
	}
}

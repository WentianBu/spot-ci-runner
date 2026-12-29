// Package docs checks the operator guides against the source tree or a staged release.
package docs

import (
	"database/sql"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
	"spot-ci-runner/internal/config"
	"spot-ci-runner/internal/gh"
	"spot-ci-runner/internal/model"
	"spot-ci-runner/internal/store"
)

var root = flag.String("docs-root", "..", "source or staged release directory")
var reference = regexp.MustCompile(`\]\(([^)]+)\)|<img\s+src="([^"]+)"`)

func TestGuides(t *testing.T) {
	for _, pattern := range []string{"README.md", "docs/*.md", "guest/README.md", "internal/*/README.md"} {
		files, err := filepath.Glob(filepath.Join(*root, pattern))
		if err != nil || len(files) == 0 {
			t.Fatalf("missing guide %s: %v", pattern, err)
		}
		for _, file := range files {
			name, err := filepath.Rel(*root, file)
			if err != nil {
				t.Fatal(err)
			}
			t.Run(name, func(t *testing.T) { checkPage(t, file) })
		}
	}
	for _, file := range []string{"config.example.yaml", "examples/aliyun.yaml", "examples/multi-repo.yaml"} {
		if _, err := config.Load(filepath.Join(*root, file)); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
}

func checkPage(t *testing.T, file string) {
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var lang string
	var block strings.Builder
	for i, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "```") {
			if lang == "" {
				lang = strings.TrimSpace(line[3:])
				if lang == "" {
					t.Fatalf("%s:%d: missing code language or unmatched fence", file, i+1)
				}
			} else {
				if line != "```" {
					t.Fatalf("%s:%d: unclosed %s block", file, i+1, lang)
				}
				checkSnippet(t, lang, block.String())
				block.Reset()
				lang = ""
			}
			continue
		}
		if lang != "" {
			block.WriteString(line + "\n")
			continue
		}
		for _, m := range reference.FindAllStringSubmatch(line, -1) {
			target := m[1] + m[2]
			if strings.HasPrefix(target, "https://") {
				continue
			}
			path, _, _ := strings.Cut(target, "#")
			if path == "" {
				continue
			}
			full := filepath.Join(filepath.Dir(file), path)
			rel, err := filepath.Rel(*root, full)
			if err != nil || !filepath.IsLocal(rel) || filepath.IsAbs(path) {
				t.Errorf("%s:%d: link outside project: %s", file, i+1, target)
				continue
			}
			if _, err := os.Stat(full); err != nil {
				t.Errorf("%s:%d: %s", file, i+1, err)
			}
		}
	}
	if lang != "" {
		t.Errorf("%s: unclosed %s block", file, lang)
	}
}

func checkSnippet(t *testing.T, lang, code string) {
	t.Helper()
	switch lang {
	case "sh", "bash":
		cmd := exec.CommandContext(t.Context(), lang, "-n")
		cmd.Stdin = strings.NewReader(code)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v: %s", code, err, out)
		}
	case "yaml":
		// The GitHub examples are fragments. Validate them inside a complete pool.
		var fragment struct {
			GitHub gh.Config `yaml:"github"`
		}
		dec := yaml.NewDecoder(strings.NewReader(code))
		dec.KnownFields(true)
		if err := dec.Decode(&fragment); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(filepath.Join(*root, "config.example.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Pools[0].GitHub = fragment.GitHub
		content, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = config.Decode(strings.NewReader(string(content))); err != nil {
			t.Fatal(err)
		}
	case "sql":
		checkQuery(t, code)
	}
}

func checkQuery(t *testing.T, query string) {
	path := filepath.Join(t.TempDir(), "fixture.db")
	s, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	lease := model.Lease{
		Request: model.Request{Token: "demo", Pool: "ci", Offer: model.Offer{Region: "hk"}, Expires: time.Now()},
		ID:      "vm-1", Phase: model.Busy, Runner: "demo-runner",
	}
	err = s.Save(lease, true)
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA query_only=ON"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		t.Fatalf("no result for %s: %v", query, rows.Err())
	}
	values := make([]any, len(cols))
	dest := make([]any, len(cols))
	for i := range values {
		dest[i] = &values[i]
	}
	if err = rows.Scan(dest...); err != nil {
		t.Fatal(err)
	}
	for i, v := range values {
		if v == nil {
			t.Errorf("unexpected NULL in %s, check column or JSON path", cols[i])
		}
	}
}

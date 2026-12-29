package tat

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuestControlStatusAndCleanup(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	source, err := os.ReadFile(filepath.Join("..", "..", "guest", "control"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name := "runner"
	job := filepath.Join(dir, "jobs", name)
	state := filepath.Join(job, "state")
	for _, subdir := range []string{state, filepath.Join(dir, "runtime", name), filepath.Join(dir, "bin")} {
		if err := os.MkdirAll(subdir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("bin/flock", "#!/bin/sh\nexit 0\n")
	write("bin/id", "#!/bin/sh\ncase $1 in -u) echo 1001;; *) echo spot-ci-runner;; esac\n")
	write("bin/pgrep", "#!/bin/sh\nexit ${MOCK_PGREP:-1}\n")
	write("bin/systemctl", `#!/bin/sh
case "$1 $2" in
  'stop spot-ci-runner@runner.service')
    exit "${MOCK_STOP:-0}"
    ;;
  'show --property=ActiveState')
    echo inactive
    ;;
  'show --property=MainPID')
    echo 0
    ;;
  'show --property=LoadState,ActiveState,SubState,Result,MainPID,ExecMainCode,ExecMainStatus')
    printf '%s\n' "$MOCK_UNIT_STATE"
    ;;
  *) exit 1 ;;
esac
`)
	// Translate only the GNU rm option on platforms that lack it. All operands
	// still refer to the temporary test directories.
	write("bin/rm", `#!/bin/sh
[ "$1" = -rf ] && [ "$2" = --one-file-system ] && [ "$3" = -- ] || exit 1
case "$4:$5" in "$MOCK_ROOT"/jobs/*:"$MOCK_ROOT"/runtime/*) ;; *) exit 1 ;; esac
exec /bin/rm -rf -- "$4" "$5"
`)
	replacements := []string{
		"export PATH=/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C", "export PATH=$MOCK_ROOT/bin:/usr/bin:/bin LC_ALL=C",
		"state_dir=/var/lib/spot-ci-runner/jobs", "state_dir=$MOCK_ROOT/jobs",
		"runtime_dir=/run/spot-ci-runner", "runtime_dir=$MOCK_ROOT/runtime",
		"[[ $EUID == 0 ]] || die 'root required'", ": # root check replaced in test",
	}
	for i := 0; i < len(replacements); i += 2 {
		if !strings.Contains(string(source), replacements[i]) {
			t.Fatalf("guest fixture missing %q", replacements[i])
		}
	}
	write("control", strings.NewReplacer(replacements...).Replace(string(source)))

	control := func(operation, snapshot string, extraEnv ...string) (string, error) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bash, filepath.Join(dir, "control"), operation, name)
		cmd.Env = append(os.Environ(), "MOCK_ROOT="+dir, "MOCK_UNIT_STATE="+snapshot)
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	expectStatus := func(snapshot, want string) {
		t.Helper()
		out, err := control("status", snapshot)
		if err != nil || out != want {
			t.Fatalf("guest status = %q, %v; want %q", out, err, want)
		}
	}
	running := "LoadState=loaded\nActiveState=active\nSubState=running\nResult=success\nMainPID=812\nExecMainCode=0\nExecMainStatus=0"
	expectStatus(running, "running")
	hook := exec.CommandContext(t.Context(), bash, filepath.Join("..", "..", "guest", "job-started"))
	hook.Env = append(os.Environ(), "SPOT_CI_RUNNER_STATE="+state)
	if out, err := hook.CombinedOutput(); err != nil {
		t.Fatalf("job-started hook: %v, %s", err, out)
	}
	expectStatus(running, "busy")
	expectStatus("LoadState=loaded\nActiveState=active\nSubState=exited\nResult=success\nMainPID=0\nExecMainCode=1\nExecMainStatus=0", "exited")
	expectStatus("LoadState=loaded\nActiveState=failed\nSubState=failed\nResult=signal\nMainPID=0\nExecMainCode=2\nExecMainStatus=9", "failed")

	for _, fault := range []string{"MOCK_STOP=1", "MOCK_PGREP=0"} {
		out, err := control("clean", "", fault)
		if out != "" || err == nil {
			t.Fatalf("guest clean under %s returned %q, %v", fault, out, err)
		}
		if _, err := os.Stat(job); err != nil {
			t.Fatalf("cleanup under %s removed the job: %v", fault, err)
		}
	}
	for range 2 {
		out, err := control("clean", "")
		if out != "cleaned" || err != nil {
			t.Fatalf("guest clean returned %q, %v", out, err)
		}
	}
	expectStatus("", "failed")
}

func TestLegacyReadinessScript(t *testing.T) {
	script := legacyReadyScript()
	if len(script) > tatContentLimit*3/4 || !strings.Contains(script, "-x /run/spot-ci-trusted-hook/job-started.sh") {
		t.Fatal("unexpected TAT size or hook")
	}
	cmd := exec.Command("sh", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
		t.Fatalf("shell: %v %s", err, out)
	}
	normal := NewWithExecutor(nil)
	legacy := normal.WithLegacyFourSlot()
	if normal.legacyFourSlot || !legacy.legacyFourSlot {
		t.Fatal("compatibility leaked outside the selected pool")
	}
}

func TestCloudInitReadiness(t *testing.T) {
	source, err := os.ReadFile("../../guest/control")
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(string(source), "check_cloud_init() {")
	if !ok {
		t.Fatal("missing cloud-init readiness function")
	}
	body, _, ok = strings.Cut(body, "\n}")
	if !ok {
		t.Fatal("unterminated cloud-init readiness function")
	}
	const warnings = `{"status":"done","extended_status":"degraded done","errors":[],"recoverable_errors":{"DEPRECATED":["old setting"]}}`
	for _, tc := range []struct {
		name, rc, status, payload string
		ok                        bool
	}{
		{"healthy", "0", "done", "", true},
		{"deprecations", "2", "done", warnings, true},
		{"booting", "0", "running", "", false},
		{"fatal", "1", "done", warnings, false},
		{"other warning", "2", "done", strings.Replace(warnings, "DEPRECATED", "WARNING", 1), false},
		{"error", "2", "done", strings.Replace(warnings, "[]", `["failure"]`, 1), false},
		{"invalid", "2", "done", "bad json", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := `cloud-init() {
 if [[ $# == 1 ]]; then echo "status: $STATE"; else echo "$PAYLOAD";fi
 return "$RC"
 }
check_cloud_init() {` + body + "\n}\ncheck_cloud_init"
			cmd := exec.Command("bash", "-c", s)
			cmd.Env = append(os.Environ(), "STATE="+tc.status, "PAYLOAD="+tc.payload, "RC="+tc.rc)
			if out, err := cmd.CombinedOutput(); (err == nil) != tc.ok {
				t.Fatalf("%v %s", err, out)
			}
		})
	}
}

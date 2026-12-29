package tat

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

type executorFunc func(context.Context, string, string, string) (string, error)

func (f executorFunc) Execute(ctx context.Context, region, id, script string) (string, error) {
	return f(ctx, region, id, script)
}

func TestStartSendsOnlyEncryptedJIT(t *testing.T) {
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	const marker = "not-a-real-JIT; '$(id)'\n"
	secret := marker + strings.Repeat("x", maxJITBytes-len(marker))
	name := strings.Repeat("a", 63)
	calls := 0
	client := NewWithExecutor(executorFunc(func(ctx context.Context, region, id, script string) (string, error) {
		calls++
		if region != "ap-guangzhou" || id != "ins-test" {
			t.Fatalf("wrong destination %s/%s", region, id)
		}
		if strings.Contains(script, secret[:20]) || strings.Contains(script, identity.String()) ||
			strings.Contains(script, base64.StdEncoding.EncodeToString([]byte(secret))) {
			t.Fatal("cleartext JIT configuration or guest identity in script")
		}
		switch calls {
		case 1:
			if script != "#!/bin/sh\nexec "+guestControl+" prepare '"+name+"'\n" {
				t.Fatal("unexpected prepare script")
			}
			return identity.Recipient().String() + "\n", nil
		case 2:
			if base64.StdEncoding.EncodedLen(len(script)) > 16<<10 {
				t.Fatal("command exceeded shared transport budget")
			}
			prefix := "#!/bin/sh\nexec " + guestControl + " start '" + name + "' <<'SPOT_CI_AGE'\n"
			encoded, ok := strings.CutPrefix(script, prefix)
			if !ok {
				t.Fatal("missing encrypted command prefix")
			}
			encoded, ok = strings.CutSuffix(encoded, "\nSPOT_CI_AGE\n")
			if !ok || strings.Contains(encoded, "\n") {
				t.Fatal("malformed encrypted command body")
			}
			sealed, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				t.Fatal(err)
			}
			decrypted, err := age.Decrypt(bytes.NewReader(sealed), identity)
			if err != nil {
				t.Fatal(err)
			}
			actual, err := io.ReadAll(decrypted)
			if err != nil || string(actual) != secret {
				t.Fatal("age envelope did not round-trip")
			}
			return "started\n", nil
		default:
			t.Fatal("unexpected command")
			return "", nil
		}
	}))
	if err := client.Start(t.Context(), "ap-guangzhou", "ins-test", name, secret); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("got %d commands, want 2", calls)
	}
}

func TestStartRejectsInvalidInputsBeforeExecuting(t *testing.T) {
	client := NewWithExecutor(executorFunc(func(context.Context, string, string, string) (string, error) {
		t.Fatal("invalid input reached executor")
		return "", nil
	}))
	for _, name := range []string{"", "-bad", ".bad", "../bad", "bad'; id", "bad\nname", strings.Repeat("a", 64)} {
		if err := client.Start(t.Context(), "ap-guangzhou", "ins-test", name, "jit"); err == nil {
			t.Errorf("accepted invalid name %q", name)
		}
	}
	for _, jit := range []string{"", strings.Repeat("x", maxJITBytes+1)} {
		if err := client.Start(t.Context(), "ap-guangzhou", "ins-test", "runner", jit); err == nil {
			t.Error("accepted invalid JIT length")
		}
	}
	if err := client.Ready(t.Context(), "", "ins-test"); err == nil {
		t.Error("accepted an empty region")
	}
}

func TestStartRejectsUntrustedPrepareOutput(t *testing.T) {
	calls := 0
	const untrusted = "untrusted-output"
	client := NewWithExecutor(executorFunc(func(context.Context, string, string, string) (string, error) {
		calls++
		return untrusted, nil
	}))
	err := client.Start(t.Context(), "ap-guangzhou", "ins-test", "runner", "jit")
	if err == nil || strings.Contains(err.Error(), untrusted) || calls != 1 {
		t.Fatalf("unexpected handling of invalid age recipient: %v, %d calls", err, calls)
	}
}

func TestStatusAndCleanRequireGuestReceipts(t *testing.T) {
	for _, state := range []string{"running", "busy", "exited", "failed"} {
		client := NewWithExecutor(executorFunc(func(context.Context, string, string, string) (string, error) {
			return state + "\n", nil
		}))
		got, err := client.Status(t.Context(), "ap-guangzhou", "ins-test", "runner")
		if err != nil || got != state {
			t.Errorf("Status = %q, %v; want %q", got, err, state)
		}
		if err := client.Clean(t.Context(), "ap-guangzhou", "ins-test", "runner"); err == nil {
			t.Errorf("Clean accepted unexpected %q receipt", state)
		}
	}

	uncertain := errors.New("confirmation unavailable")
	client := NewWithExecutor(executorFunc(func(_ context.Context, _, _, script string) (string, error) {
		switch script {
		case guestScript("clean", "runner"):
			return "cleaned", uncertain
		case guestScript("ready", ""):
			return "ready", nil
		default:
			return "untrusted output\nbusy", nil
		}
	}))
	if err := client.Ready(t.Context(), "ap-guangzhou", "ins-test"); err != nil {
		t.Fatal(err)
	}
	if err := client.Clean(t.Context(), "ap-guangzhou", "ins-test", "runner"); !errors.Is(err, uncertain) {
		t.Fatalf("Clean error = %v", err)
	}
	if status, err := client.Status(t.Context(), "ap-guangzhou", "ins-test", "runner"); err == nil || status != "" {
		t.Fatalf("Status = %q, %v", status, err)
	}
}

func TestGuestScriptsParse(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash unavailable")
	}
	for _, name := range []string{"control", "run", "job-started", "install.sh"} {
		path := filepath.Join("..", "..", "guest", name)
		if output, err := exec.CommandContext(t.Context(), bash, "-n", path).CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", path, err, output)
		}
	}
}

func TestGuestCapacityReceipt(t *testing.T) {
	for _, output := range []string{"4\n", "0", "4 other", "04", "-1", "unsupported"} {
		client := NewWithExecutor(executorFunc(func(_ context.Context, region, id, script string) (string, error) {
			if region != "ap-guangzhou" || id != "ins-test" || script != "#!/bin/sh\nexec "+guestControl+" capacity\n" {
				t.Fatalf("unexpected capacity request to %s/%s: %q", region, id, script)
			}
			return output, nil
		}))
		n, err := client.Capacity(t.Context(), "ap-guangzhou", "ins-test")
		if output == "4\n" && (err != nil || n != 4) || output != "4\n" && err == nil {
			t.Fatalf("receipt %q: got %d, %v", output, n, err)
		}
	}
}

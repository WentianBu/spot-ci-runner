// Package tat controls a prepared Actions runner guest through Tencent TAT
// or another cloud executor.
package tat

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"spot-ci-runner/guest"

	"filippo.io/age"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
)

const (
	guestControl = "/usr/local/libexec/spot-ci-runner/control"
	callTimeout  = 60 * time.Second
	maxJITBytes  = 8 << 10
)

var (
	targetPart = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)
	runnerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)
)

// Executor runs a raw shell script as root on the Linux instance in region.
// It waits for confirmed exit zero and returns decoded command output. It
// returns an error on all other outcomes. Errors must exclude command content
// and output. Execute must honor ctx and may be called concurrently.
type Executor interface {
	Execute(ctx context.Context, region, id, script string) (string, error)
}

// Client controls a runner using short, synchronous guest commands.
type Client struct {
	legacyFourSlot bool
	executor       Executor
	checkAgent     func(context.Context, string, string) error
}

// New creates a client backed by the official Tencent Cloud TAT SDK.
func New(credential common.CredentialIface) (*Client, error) {
	if credential == nil {
		return nil, errors.New("TAT credential is required")
	}
	executor := newTencentExecutor(credential)
	return &Client{executor: executor, checkAgent: executor.ready}, nil
}

// NewWithExecutor creates a guest client backed by a cloud executor.
func NewWithExecutor(executor Executor) *Client {
	return &Client{executor: executor}
}

// Ready verifies agent connectivity and the prerequisites for running a job.
func (c *Client) Ready(ctx context.Context, region, id string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := c.validateTarget(region, id); err != nil {
		return err
	}
	if c.checkAgent != nil {
		if err := c.checkAgent(ctx, region, id); err != nil {
			return err
		}
	}
	script := guestScript("ready", "")
	if c.legacyFourSlot {
		script = legacyReadyScript()
	}
	return c.expect(ctx, region, id, "ready", script, "ready")
}

// WithLegacyFourSlot returns a pool-local client for the first trusted image.
// This opt-in is never inferred from provider or guest capacity alone.
func (c *Client) WithLegacyFourSlot() *Client {
	clone := *c
	clone.legacyFourSlot = true
	return &clone
}

//go:embed legacy-ready.sh
var legacyReady string

func legacyReadyScript() string {
	control := strings.Replace(guest.Control, "/usr/local/libexec/spot-ci-runner/job-started.sh", "/run/spot-ci-trusted-hook/job-started.sh", 1)
	return legacyReady + "exec /bin/bash -s -- ready <<'SPOT_CI_READY'\n" + control + "\nSPOT_CI_READY\n"
}

// Capacity returns the number of slots configured by the guest image.
func (c *Client) Capacity(ctx context.Context, region, id string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	output, err := c.run(ctx, region, id, "capacity", guestScript("capacity", ""))
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(output)
	if err != nil || n < 1 || strconv.Itoa(n) != output {
		return 0, errors.New("guest capacity returned an invalid receipt")
	}
	return n, nil
}

// Start reserves the guest slot and starts one runner. If Start returns an
// error, check Status before destroying the instance. Never reuse that guest.
func (c *Client) Start(ctx context.Context, region, id, name, jit string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := validateName(name); err != nil {
		return err
	}
	if len(jit) == 0 || len(jit) > maxJITBytes {
		return errors.New("runner JIT configuration must contain 1 to 8192 bytes")
	}
	recipient, err := c.run(ctx, region, id, "prepare", guestScript("prepare", name))
	if err != nil {
		return err
	}
	envelope, err := sealJIT(recipient, jit)
	if err != nil {
		return err
	}
	// Base64 has no line breaks or shell metacharacters that can end the
	// quoted here-document. Only ciphertext is sent in the second command.
	script := strings.TrimSuffix(guestScript("start", name), "\n") +
		" <<'SPOT_CI_AGE'\n" + envelope + "\nSPOT_CI_AGE\n"
	return c.expect(ctx, region, id, "start", script, "started")
}

// Status returns running before the job-started hook, busy once the hook runs,
// exited after a zero process exit, or failed for a missing or crashed runner.
// An error means the guest's state could not be established.
func (c *Client) Status(ctx context.Context, region, id, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := validateName(name); err != nil {
		return "", err
	}
	state, err := c.run(ctx, region, id, "status", guestScript("status", name))
	if err != nil {
		return "", err
	}
	switch state {
	case "running", "busy", "exited", "failed":
		return state, nil
	default:
		return "", errors.New("guest status returned an invalid receipt")
	}
}

// Clean synchronously stops the runner and removes its local state. An error
// means the caller must destroy the instance.
func (c *Client) Clean(ctx context.Context, region, id, name string) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if err := validateName(name); err != nil {
		return err
	}
	return c.expect(ctx, region, id, "clean", guestScript("clean", name), "cleaned")
}

func (c *Client) validateTarget(region, id string) error {
	if c.executor == nil {
		return errors.New("runner guest executor is required")
	}
	if !targetPart.MatchString(region) || !targetPart.MatchString(id) {
		return errors.New("invalid cloud region or instance ID")
	}
	return nil
}

func validateName(name string) error {
	if !runnerName.MatchString(name) {
		return errors.New("invalid runner name")
	}
	return nil
}

func guestScript(operation, name string) string {
	script := "#!/bin/sh\nexec " + guestControl + " " + operation
	if name != "" {
		script += " '" + name + "'"
	}
	return script + "\n"
}

func (c *Client) run(ctx context.Context, region, id, operation, script string) (string, error) {
	if err := c.validateTarget(region, id); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	output, err := c.executor.Execute(ctx, region, id, script)
	if err != nil {
		return "", fmt.Errorf("guest %s: %w", operation, err)
	}
	return strings.TrimSpace(output), nil
}

func (c *Client) expect(ctx context.Context, region, id, operation, script, expected string) error {
	output, err := c.run(ctx, region, id, operation, script)
	if err != nil {
		return err
	}
	if output != expected {
		return fmt.Errorf("guest %s returned an invalid receipt", operation)
	}
	return nil
}

func sealJIT(publicKey, jit string) (string, error) {
	recipient, err := age.ParseX25519Recipient(publicKey)
	if err != nil {
		return "", errors.New("guest prepare returned an invalid age recipient")
	}
	var ciphertext bytes.Buffer
	writer, err := age.Encrypt(&ciphertext, recipient)
	if err != nil {
		return "", errors.New("initialize runner JIT envelope")
	}
	if _, err := io.WriteString(writer, jit); err != nil {
		return "", errors.New("write runner JIT envelope")
	}
	if err := writer.Close(); err != nil {
		return "", errors.New("finish runner JIT envelope")
	}
	return base64.StdEncoding.EncodeToString(ciphertext.Bytes()), nil
}

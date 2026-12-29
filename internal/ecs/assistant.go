package ecs

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	maxEncodedCommandSize = 24 * 1024
	commandTimeout        = "300"
	invocationTimeout     = 6 * time.Minute
)

// Execute runs a one-shot Linux shell script via Cloud Assistant and waits for
// an explicit zero exit code. Errors never include the script or its output.
func (c *Client) Execute(ctx context.Context, region, id, script string) (string, error) {
	if id == "" || strings.TrimSpace(script) == "" {
		return "", errors.New("ecs RunCommand: an instance ID and a script are required")
	}
	if !strings.HasPrefix(script, "#!") {
		script = "#!/bin/sh\n" + script
	}
	shebang, body, _ := strings.Cut(script, "\n")
	// Cloud Assistant reports stdout. Redirect stderr at the shell level.
	script = shebang + "\nexec 2>&1\n" + body
	if base64.StdEncoding.EncodedLen(len(script)) > maxEncodedCommandSize {
		return "", errors.New("ecs RunCommand: encoded script exceeds the Cloud Assistant size limit")
	}
	ctx, cancel := context.WithTimeout(ctx, invocationTimeout)
	defer cancel()
	var command struct{ InvokeId string }
	err := c.call(ctx, "RunCommand", region, map[string]string{
		"InstanceId.1": id, "Type": "RunShellScript", "Username": "root",
		"ContentEncoding": "Base64", "CommandContent": base64.StdEncoding.EncodeToString([]byte(script)),
		"KeepCommand": "false", "EnableParameter": "false", "RepeatMode": "Once", "Timeout": commandTimeout,
	}, &command)
	if err != nil {
		return "", commandAPIError(ctx, "RunCommand", err)
	}
	if command.InvokeId == "" {
		return "", errors.New("ecs RunCommand: missing invocation ID")
	}
	params := map[string]string{"InvokeId": command.InvokeId, "InstanceId": id, "ContentEncoding": "Base64"}
	for {
		var response struct {
			Invocation struct {
				InvocationResults struct{ InvocationResult []invocationResult }
			}
		}
		if err := c.call(ctx, "DescribeInvocationResults", region, params, &response); err != nil {
			return "", commandAPIError(ctx, "DescribeInvocationResults", err)
		}
		for _, result := range response.Invocation.InvocationResults.InvocationResult {
			if result.InstanceId != id || (result.InvokeId != "" && result.InvokeId != command.InvokeId) {
				continue
			}
			if output, done, err := result.finish(); done {
				return output, err
			}
		}
		timer := time.NewTimer(c.pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("ecs Cloud Assistant: waiting for command: %w", ctx.Err())
		case <-timer.C:
		}
	}
}

type invocationResult struct {
	InvokeId, InstanceId, InvocationStatus, Output string
	ExitCode                                       *int64
	Dropped                                        int64
}

func (r invocationResult) finish() (string, bool, error) {
	switch r.InvocationStatus {
	case "Pending", "Running", "Stopping":
		return "", false, nil
	case "Success", "Finished":
		if r.ExitCode == nil {
			return "", true, errors.New("ecs Cloud Assistant: completed command did not report an exit code")
		}
		if *r.ExitCode != 0 {
			return "", true, fmt.Errorf("ecs Cloud Assistant: command exited with code %d", *r.ExitCode)
		}
		if r.Dropped > 0 {
			return "", true, errors.New("ecs Cloud Assistant: command output was truncated")
		}
		output, err := base64.StdEncoding.DecodeString(r.Output)
		if err != nil {
			return "", true, errors.New("ecs Cloud Assistant: invalid base64 command output")
		}
		return string(output), true, nil
	case "Failed":
		if r.ExitCode != nil && *r.ExitCode != 0 {
			return "", true, fmt.Errorf("ecs Cloud Assistant: command exited with code %d", *r.ExitCode)
		}
		return "", true, errors.New("ecs Cloud Assistant: command failed")
	case "Invalid", "Aborted", "Error", "Timeout", "Cancelled", "Terminated", "Stopped":
		return "", true, fmt.Errorf("ecs Cloud Assistant: command state %s", r.InvocationStatus)
	default:
		return "", true, errors.New("ecs Cloud Assistant: unexpected command state")
	}
}

func commandAPIError(ctx context.Context, action string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("ecs %s: %w", action, ctx.Err())
	}
	var api *apiError
	if errors.As(err, &api) {
		return fmt.Errorf("ecs %s: Cloud Assistant returned HTTP %d", action, api.status)
	}
	return fmt.Errorf("ecs %s: Cloud Assistant request or response failed", action)
}

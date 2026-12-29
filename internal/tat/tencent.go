package tat

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	tcerr "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/profile"
	sdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/tat/v20201028"
)

const (
	tatContentLimit   = 64 << 10
	tatCommandTimeout = 30 // Seconds on the instance after dispatch.
)

var (
	invocationID = regexp.MustCompile(`^inv-[A-Za-z0-9]{1,64}$`)
	sdkCode      = regexp.MustCompile(`^[A-Za-z0-9.]{1,128}$`)
)

type tatAPI interface {
	DescribeAutomationAgentStatusWithContext(context.Context, *sdk.DescribeAutomationAgentStatusRequest) (*sdk.DescribeAutomationAgentStatusResponse, error)
	RunCommandWithContext(context.Context, *sdk.RunCommandRequest) (*sdk.RunCommandResponse, error)
	DescribeInvocationTasksWithContext(context.Context, *sdk.DescribeInvocationTasksRequest) (*sdk.DescribeInvocationTasksResponse, error)
}

type tencentExecutor struct {
	forRegion    func(string) (tatAPI, error)
	pollInterval time.Duration
}

func newTencentExecutor(credential common.CredentialIface) *tencentExecutor {
	var mu sync.Mutex
	clients := make(map[string]*sdk.Client)
	return &tencentExecutor{
		pollInterval: time.Second,
		forRegion: func(region string) (tatAPI, error) {
			mu.Lock()
			defer mu.Unlock()
			if client := clients[region]; client != nil {
				return client, nil
			}
			cfg := profile.NewClientProfile()
			cfg.DisableRegionBreaker = true
			cfg.HttpProfile.ReqTimeout = 10
			client, err := sdk.NewClient(credential, region, cfg)
			if err != nil {
				return nil, errors.New("initialize Tencent TAT SDK client")
			}
			clients[region] = client
			return client, nil
		},
	}
}

func (e *tencentExecutor) ready(ctx context.Context, region, id string) error {
	client, err := e.forRegion(region)
	if err != nil {
		return err
	}
	req := sdk.NewDescribeAutomationAgentStatusRequest()
	req.InstanceIds = common.StringPtrs([]string{id})
	resp, err := client.DescribeAutomationAgentStatusWithContext(ctx, req)
	if err != nil {
		return apiError(ctx, "DescribeAutomationAgentStatus", err)
	}
	if resp == nil || resp.Response == nil {
		return errors.New("TAT returned no agent status response")
	}
	agents := resp.Response.AutomationAgentSet
	if len(agents) != 1 || agents[0] == nil || value(agents[0].InstanceId) != id ||
		value(agents[0].AgentStatus) != "Online" || value(agents[0].Environment) != "Linux" {
		return errors.New("TAT Linux agent is not online")
	}
	return nil
}

func (e *tencentExecutor) Execute(ctx context.Context, region, id, script string) (string, error) {
	if base64.StdEncoding.EncodedLen(len(script)) > tatContentLimit {
		return "", errors.New("TAT command exceeds the 64 KiB encoded limit")
	}
	client, err := e.forRegion(region)
	if err != nil {
		return "", err
	}
	req := sdk.NewRunCommandRequest()
	req.InstanceIds = common.StringPtrs([]string{id})
	req.CommandName = common.StringPtr("spot-ci-runner")
	req.CommandType = common.StringPtr("SHELL")
	req.Content = common.StringPtr(base64.StdEncoding.EncodeToString([]byte(script)))
	req.Username = common.StringPtr("root")
	req.WorkingDirectory = common.StringPtr("/")
	req.Timeout = common.Uint64Ptr(tatCommandTimeout)
	req.SaveCommand = common.BoolPtr(false)
	req.EnableParameter = common.BoolPtr(false)
	resp, err := client.RunCommandWithContext(ctx, req)
	if err != nil {
		return "", apiError(ctx, "RunCommand", err)
	}
	if resp == nil || resp.Response == nil || !invocationID.MatchString(value(resp.Response.InvocationId)) {
		return "", errors.New("TAT returned no valid invocation ID")
	}
	return e.wait(ctx, client, id, *resp.Response.InvocationId)
}

func (e *tencentExecutor) wait(ctx context.Context, client tatAPI, id, invocation string) (string, error) {
	req := sdk.NewDescribeInvocationTasksRequest()
	req.Filters = []*sdk.Filter{
		{Name: common.StringPtr("invocation-id"), Values: common.StringPtrs([]string{invocation})},
		{Name: common.StringPtr("instance-id"), Values: common.StringPtrs([]string{id})},
	}
	req.HideOutput = common.BoolPtr(false)

	ticker := time.NewTicker(e.pollInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("TAT invocation %s: %w", invocation, err)
		}
		resp, err := client.DescribeInvocationTasksWithContext(ctx, req)
		if err != nil {
			return "", fmt.Errorf("TAT invocation %s: %w", invocation, apiError(ctx, "DescribeInvocationTasks", err))
		}
		output, done, err := taskOutput(resp, id, invocation)
		if err != nil || done {
			return output, err
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("TAT invocation %s: %w", invocation, ctx.Err())
		case <-ticker.C:
		}
	}
}

func taskOutput(resp *sdk.DescribeInvocationTasksResponse, id, invocation string) (string, bool, error) {
	if resp == nil || resp.Response == nil {
		return "", false, fmt.Errorf("TAT invocation %s returned no task response", invocation)
	}
	tasks := resp.Response.InvocationTaskSet
	if len(tasks) == 0 {
		return "", false, nil // The invocation may not be visible yet.
	}
	if len(tasks) != 1 || tasks[0] == nil || value(tasks[0].InstanceId) != id ||
		value(tasks[0].InvocationId) != invocation || value(resp.Response.TotalCount) > 1 {
		return "", false, fmt.Errorf("TAT invocation %s returned unexpected tasks", invocation)
	}
	task := tasks[0]
	switch status := value(task.TaskStatus); status {
	case "PENDING", "DELIVERING", "DELIVER_DELAYED", "RUNNING", "CANCELLING":
		return "", false, nil
	case "SUCCESS":
		result := task.TaskResult
		if result == nil || result.ExitCode == nil || *result.ExitCode != 0 || value(result.Dropped) != 0 {
			return "", false, fmt.Errorf("TAT invocation %s returned an invalid command result", invocation)
		}
		output, err := base64.StdEncoding.DecodeString(value(result.Output))
		if err != nil {
			return "", false, fmt.Errorf("TAT invocation %s returned invalid output encoding", invocation)
		}
		return string(output), true, nil
	case "DELIVER_FAILED", "START_FAILED", "FAILED", "TIMEOUT", "TASK_TIMEOUT", "CANCELLED", "TERMINATED":
		return "", false, fmt.Errorf("TAT invocation %s ended with %s", invocation, status)
	default:
		return "", false, fmt.Errorf("TAT invocation %s returned an unknown task status", invocation)
	}
}

func apiError(ctx context.Context, action string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("TAT %s: %w", action, ctx.Err())
	}
	var sdkErr *tcerr.TencentCloudSDKError
	if errors.As(err, &sdkErr) && sdkCode.MatchString(sdkErr.GetCode()) {
		// API messages and SDK causes may include request or response content.
		return fmt.Errorf("TAT %s failed (%s)", action, sdkErr.GetCode())
	}
	return fmt.Errorf("TAT %s failed", action)
}

func value[T any](p *T) T {
	if p != nil {
		return *p
	}
	var zero T
	return zero
}

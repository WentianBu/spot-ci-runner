package tat

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common"
	tcerr "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/common/errors"
	sdk "github.com/tencentcloud/tencentcloud-sdk-go/tencentcloud/tat/v20201028"
)

const (
	testInstance   = "ins-test"
	testInvocation = "inv-test"
)

type mockTAT struct {
	agent func(*sdk.DescribeAutomationAgentStatusRequest) *sdk.DescribeAutomationAgentStatusResponse
	run   func(*sdk.RunCommandRequest) (*sdk.RunCommandResponse, error)
	tasks func(*sdk.DescribeInvocationTasksRequest) *sdk.DescribeInvocationTasksResponse
}

func (api mockTAT) DescribeAutomationAgentStatusWithContext(_ context.Context, req *sdk.DescribeAutomationAgentStatusRequest) (*sdk.DescribeAutomationAgentStatusResponse, error) {
	return api.agent(req), nil
}

func (api mockTAT) RunCommandWithContext(_ context.Context, req *sdk.RunCommandRequest) (*sdk.RunCommandResponse, error) {
	return api.run(req)
}

func (api mockTAT) DescribeInvocationTasksWithContext(_ context.Context, req *sdk.DescribeInvocationTasksRequest) (*sdk.DescribeInvocationTasksResponse, error) {
	return api.tasks(req), nil
}

func testTencent(api tatAPI) *tencentExecutor {
	return &tencentExecutor{
		forRegion:    func(string) (tatAPI, error) { return api, nil },
		pollInterval: time.Millisecond,
	}
}

func invocationResponse() *sdk.RunCommandResponse {
	return &sdk.RunCommandResponse{Response: &sdk.RunCommandResponseParams{InvocationId: common.StringPtr(testInvocation)}}
}

func taskResponse(status string, result *sdk.TaskResult) *sdk.DescribeInvocationTasksResponse {
	return &sdk.DescribeInvocationTasksResponse{Response: &sdk.DescribeInvocationTasksResponseParams{
		InvocationTaskSet: []*sdk.InvocationTask{{
			InvocationId: common.StringPtr(testInvocation),
			InstanceId:   common.StringPtr(testInstance),
			TaskStatus:   common.StringPtr(status),
			TaskResult:   result,
		}},
	}}
}

func TestTencentExecuteWaitsForSuccess(t *testing.T) {
	const script = "#!/bin/sh\nexec /usr/local/libexec/spot-ci-runner/control ready\n"
	polls := 0
	tencent := testTencent(mockTAT{
		run: func(req *sdk.RunCommandRequest) (*sdk.RunCommandResponse, error) {
			if len(req.InstanceIds) != 1 || value(req.InstanceIds[0]) != testInstance {
				t.Fatal("unexpected run target")
			}
			if value(req.CommandType) != "SHELL" || value(req.Username) != "root" ||
				req.SaveCommand == nil || *req.SaveCommand || req.EnableParameter == nil || *req.EnableParameter ||
				value(req.Timeout) != tatCommandTimeout || req.OutputCOSBucketUrl != nil {
				t.Fatal("unexpected command execution options")
			}
			if value(req.Content) != base64.StdEncoding.EncodeToString([]byte(script)) {
				t.Fatal("unexpected command content")
			}
			return invocationResponse(), nil
		},
		tasks: func(req *sdk.DescribeInvocationTasksRequest) *sdk.DescribeInvocationTasksResponse {
			if req.HideOutput == nil || *req.HideOutput || len(req.Filters) != 2 ||
				value(req.Filters[0].Name) != "invocation-id" || value(req.Filters[0].Values[0]) != testInvocation ||
				value(req.Filters[1].Name) != "instance-id" || value(req.Filters[1].Values[0]) != testInstance {
				t.Fatal("task lookup is missing invocation or instance filter")
			}
			polls++
			switch polls {
			case 1:
				return &sdk.DescribeInvocationTasksResponse{Response: &sdk.DescribeInvocationTasksResponseParams{}}
			case 2:
				return taskResponse("DELIVER_DELAYED", nil)
			default:
				return taskResponse("SUCCESS", &sdk.TaskResult{
					ExitCode: common.Int64Ptr(0),
					Output:   common.StringPtr("cmVhZHkK"),
				})
			}
		},
	})
	out, err := tencent.Execute(t.Context(), "ap-guangzhou", testInstance, script)
	if out != "ready\n" || err != nil || polls != 3 {
		t.Fatalf("output = %q, error = %v, polls = %d", out, err, polls)
	}
}

func TestTencentExecuteFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		result *sdk.TaskResult
	}{
		{"exit nonzero", "SUCCESS", &sdk.TaskResult{ExitCode: common.Int64Ptr(1)}},
		{"missing exit code", "SUCCESS", &sdk.TaskResult{}},
		{"truncated output", "SUCCESS", &sdk.TaskResult{ExitCode: common.Int64Ptr(0), Dropped: common.Uint64Ptr(1)}},
		{"invalid output", "SUCCESS", &sdk.TaskResult{ExitCode: common.Int64Ptr(0), Output: common.StringPtr("invalid base64 !")}},
		{"timed out", "TIMEOUT", nil},
		{"failed", "FAILED", &sdk.TaskResult{Output: common.StringPtr("private mocked guest stdout")}},
		{"unknown status", "unrecognized", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tencent := testTencent(mockTAT{
				run: func(*sdk.RunCommandRequest) (*sdk.RunCommandResponse, error) { return invocationResponse(), nil },
				tasks: func(*sdk.DescribeInvocationTasksRequest) *sdk.DescribeInvocationTasksResponse {
					resp := taskResponse(tc.status, tc.result)
					resp.Response.InvocationTaskSet[0].ErrorInfo = common.StringPtr("private mocked guest stderr")
					return resp
				},
			})
			out, err := tencent.Execute(t.Context(), "ap-guangzhou", testInstance, "test script")
			if out != "" || err == nil || strings.Contains(err.Error(), "private mocked guest") {
				t.Fatalf("unexpected output = %q, error = %v", out, err)
			}
		})
	}
}

func TestTencentExecuteDoesNotLeakAPIResponse(t *testing.T) {
	tencent := testTencent(mockTAT{run: func(*sdk.RunCommandRequest) (*sdk.RunCommandResponse, error) {
		return nil, tcerr.NewTencentCloudSDKError("InvalidParameter", "private request content", "request-id")
	}})
	out, err := tencent.Execute(t.Context(), "ap-guangzhou", testInstance, "test script")
	if out != "" || err == nil || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), "InvalidParameter") {
		t.Fatalf("unexpected output = %q, error = %v", out, err)
	}
}

func TestTencentWaitHonorsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tencent := testTencent(mockTAT{
		run: func(*sdk.RunCommandRequest) (*sdk.RunCommandResponse, error) { return invocationResponse(), nil },
		tasks: func(*sdk.DescribeInvocationTasksRequest) *sdk.DescribeInvocationTasksResponse {
			cancel()
			return taskResponse("PENDING", nil)
		},
	})
	if _, err := tencent.Execute(ctx, "ap-guangzhou", testInstance, "test script"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Execute returned %v, want cancellation", err)
	}
}

func TestTencentReadyRequiresOnlineLinuxAgent(t *testing.T) {
	for _, status := range []string{"Online", "Offline"} {
		t.Run(status, func(t *testing.T) {
			tencent := testTencent(mockTAT{
				agent: func(req *sdk.DescribeAutomationAgentStatusRequest) *sdk.DescribeAutomationAgentStatusResponse {
					if len(req.InstanceIds) != 1 || value(req.InstanceIds[0]) != testInstance {
						t.Fatal("agent lookup is not scoped to target instance")
					}
					return &sdk.DescribeAutomationAgentStatusResponse{Response: &sdk.DescribeAutomationAgentStatusResponseParams{
						AutomationAgentSet: []*sdk.AutomationAgentInfo{{
							InstanceId:  common.StringPtr(testInstance),
							Environment: common.StringPtr("Linux"),
							AgentStatus: common.StringPtr(status),
						}},
					}}
				},
			})
			err := tencent.ready(t.Context(), "ap-guangzhou", testInstance)
			if (err == nil) != (status == "Online") {
				t.Fatalf("Ready with %s agent returned %v", status, err)
			}
		})
	}
}

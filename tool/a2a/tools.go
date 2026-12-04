package a2a

import (
	"context"
	"fmt"
	"iter"
	"slices"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/speed2exe/ag/tool"
)

// ToolPrefix is prepended to every outbound A2A client tool name.
const ToolPrefix = "a2a_"

type agentRef struct {
	AgentURL string `json:"agent_url" jsonschema:"URL of the A2A agent (from the agent cards listed in instructions)."`
}

func (r agentRef) agentURL() string { return r.AgentURL }

// listTasksReq strips a2acore.ListTasksRequest's MarshalJSON method so encoding/json/v2 allows embedding it.
type listTasksReq a2acore.ListTasksRequest

type (
	getTaskInput struct {
		agentRef
		a2acore.GetTaskRequest
	}
	listTasksInput struct {
		agentRef
		listTasksReq
	}
	cancelTaskInput struct {
		agentRef
		a2acore.CancelTaskRequest
	}
	subscribeTaskInput struct {
		agentRef
		a2acore.SubscribeToTaskRequest
	}
	getPushConfigInput struct {
		agentRef
		a2acore.GetTaskPushConfigRequest
	}
	listPushConfigsInput struct {
		agentRef
		a2acore.ListTaskPushConfigRequest
	}
	createPushConfigInput struct {
		agentRef
		a2acore.PushConfig
	}
	deletePushConfigInput struct {
		agentRef
		a2acore.DeleteTaskPushConfigRequest
	}
	getExtendedCardInput struct {
		agentRef
		a2acore.GetExtendedAgentCardRequest
	}
)

type streamEventsOutput struct {
	Events []a2acore.StreamResponse `json:"events"`
}

type deleteOutput struct {
	Deleted bool `json:"deleted"`
}

// Tools returns all A2A client protocol methods as tools when at least one agent is configured.
// The tool definitions (and their JSON schemas) are constructed once and cached.
func (c *Clients) Tools() []*tool.Tool {
	if c == nil || len(c.agents) == 0 {
		return nil
	}
	c.toolsOnce.Do(func() {
		c.tools = c.buildTools()
	})
	return slices.Clone(c.tools)
}

func (c *Clients) buildTools() []*tool.Tool {
	return []*tool.Tool{
		newTool(c, "send_message",
			"Send a message to an A2A agent (non-streaming). Creates a new task, continues an existing task when taskId is set, or returns a direct message response.",
			func(ctx context.Context, client *a2aclient.Client, in *sendMessageInput) (*a2acore.StreamResponse, error) {
				req, err := in.toRequest()
				if err != nil {
					return nil, err
				}
				res, err := client.SendMessage(ctx, req)
				if err != nil {
					return nil, err
				}
				return &a2acore.StreamResponse{Event: res}, nil
			}),
		newTool(c, "send_streaming_message",
			"Send a message to an A2A agent using streaming and collect all streamed events until the stream completes. Automatically falls back to non-streaming if the agent does not support streaming.",
			func(ctx context.Context, client *a2aclient.Client, in *sendMessageInput) (*streamEventsOutput, error) {
				req, err := in.toRequest()
				if err != nil {
					return nil, err
				}
				return collectStream(client.SendStreamingMessage(ctx, req))
			}),
		newTool(c, "get_task",
			"Get the current state, status, artifacts, and optional history of a task from an A2A agent.",
			func(ctx context.Context, client *a2aclient.Client, in *getTaskInput) (*a2acore.Task, error) {
				return client.GetTask(ctx, &in.GetTaskRequest)
			}),
		newTool(c, "list_tasks",
			"List tasks from an A2A agent with optional filtering (status: TASK_STATE_SUBMITTED, TASK_STATE_WORKING, TASK_STATE_COMPLETED, TASK_STATE_FAILED, TASK_STATE_CANCELED, TASK_STATE_INPUT_REQUIRED, TASK_STATE_REJECTED, TASK_STATE_AUTH_REQUIRED; statusTimestampAfter: RFC3339) and pagination.",
			func(ctx context.Context, client *a2aclient.Client, in *listTasksInput) (*a2acore.ListTasksResponse, error) {
				return client.ListTasks(ctx, (*a2acore.ListTasksRequest)(&in.listTasksReq))
			}),
		newTool(c, "cancel_task",
			"Request cancellation of an ongoing task on an A2A agent.",
			func(ctx context.Context, client *a2aclient.Client, in *cancelTaskInput) (*a2acore.Task, error) {
				return client.CancelTask(ctx, &in.CancelTaskRequest)
			}),
		newTool(c, "subscribe_to_task",
			"Subscribe to streaming updates for an existing task on an A2A agent and collect events until the stream finishes.",
			func(ctx context.Context, client *a2aclient.Client, in *subscribeTaskInput) (*streamEventsOutput, error) {
				return collectStream(client.SubscribeToTask(ctx, &in.SubscribeToTaskRequest))
			}),
		newTool(c, "get_task_push_config",
			"Get a specific push notification configuration for a task on an A2A agent.",
			func(ctx context.Context, client *a2aclient.Client, in *getPushConfigInput) (*a2acore.PushConfig, error) {
				return client.GetTaskPushConfig(ctx, &in.GetTaskPushConfigRequest)
			}),
		newTool(c, "list_task_push_configs",
			"List push notification configurations for a task on an A2A agent.",
			func(ctx context.Context, client *a2aclient.Client, in *listPushConfigsInput) (*a2acore.ListTaskPushConfigResponse, error) {
				configs, err := client.ListTaskPushConfigs(ctx, &in.ListTaskPushConfigRequest)
				if err != nil {
					return nil, err
				}
				return &a2acore.ListTaskPushConfigResponse{Configs: configs}, nil
			}),
		newTool(c, "create_task_push_config",
			"Create a push notification configuration for a task on an A2A agent.",
			func(ctx context.Context, client *a2aclient.Client, in *createPushConfigInput) (*a2acore.PushConfig, error) {
				return client.CreateTaskPushConfig(ctx, &in.PushConfig)
			}),
		newTool(c, "delete_task_push_config",
			"Delete a push notification configuration for a task on an A2A agent.",
			func(ctx context.Context, client *a2aclient.Client, in *deletePushConfigInput) (*deleteOutput, error) {
				if err := client.DeleteTaskPushConfig(ctx, &in.DeleteTaskPushConfigRequest); err != nil {
					return nil, err
				}
				return &deleteOutput{Deleted: true}, nil
			}),
		newTool(c, "get_extended_agent_card",
			"Fetch the authenticated extended agent card from an A2A agent (when supported by the agent).",
			func(ctx context.Context, client *a2aclient.Client, in *getExtendedCardInput) (*a2acore.AgentCard, error) {
				return client.GetExtendedAgentCard(ctx, &in.GetExtendedAgentCardRequest)
			}),
	}
}

func newTool[In interface{ agentURL() string }, Out any](
	c *Clients,
	name, desc string,
	fn func(context.Context, *a2aclient.Client, *In) (*Out, error),
) *tool.Tool {
	return tool.NewJSONTool(ToolPrefix+name, desc, func(ctx context.Context, in *In) (*Out, error) {
		client, err := c.resolveClient((*in).agentURL())
		if err != nil {
			return nil, err
		}
		return fn(ctx, client, in)
	})
}

const maxStreamEvents = 10000

func collectStream(seq iter.Seq2[a2acore.Event, error]) (*streamEventsOutput, error) {
	events := []a2acore.StreamResponse{}
	for ev, err := range seq {
		if err != nil {
			if len(events) > 0 {
				return nil, fmt.Errorf("stream interrupted after %d events: %w", len(events), err)
			}
			return nil, err
		}
		if len(events) >= maxStreamEvents {
			return nil, fmt.Errorf("stream exceeded maximum event limit (%d)", maxStreamEvents)
		}
		events = append(events, a2acore.StreamResponse{Event: ev})
	}
	return &streamEventsOutput{Events: events}, nil
}

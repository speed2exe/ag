package a2a

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"slices"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/speed2exe/ag/tool"
)

// ToolPrefix is prepended to every outbound A2A client tool name.
const ToolPrefix = "a2a_"

type streamEventsOutput struct {
	Events []a2acore.StreamResponse `json:"events"`
}

type deleteOutput struct {
	Deleted bool `json:"deleted"`
}

// Tools returns all A2A client protocol methods as tools when at least one agent is configured.
func (c *Clients) Tools() []*tool.Tool {
	if c == nil {
		return nil
	}
	return c.tools
}

func (c *Clients) buildTools() []*tool.Tool {
	return []*tool.Tool{
		newTool(c, "send_message",
			"Send a message to an A2A agent (non-streaming). Creates a new task, continues an existing task when taskId is set, or returns a direct message response.",
			func(client *a2aclient.Client, ctx context.Context, in *sendMessageInput) (*a2acore.StreamResponse, error) {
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
			func(client *a2aclient.Client, ctx context.Context, in *sendMessageInput) (*streamEventsOutput, error) {
				req, err := in.toRequest()
				if err != nil {
					return nil, err
				}
				return collectStream(client.SendStreamingMessage(ctx, req))
			}),
		newTool(c, "get_task",
			"Get the current state, status, artifacts, and optional history of a task from an A2A agent.",
			(*a2aclient.Client).GetTask),
		newTool(c, "list_tasks",
			"List tasks from an A2A agent with optional filtering (status: TASK_STATE_SUBMITTED, TASK_STATE_WORKING, TASK_STATE_COMPLETED, TASK_STATE_FAILED, TASK_STATE_CANCELED, TASK_STATE_INPUT_REQUIRED, TASK_STATE_REJECTED, TASK_STATE_AUTH_REQUIRED; statusTimestampAfter: RFC3339) and pagination.",
			(*a2aclient.Client).ListTasks),
		newTool(c, "cancel_task",
			"Request cancellation of an ongoing task on an A2A agent.",
			(*a2aclient.Client).CancelTask),
		newTool(c, "subscribe_to_task",
			"Subscribe to streaming updates for an existing task on an A2A agent and collect events until the stream finishes.",
			func(client *a2aclient.Client, ctx context.Context, in *a2acore.SubscribeToTaskRequest) (*streamEventsOutput, error) {
				return collectStream(client.SubscribeToTask(ctx, in))
			}),
		newTool(c, "get_task_push_config",
			"Get a specific push notification configuration for a task on an A2A agent.",
			(*a2aclient.Client).GetTaskPushConfig),
		newTool(c, "list_task_push_configs",
			"List push notification configurations for a task on an A2A agent.",
			func(client *a2aclient.Client, ctx context.Context, in *a2acore.ListTaskPushConfigRequest) (*a2acore.ListTaskPushConfigResponse, error) {
				configs, err := client.ListTaskPushConfigs(ctx, in)
				if err != nil {
					return nil, err
				}
				return &a2acore.ListTaskPushConfigResponse{Configs: configs}, nil
			}),
		newTool(c, "create_task_push_config",
			"Create a push notification configuration for a task on an A2A agent.",
			(*a2aclient.Client).CreateTaskPushConfig),
		newTool(c, "delete_task_push_config",
			"Delete a push notification configuration for a task on an A2A agent.",
			func(client *a2aclient.Client, ctx context.Context, in *a2acore.DeleteTaskPushConfigRequest) (*deleteOutput, error) {
				if err := client.DeleteTaskPushConfig(ctx, in); err != nil {
					return nil, err
				}
				return &deleteOutput{Deleted: true}, nil
			}),
		newTool(c, "get_extended_agent_card",
			"Fetch the authenticated extended agent card from an A2A agent (when supported by the agent).",
			(*a2aclient.Client).GetExtendedAgentCard),
	}
}

func newTool[Req, Out any](
	c *Clients,
	name, desc string,
	fn func(*a2aclient.Client, context.Context, *Req) (*Out, error),
) *tool.Tool {
	fullName := ToolPrefix + name
	s, err := jsonschema.For[Req](nil)
	if err != nil {
		panic(fmt.Errorf("failed to generate json schema for tool %s: %w", fullName, err))
	}
	if s.Properties == nil {
		s.Properties = make(map[string]*jsonschema.Schema)
	}
	s.Properties["agent_url"] = &jsonschema.Schema{
		Type:        "string",
		Description: "URL of the A2A agent (from the agent cards listed in instructions).",
	}
	if !slices.Contains(s.Required, "agent_url") {
		s.Required = slices.Insert(s.Required, 0, "agent_url")
	}
	schema, err := s.MarshalJSON()
	if err != nil {
		panic(fmt.Errorf("failed to marshal json schema for tool %s: %w", fullName, err))
	}

	return &tool.Tool{
		Name:        fullName,
		Description: desc,
		InputSchema: schema,
		Call: func(ctx context.Context, args []byte) ([]byte, error) {
			var target struct {
				AgentURL string `json:"agent_url"`
			}
			var req Req
			if len(bytes.TrimSpace(args)) > 0 {
				if err := json.Unmarshal(args, &target); err != nil {
					return nil, fmt.Errorf("failed to unmarshal tool input: %w", err)
				}
				if err := json.Unmarshal(args, &req); err != nil {
					return nil, fmt.Errorf("failed to unmarshal tool input: %w", err)
				}
			}
			client, err := c.resolveClient(target.AgentURL)
			if err != nil {
				return nil, fmt.Errorf("tool call failed: %w", err)
			}
			output, err := fn(client, ctx, &req)
			if err != nil {
				return nil, fmt.Errorf("tool call failed: %w", err)
			}
			bs, err := json.Marshal(output, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
			if err != nil {
				return nil, fmt.Errorf("failed to marshal tool output: %w", err)
			}
			return bs, nil
		},
	}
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

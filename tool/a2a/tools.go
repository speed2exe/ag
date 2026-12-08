package a2a

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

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
		newSendTool(c, "send_message",
			"Send a message to an A2A agent (non-streaming). Creates a new task, continues an existing task when taskId is set, or returns a direct message response.",
			func(client *a2aclient.Client, ctx context.Context, req *a2acore.SendMessageRequest) (*a2acore.StreamResponse, error) {
				res, err := client.SendMessage(ctx, req)
				if err != nil {
					return nil, err
				}
				return &a2acore.StreamResponse{Event: res}, nil
			}),
		newSendTool(c, "send_streaming_message",
			"Send a message to an A2A agent using streaming and collect all streamed events until the stream completes. Automatically falls back to non-streaming if the agent does not support streaming.",
			func(client *a2aclient.Client, ctx context.Context, req *a2acore.SendMessageRequest) (*streamEventsOutput, error) {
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

func newSendTool[Out any](
	c *Clients,
	name, desc string,
	fn func(*a2aclient.Client, context.Context, *a2acore.SendMessageRequest) (*Out, error),
) *tool.Tool {
	return newTool(c, name, desc, func(client *a2aclient.Client, ctx context.Context, in *sendMessageInput) (*Out, error) {
		req, err := in.toRequest()
		if err != nil {
			return nil, err
		}
		return fn(client, ctx, req)
	})
}

type a2aInput[Req any] struct {
	AgentURL string `json:"agent_url"`
	Req      Req    `json:",embed"`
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

	return tool.NewJSONToolWithSchema(fullName, desc, s, func(ctx context.Context, in *a2aInput[Req]) (*Out, error) {
		client, err := c.resolveClient(in.AgentURL)
		if err != nil {
			return nil, err
		}
		return fn(client, ctx, &in.Req)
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

type partInput struct {
	Text      string         `json:"text,omitempty" jsonschema:"Plain text content."`
	URL       string         `json:"url,omitempty" jsonschema:"URL referencing a file or resource."`
	Raw       string         `json:"raw,omitempty" jsonschema:"Base64-encoded raw bytes content."`
	Data      any            `json:"data,omitempty" jsonschema:"Structured JSON data content."`
	Filename  string         `json:"filename,omitempty" jsonschema:"Optional filename."`
	MediaType string         `json:"mediaType,omitempty" jsonschema:"Optional MIME media type (e.g., text/plain, image/png, application/json)."`
	Metadata  map[string]any `json:"metadata,omitempty" jsonschema:"Optional extension metadata."`
}

type sendMessageInput struct {
	Text           string                     `json:"text,omitempty" jsonschema:"Plain text message content. Either text or parts must be provided."`
	Parts          []partInput                `json:"parts,omitempty" jsonschema:"Structured content parts (each setting exactly one of text, url, raw, or data)."`
	Role           a2acore.MessageRole        `json:"role,omitempty" jsonschema:"Message role: ROLE_USER (default) or ROLE_AGENT."`
	MessageID      string                     `json:"messageId,omitempty" jsonschema:"Optional unique message ID; auto-generated if omitted."`
	TaskID         a2acore.TaskID             `json:"taskId,omitempty" jsonschema:"Optional existing task ID to continue."`
	ContextID      string                     `json:"contextId,omitempty" jsonschema:"Optional context ID to group related interactions."`
	ReferenceTasks []a2acore.TaskID           `json:"referenceTaskIds,omitempty" jsonschema:"Optional list of referenced task IDs."`
	Extensions     []string                   `json:"extensions,omitempty" jsonschema:"Optional URIs of relevant protocol extensions."`
	MessageMeta    map[string]any             `json:"messageMetadata,omitempty" jsonschema:"Optional extension metadata for the message."`
	Metadata       map[string]any             `json:"metadata,omitempty" jsonschema:"Optional extension metadata for the request."`
	Tenant         string                     `json:"tenant,omitempty" jsonschema:"Optional tenant ID of the agent owner."`
	Config         *a2acore.SendMessageConfig `json:"configuration,omitempty" jsonschema:"Optional send configuration."`
}

func (in *sendMessageInput) toRequest() (*a2acore.SendMessageRequest, error) {
	role := in.Role
	switch strings.ToUpper(strings.TrimSpace(string(role))) {
	case "", "USER", string(a2acore.MessageRoleUser):
		role = a2acore.MessageRoleUser
	case "AGENT", string(a2acore.MessageRoleAgent):
		role = a2acore.MessageRoleAgent
	default:
		return nil, fmt.Errorf("invalid message role %q: expected ROLE_USER or ROLE_AGENT", role)
	}

	parts := make(a2acore.ContentParts, 0, len(in.Parts)+1)
	if in.Text != "" {
		parts = append(parts, a2acore.NewTextPart(in.Text))
	}
	for i, p := range in.Parts {
		part, err := p.toPart()
		if err != nil {
			return nil, fmt.Errorf("parts[%d]: %w", i, err)
		}
		parts = append(parts, part)
	}
	if len(parts) == 0 {
		return nil, errors.New("either text or parts must be provided")
	}

	msgID := in.MessageID
	if msgID == "" {
		msgID = a2acore.NewMessageID()
	}

	return &a2acore.SendMessageRequest{
		Tenant:   in.Tenant,
		Metadata: in.Metadata,
		Config:   in.Config,
		Message: &a2acore.Message{
			ID:             msgID,
			Role:           role,
			Parts:          parts,
			TaskID:         in.TaskID,
			ContextID:      in.ContextID,
			ReferenceTasks: in.ReferenceTasks,
			Extensions:     in.Extensions,
			Metadata:       in.MessageMeta,
		},
	}, nil
}

func (p partInput) toPart() (*a2acore.Part, error) {
	var content a2acore.PartContent
	count := 0
	set := func(c a2acore.PartContent) {
		content = c
		count++
	}
	if p.Text != "" {
		set(a2acore.Text(p.Text))
	}
	if p.URL != "" {
		set(a2acore.URL(p.URL))
	}
	if p.Raw != "" {
		raw, err := base64.StdEncoding.DecodeString(p.Raw)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(p.Raw)
		}
		if err != nil {
			return nil, fmt.Errorf("invalid base64 in raw: %w", err)
		}
		set(a2acore.Raw(raw))
	}
	if p.Data != nil {
		set(a2acore.Data{Value: p.Data})
	}
	if count != 1 {
		return nil, fmt.Errorf("part must specify exactly one of text, url, raw, or data (got %d)", count)
	}
	return &a2acore.Part{
		Content:   content,
		Filename:  p.Filename,
		MediaType: p.MediaType,
		Metadata:  p.Metadata,
	}, nil
}

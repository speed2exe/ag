package a2a

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2aclient"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/speed2exe/ag/tool"
)

const toolPrefix = "a2a_"

// Tools returns all A2A client protocol methods as tools when at least one agent is configured.
func (c *Clients) Tools() []*tool.Tool {
	if c == nil {
		return nil
	}
	return slices.Clone(c.tools)
}

var toolSchemaOpts = sync.OnceValue(func() *jsonschema.ForOptions {
	partSchema, err := jsonschema.For[partInput](nil)
	if err != nil {
		panic(fmt.Errorf("failed to generate part json schema: %w", err))
	}
	return &jsonschema.ForOptions{
		TypeSchemas: map[reflect.Type]*jsonschema.Schema{
			reflect.TypeFor[a2acore.Part](): partSchema,
		},
	}
})

func (c *Clients) buildTools() []*tool.Tool {
	return []*tool.Tool{
		newTool(c, "send_message",
			"Send a message to an A2A agent. Creates a new task, continues an existing task when taskId is set, or returns a direct message response.",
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
		newTool(c, "get_task",
			"Get the current state, status, artifacts, and optional history of a task from an A2A agent.",
			(*a2aclient.Client).GetTask),
		newTool(c, "list_tasks",
			"List tasks from an A2A agent with optional filtering (status: TASK_STATE_SUBMITTED, TASK_STATE_WORKING, TASK_STATE_COMPLETED, TASK_STATE_FAILED, TASK_STATE_CANCELED, TASK_STATE_INPUT_REQUIRED, TASK_STATE_REJECTED, TASK_STATE_AUTH_REQUIRED; statusTimestampAfter: RFC3339) and pagination.",
			(*a2aclient.Client).ListTasks),
		newTool(c, "cancel_task",
			"Request cancellation of an ongoing task on an A2A agent.",
			(*a2aclient.Client).CancelTask),
	}
}

type a2aInput struct {
	AgentURL string         `json:"agent_url"`
	Rest     jsontext.Value `json:",embed"`
}

func newTool[Req, Out any](
	c *Clients,
	name, desc string,
	fn func(*a2aclient.Client, context.Context, *Req) (*Out, error),
) *tool.Tool {
	fullName := toolPrefix + name
	s, err := jsonschema.For[Req](toolSchemaOpts())
	if err != nil {
		panic(fmt.Errorf("failed to generate json schema for tool %s: %w", fullName, err))
	}
	if s.Properties == nil {
		s.Properties = map[string]*jsonschema.Schema{}
	}
	s.Properties["agent_url"] = &jsonschema.Schema{
		Type:        "string",
		Description: "URL of the A2A agent (from the agent cards listed in instructions).",
	}
	s.Required = slices.Insert(s.Required, 0, "agent_url")

	return tool.NewJSONToolWithSchema(fullName, desc, s, func(ctx context.Context, in *a2aInput) (*Out, error) {
		client, err := c.resolveClient(in.AgentURL)
		if err != nil {
			return nil, err
		}
		var req Req
		if len(in.Rest) > 0 {
			if err := json.Unmarshal(in.Rest, &req); err != nil {
				return nil, fmt.Errorf("failed to unmarshal tool input: %w", err)
			}
		}
		return fn(client, ctx, &req)
	})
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
	Parts          []a2acore.Part             `json:"parts,omitempty" jsonschema:"Structured content parts (each setting exactly one of text, url, raw, or data)."`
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
	for i := range in.Parts {
		if in.Parts[i].Content == nil {
			return nil, fmt.Errorf("parts[%d]: empty part", i)
		}
		parts = append(parts, &in.Parts[i])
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

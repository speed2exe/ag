package a2a

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	a2acore "github.com/a2aproject/a2a-go/v2/a2a"
)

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
	agentRef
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
	var contents []a2acore.PartContent
	if p.Text != "" {
		contents = append(contents, a2acore.Text(p.Text))
	}
	if p.URL != "" {
		contents = append(contents, a2acore.URL(p.URL))
	}
	if p.Raw != "" {
		raw, err := base64.StdEncoding.DecodeString(p.Raw)
		if err != nil {
			raw, err = base64.RawStdEncoding.DecodeString(p.Raw)
		}
		if err != nil {
			return nil, fmt.Errorf("invalid base64 in raw: %w", err)
		}
		contents = append(contents, a2acore.Raw(raw))
	}
	if p.Data != nil {
		contents = append(contents, a2acore.Data{Value: p.Data})
	}
	if len(contents) != 1 {
		return nil, fmt.Errorf("part must specify exactly one of text, url, raw, or data (got %d)", len(contents))
	}
	return &a2acore.Part{
		Content:   contents[0],
		Filename:  p.Filename,
		MediaType: p.MediaType,
		Metadata:  p.Metadata,
	}, nil
}

package a2aserver

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"mime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	defaultOutputMimeType = "text/plain"
	maxInlineRawBytes     = 1 << 20   // 1 MiB max inline UTF-8 raw part
	maxRelatedTasksBytes  = 256 << 10 // 256 KiB cap across all referenced tasks
)

// preparedSendKey is the context key for the preparedSend that sendValidator
// passes on to the executor.
type preparedSendKey struct{}

// preparedSend holds the validated parts of a send request.
type preparedSend struct {
	outputMediaType string
	msgText         string
}

// sendValidator validates SendMessage / SendStreamingMessage parameters
// before a2asrv creates or mutates any stored task.
type sendValidator struct {
	a2asrv.PassthroughCallInterceptor
	outputModes []string
}

func (v sendValidator) Before(ctx context.Context, _ *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	if req == nil {
		return ctx, nil, nil
	}
	sendReq, _ := req.Payload.(*a2a.SendMessageRequest)
	if sendReq == nil {
		return ctx, nil, nil
	}
	var accepted []string
	if sendReq.Config != nil {
		accepted = sendReq.Config.AcceptedOutputModes
	}
	prepared, err := prepareSend(v.outputModes, accepted, sendReq.Message)
	if err != nil {
		return ctx, nil, err
	}
	hasRef := slices.ContainsFunc(sendReq.Message.ReferenceTasks, func(id a2a.TaskID) bool { return id != "" })
	if prepared.msgText == "" && len(sendReq.Message.Metadata) == 0 && len(sendReq.Metadata) == 0 && !hasRef {
		return ctx, nil, fmt.Errorf("message contains no usable content: %w", a2a.ErrInvalidParams)
	}
	return context.WithValue(ctx, preparedSendKey{}, prepared), nil, nil
}

func prepareSend(supportedOutputModes, acceptedOutputModes []string, msg *a2a.Message) (preparedSend, error) {
	if msg == nil {
		return preparedSend{}, fmt.Errorf("missing message: %w", a2a.ErrInvalidParams)
	}
	outputMediaType, err := negotiateOutputMode(supportedOutputModes, acceptedOutputModes)
	if err != nil {
		return preparedSend{}, err
	}
	msgText, err := formatMessageParts(msg.Parts)
	if err != nil {
		return preparedSend{}, err
	}
	return preparedSend{outputMediaType: outputMediaType, msgText: msgText}, nil
}

func parseOutputModes(outputModes []string) []string {
	parsed := make([]string, 0, len(outputModes))
	for _, m := range outputModes {
		if mt, _, err := mime.ParseMediaType(m); err == nil {
			parsed = append(parsed, mt)
		}
	}
	if len(parsed) == 0 {
		return []string{defaultOutputMimeType}
	}
	return parsed
}

func negotiateOutputMode(supported, accepted []string) (string, error) {
	if len(supported) == 0 {
		supported = []string{defaultOutputMimeType}
	}
	if len(accepted) == 0 {
		return supported[0], nil
	}

	// Validate every accepted mode and prefer the client's order when matching.
	var matched string
	for _, raw := range accepted {
		want, _, err := mime.ParseMediaType(raw)
		if err != nil {
			return "", fmt.Errorf("invalid accepted output mode %q: %w", raw, a2a.ErrInvalidParams)
		}
		if matched == "" {
			prefix, wild := strings.CutSuffix(want, "/*")
			if idx := slices.IndexFunc(supported, func(sup string) bool {
				return want == "*/*" || want == sup || (wild && strings.HasPrefix(sup, prefix+"/"))
			}); idx >= 0 {
				matched = supported[idx]
			}
		}
	}
	if matched == "" {
		return "", fmt.Errorf("none of the accepted output modes %v are supported (supported: %v): %w", accepted, supported, a2a.ErrUnsupportedContentType)
	}
	return matched, nil
}

func assemblePrompt(execCtx *a2asrv.ExecutorContext, msgText string) (string, error) {
	var sections []string

	if rel := formatRelatedTasks(execCtx.RelatedTasks); rel != "" {
		sections = append(sections, rel)
	}
	if msgText != "" {
		sections = append(sections, msgText)
	}

	sections = appendMetadataSection(sections, "Message Metadata", execCtx.Message.Metadata)
	sections = appendMetadataSection(sections, "Request Metadata", execCtx.Metadata)

	if len(sections) == 0 {
		return "", fmt.Errorf("message contains no usable content: %w", a2a.ErrInvalidParams)
	}
	return strings.Join(sections, "\n\n"), nil
}

func appendMetadataSection(sections []string, title string, metadata map[string]any) []string {
	if len(metadata) == 0 {
		return sections
	}
	if bs, err := json.Marshal(metadata, json.Deterministic(true)); err == nil {
		return append(sections, "["+title+"]\n"+string(bs))
	}
	return sections
}

func formatMessageParts(parts a2a.ContentParts) (string, error) {
	var chunks []string
	for i, p := range parts {
		if p == nil {
			continue
		}
		switch content := p.Content.(type) {
		case a2a.Text:
			if text := string(content); text != "" {
				chunks = append(chunks, text)
			}
		case a2a.Data:
			bs, err := json.Marshal(content.Value, json.Deterministic(true), jsontext.WithIndent("  "))
			if err != nil {
				return "", fmt.Errorf("parts[%d]: failed to encode data part (%w): %w", i, err, a2a.ErrInvalidParams)
			}
			chunks = append(chunks, formatAnnotatedBlock("Data", p, string(bs)))
		case a2a.URL:
			chunks = append(chunks, formatAnnotatedBlock("URL", p, string(content)))
		case a2a.Raw:
			if isTextualMediaType(p.MediaType) && len(content) <= maxInlineRawBytes && utf8.Valid(content) {
				chunks = append(chunks, formatAnnotatedBlock("File", p, string(content)))
			} else {
				chunks = append(chunks, formatAnnotatedBlock("Binary", p, fmt.Sprintf("binary payload (%d bytes)", len(content))))
			}
		default:
			return "", fmt.Errorf("parts[%d]: unsupported content type %T: %w", i, p.Content, a2a.ErrInvalidParams)
		}
	}
	return strings.Join(chunks, "\n\n"), nil
}

func formatAnnotatedBlock(kind string, p *a2a.Part, body string) string {
	var attrs []string
	if p.Filename != "" {
		attrs = append(attrs, "filename="+p.Filename)
	}
	if p.MediaType != "" {
		attrs = append(attrs, "mediaType="+p.MediaType)
	}
	if len(attrs) > 0 {
		return fmt.Sprintf("[%s (%s)]\n%s", kind, strings.Join(attrs, ", "), body)
	}
	return "[" + kind + "]\n" + body
}

func isTextualMediaType(mediaType string) bool {
	mt, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		return false
	}
	switch mt {
	case "application/json", "application/xml", "application/yaml", "application/x-yaml", "application/javascript":
		return true
	default:
		return strings.HasPrefix(mt, "text/")
	}
}

func formatRelatedTasks(tasks []*a2a.Task) string {
	var sb strings.Builder
	appendParts := func(prefix string, parts a2a.ContentParts) {
		if sb.Len() >= maxRelatedTasksBytes {
			return
		}
		if txt, err := formatMessageParts(parts); err == nil && txt != "" {
			writeCapped(&sb, prefix+txt, maxRelatedTasksBytes)
		}
	}
	for _, t := range tasks {
		if t == nil {
			continue
		}
		if sb.Len() == 0 {
			sb.WriteString("[Referenced Tasks]")
		}
		if sb.Len() >= maxRelatedTasksBytes {
			sb.WriteString("\n... (referenced tasks truncated)")
			break
		}
		writeCapped(&sb, fmt.Sprintf("\n- Task %s (context=%s, state=%s)", t.ID, t.ContextID, t.Status.State), maxRelatedTasksBytes)
		if t.Status.Message != nil {
			appendParts("\n  Status message: ", t.Status.Message.Parts)
		}
		for _, art := range t.Artifacts {
			if art == nil {
				continue
			}
			if sb.Len() >= maxRelatedTasksBytes {
				sb.WriteString("\n  ... (artifacts truncated)")
				break
			}
			appendParts(fmt.Sprintf("\n  Artifact %s (%s): ", art.ID, art.Name), art.Parts)
		}
	}
	return sb.String()
}

func writeCapped(sb *strings.Builder, s string, limit int) {
	rem := limit - sb.Len()
	if rem <= 0 {
		return
	}
	if len(s) <= rem {
		sb.WriteString(s)
		return
	}
	for rem > 0 && !utf8.RuneStart(s[rem]) {
		rem--
	}
	sb.WriteString(s[:rem])
	sb.WriteString("... (truncated)")
}

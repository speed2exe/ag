package a2aserver

import (
	"context"
	"encoding/base64"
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
	maxInlineRawBytes     = 1 << 20 // 1 MiB max inline UTF-8 raw part
	maxRawPreviewBase64   = 2048
	maxRelatedTasksBytes  = 256 << 10 // 256 KiB cap across all referenced tasks
)

type preparedSendKey struct{}

type preparedSend struct {
	outputMediaType string
	msgText         string
}

func prepareSend(supportedOutputModes, acceptedOutputModes []string, parts a2a.ContentParts) (preparedSend, error) {
	outputMediaType, err := negotiateOutputMode(supportedOutputModes, acceptedOutputModes)
	if err != nil {
		return preparedSend{}, err
	}
	msgText, err := formatMessageParts(parts)
	if err != nil {
		return preparedSend{}, err
	}
	return preparedSend{outputMediaType: outputMediaType, msgText: msgText}, nil
}

// sendValidationInterceptor validates SendMessage / SendStreamingMessage
// parameters (output modes, message parts, non-empty content) before a2asrv
// mutates any stored task, and passes the prepared result in ctx to avoid
// parsing/formatting parts twice.
type sendValidationInterceptor struct {
	a2asrv.PassthroughCallInterceptor
	outputModes []string
}

func (v *sendValidationInterceptor) Before(ctx context.Context, _ *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	if req == nil {
		return ctx, nil, nil
	}
	sendReq, ok := req.Payload.(*a2a.SendMessageRequest)
	if !ok || sendReq == nil {
		return ctx, nil, nil
	}
	if sendReq.Message == nil {
		return ctx, nil, fmt.Errorf("missing message: %w", a2a.ErrInvalidParams)
	}
	var accepted []string
	if sendReq.Config != nil {
		accepted = sendReq.Config.AcceptedOutputModes
	}
	prep, err := prepareSend(v.outputModes, accepted, sendReq.Message.Parts)
	if err != nil {
		return ctx, nil, err
	}
	hasRef := slices.ContainsFunc(sendReq.Message.ReferenceTasks, func(id a2a.TaskID) bool { return id != "" })
	if prep.msgText == "" && len(sendReq.Message.Metadata) == 0 && len(sendReq.Metadata) == 0 && !hasRef {
		return ctx, nil, fmt.Errorf("message contains no supported content: %w", a2a.ErrInvalidParams)
	}
	return context.WithValue(ctx, preparedSendKey{}, prep), nil, nil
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
			for _, sup := range supported {
				if mediaTypeMatches(want, sup) {
					matched = sup
					break
				}
			}
		}
	}
	if matched == "" {
		return "", fmt.Errorf("none of the accepted output modes %v are supported (supported: %v): %w", accepted, supported, a2a.ErrUnsupportedContentType)
	}
	return matched, nil
}

func mediaTypeMatches(pattern, candidate string) bool {
	if pattern == "*/*" || pattern == candidate {
		return true
	}
	if prefix, ok := strings.CutSuffix(pattern, "/*"); ok {
		return strings.HasPrefix(candidate, prefix+"/")
	}
	return false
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
			chunks = append(chunks, formatAnnotatedBlock("Data", p.Filename, p.MediaType, string(bs)))
		case a2a.URL:
			chunks = append(chunks, formatAnnotatedBlock("URL", p.Filename, p.MediaType, string(content)))
		case a2a.Raw:
			chunks = append(chunks, formatRawPart(p.Filename, p.MediaType, []byte(content)))
		default:
			return "", fmt.Errorf("parts[%d]: unsupported content type %T: %w", i, p.Content, a2a.ErrInvalidParams)
		}
	}
	return strings.Join(chunks, "\n\n"), nil
}

func formatAnnotatedBlock(kind, filename, mediaType, body string) string {
	var attrs []string
	if filename != "" {
		attrs = append(attrs, "filename="+filename)
	}
	if mediaType != "" {
		attrs = append(attrs, "mediaType="+mediaType)
	}
	if len(attrs) > 0 {
		return fmt.Sprintf("[%s (%s)]\n%s", kind, strings.Join(attrs, ", "), body)
	}
	return "[" + kind + "]\n" + body
}

func formatRawPart(filename, mediaType string, raw []byte) string {
	if isTextualMediaType(mediaType) && len(raw) <= maxInlineRawBytes && utf8.Valid(raw) {
		return formatAnnotatedBlock("File", filename, mediaType, string(raw))
	}
	const maxPreviewRawBytes = (maxRawPreviewBase64 / 4) * 3
	preview := raw
	truncated := len(raw) > maxPreviewRawBytes
	if truncated {
		preview = raw[:maxPreviewRawBytes]
	}
	encoded := base64.StdEncoding.EncodeToString(preview)
	if truncated {
		encoded += "...(truncated)"
	}
	summary := fmt.Sprintf("binary payload (%d bytes, base64): %s", len(raw), encoded)
	return formatAnnotatedBlock("Binary", filename, mediaType, summary)
}

func isTextualMediaType(mediaType string) bool {
	mt, _, err := mime.ParseMediaType(mediaType)
	if err != nil {
		return false
	}
	if strings.HasPrefix(mt, "text/") {
		return true
	}
	switch mt {
	case "application/json", "application/xml", "application/yaml", "application/x-yaml", "application/javascript":
		return true
	}
	return false
}

func formatRelatedTasks(tasks []*a2a.Task) string {
	var sb strings.Builder
	sb.WriteString("[Referenced Tasks]")
	wrote := false
	for _, t := range tasks {
		if t == nil {
			continue
		}
		if sb.Len() >= maxRelatedTasksBytes {
			sb.WriteString("\n... (referenced tasks truncated)")
			break
		}
		wrote = true
		fmt.Fprintf(&sb, "\n- Task %s (context=%s, state=%s)", t.ID, t.ContextID, t.Status.State)
		if t.Status.Message != nil {
			if txt, err := formatMessageParts(t.Status.Message.Parts); err == nil && txt != "" {
				writeCapped(&sb, "\n  Status message: "+txt, maxRelatedTasksBytes)
			}
		}
		for _, art := range t.Artifacts {
			if art == nil {
				continue
			}
			if sb.Len() >= maxRelatedTasksBytes {
				sb.WriteString("\n  ... (artifacts truncated)")
				break
			}
			if txt, err := formatMessageParts(art.Parts); err == nil && txt != "" {
				writeCapped(&sb, fmt.Sprintf("\n  Artifact %s (%s): %s", art.ID, art.Name, txt), maxRelatedTasksBytes)
			}
		}
	}
	if !wrote {
		return ""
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

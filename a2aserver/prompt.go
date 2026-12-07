package a2aserver

import (
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"mime"
	"strings"
	"unicode/utf8"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

const (
	maxInlineRawBytes   = 1 << 20 // 1 MiB max inline UTF-8 raw part
	maxRawPreviewBase64 = 2048
)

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

	parsedAccepted := make([]string, 0, len(accepted))
	for _, raw := range accepted {
		mt, _, err := mime.ParseMediaType(raw)
		if err != nil {
			return "", fmt.Errorf("invalid accepted output mode %q: %w", raw, a2a.ErrInvalidParams)
		}
		parsedAccepted = append(parsedAccepted, mt)
	}

	// Prefer the client's order when matching against our supported modes.
	for _, want := range parsedAccepted {
		for _, sup := range supported {
			if mediaTypeMatches(want, sup) {
				return sup, nil
			}
		}
	}
	return "", fmt.Errorf("none of the accepted output modes %v are supported (supported: %v): %w", accepted, supported, a2a.ErrUnsupportedContentType)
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

func formatPrompt(execCtx *a2asrv.ExecutorContext) (string, error) {
	msgText, err := formatMessageParts(execCtx.Message.Parts)
	if err != nil {
		return "", err
	}
	return assemblePrompt(execCtx, msgText)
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
	header := "[" + kind + "]"
	if len(attrs) > 0 {
		header = fmt.Sprintf("[%s (%s)]", kind, strings.Join(attrs, ", "))
	}
	return header + "\n" + body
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
	if mediaType == "" {
		return false
	}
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

const (
	maxReferenceTasks    = 16
	maxRelatedTasksBytes = 256 << 10 // 256 KiB cap across all referenced tasks
)

func formatRelatedTasks(tasks []*a2a.Task) string {
	if len(tasks) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("[Referenced Tasks]")
	seen := make(map[a2a.TaskID]bool, len(tasks))
	count := 0
	for _, t := range tasks {
		if t == nil || (t.ID != "" && seen[t.ID]) {
			continue
		}
		if t.ID != "" {
			seen[t.ID] = true
		}
		if count >= maxReferenceTasks || sb.Len() >= maxRelatedTasksBytes {
			sb.WriteString("\n... (referenced tasks truncated)")
			break
		}
		count++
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
	if count == 0 {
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

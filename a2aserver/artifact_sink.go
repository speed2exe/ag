package a2aserver

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
)

// artifactSink coalesces streamed text chunks to avoid per-token disk fsync
// amplification and keeps final chunk lookahead so LastChunk=true is set
// cleanly, or collects the final step's text for a single JSON artifact.
type artifactSink struct {
	execCtx         *a2asrv.ExecutorContext
	outputMediaType string
	yield           func(a2a.Event, error) bool

	fullText     strings.Builder
	fallbackText string
	pendingBuf   strings.Builder
	lastFlush    time.Time
	artifactID   a2a.ArtifactID
	err          error
}

func (a *artifactSink) isJSON() bool {
	return a.outputMediaType == jsonOutputMimeType
}

func (a *artifactSink) heartbeat() bool {
	return a.yield(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateWorking, nil), nil)
}

func (a *artifactSink) onToolCalls() {
	// In JSON mode, discard intermediate preamble text before tool calls so it
	// does not corrupt the final step's JSON payload.
	if a.isJSON() && a.fullText.Len() > 0 {
		if text := a.fullText.String(); strings.TrimSpace(text) != "" {
			a.fallbackText = text
		}
		a.fullText.Reset()
	}
}

func (a *artifactSink) writeText(chunk string, allowFlush bool) bool {
	if chunk == "" {
		return true
	}
	if a.isJSON() {
		if a.fullText.Len()+len(chunk) > maxJSONBufferBytes {
			a.err = fmt.Errorf("JSON response exceeded maximum size (%d bytes)", maxJSONBufferBytes)
			return false
		}
		a.fullText.WriteString(chunk)
		return true
	}
	if a.pendingBuf.Len() == 0 {
		a.lastFlush = time.Now()
	} else if allowFlush && (a.pendingBuf.Len()+len(chunk) >= artifactFlushBytes || time.Since(a.lastFlush) >= artifactFlushInterval) {
		flushed := a.pendingBuf.String()
		a.pendingBuf.Reset()
		a.lastFlush = time.Now()
		if !a.emitTextChunk(flushed, false) {
			return false
		}
	}
	a.pendingBuf.WriteString(chunk)
	return true
}

func (a *artifactSink) finish(failed bool) bool {
	if a.isJSON() {
		if failed || (a.fullText.Len() == 0 && a.fallbackText == "") {
			return true
		}
		return a.emitJSON()
	}
	if a.pendingBuf.Len() == 0 {
		return true
	}
	chunk := a.pendingBuf.String()
	a.pendingBuf.Reset()
	return a.emitTextChunk(chunk, true)
}

func (a *artifactSink) emitTextChunk(chunk string, last bool) bool {
	part := &a2a.Part{
		Content:   a2a.Text(chunk),
		MediaType: a.outputMediaType,
	}
	return a.emitArtifactPart(part, last)
}

func (a *artifactSink) emitJSON() bool {
	text := a.fullText.String()
	if strings.TrimSpace(text) == "" {
		text = a.fallbackText
	}
	var payload any
	if trimmed := strings.TrimSpace(text); trimmed == "" || json.Unmarshal([]byte(trimmed), &payload) != nil {
		payload = map[string]any{"text": text}
	}
	part := &a2a.Part{
		Content:   a2a.Data{Value: payload},
		MediaType: jsonOutputMimeType,
	}
	return a.emitArtifactPart(part, true)
}

func (a *artifactSink) emitArtifactPart(part *a2a.Part, last bool) bool {
	var ev *a2a.TaskArtifactUpdateEvent
	if a.artifactID == "" {
		ev = a2a.NewArtifactEvent(a.execCtx, part)
		ev.Artifact.Name = defaultArtifactName
		a.artifactID = ev.Artifact.ID
	} else {
		ev = a2a.NewArtifactUpdateEvent(a.execCtx, a.artifactID, part)
	}
	ev.LastChunk = last
	return a.yield(ev, nil)
}

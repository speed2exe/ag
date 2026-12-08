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

	buf          strings.Builder
	fallbackText string
	lastFlush    time.Time
	artifactID   a2a.ArtifactID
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
	if a.isJSON() && a.buf.Len() > 0 {
		if text := a.buf.String(); strings.TrimSpace(text) != "" {
			a.fallbackText = text
		}
		a.buf.Reset()
	}
}

func (a *artifactSink) writeText(chunk string) (bool, error) {
	if chunk == "" {
		return true, nil
	}
	if a.isJSON() {
		if a.buf.Len()+len(chunk) > maxJSONBufferBytes {
			return false, fmt.Errorf("JSON response exceeded maximum size (%d bytes)", maxJSONBufferBytes)
		}
		a.buf.WriteString(chunk)
		return true, nil
	}
	if a.buf.Len() == 0 {
		a.lastFlush = time.Now()
	} else if a.buf.Len()+len(chunk) >= artifactFlushBytes || time.Since(a.lastFlush) >= artifactFlushInterval {
		flushed := a.buf.String()
		a.buf.Reset()
		a.lastFlush = time.Now()
		if !a.emitTextChunk(flushed, false) {
			return false, nil
		}
	}
	a.buf.WriteString(chunk)
	return true, nil
}

func (a *artifactSink) finish(failed bool) bool {
	if a.isJSON() {
		if failed || (a.buf.Len() == 0 && a.fallbackText == "") {
			return true
		}
		return a.emitJSON()
	}
	if a.buf.Len() == 0 {
		return true
	}
	chunk := a.buf.String()
	a.buf.Reset()
	return a.emitTextChunk(chunk, true)
}

func (a *artifactSink) emitTextChunk(chunk string, last bool) bool {
	return a.emitArtifactPart(&a2a.Part{
		Content:   a2a.Text(chunk),
		MediaType: a.outputMediaType,
	}, last)
}

func (a *artifactSink) emitJSON() bool {
	text := a.buf.String()
	if strings.TrimSpace(text) == "" {
		text = a.fallbackText
	}
	var payload any
	if json.Unmarshal([]byte(text), &payload) != nil {
		payload = map[string]any{"text": text}
	}
	return a.emitArtifactPart(&a2a.Part{
		Content:   a2a.Data{Value: payload},
		MediaType: jsonOutputMimeType,
	}, true)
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

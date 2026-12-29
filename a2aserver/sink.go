package a2aserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

const (
	defaultArtifactName   = "response"
	jsonOutputMimeType    = "application/json"
	maxJSONBufferBytes    = 16 << 20 // 16 MiB
	genericFailureMessage = "agent execution failed"
)

var errJSONResponseTooLarge = fmt.Errorf("JSON response exceeded maximum size (%d bytes)", maxJSONBufferBytes)

// artifactSink bridges streaming models.Event output to A2A status and artifact
// events: it streams text chunks with 1-chunk lookahead so LastChunk=true is
// set cleanly on the final chunk, or collects the final step's text for a
// single JSON artifact.
type artifactSink struct {
	runCtx          context.Context
	cancelStream    context.CancelFunc
	execCtx         *a2asrv.ExecutorContext
	outputMediaType string
	inputReq        *requestInputInput
	yield           func(a2a.Event, error) bool

	pending      string
	buf          strings.Builder
	fallbackText string
	artifactID   a2a.ArtifactID
	err          error
	stopped      bool
}

func (a *artifactSink) recordInputRequest(req *requestInputInput) {
	if a.inputReq == nil {
		a.inputReq = req
	}
}

func (a *artifactSink) stopStream() {
	if a.cancelStream != nil {
		a.cancelStream()
	}
}

func (a *artifactSink) emit(ev a2a.Event) bool {
	if !a.stopped && a.yield(ev, nil) {
		return true
	}
	a.stopped = true
	a.stopStream()
	return false
}

func (a *artifactSink) emitFinal(ev a2a.Event) {
	if a.stopped {
		return
	}
	a.stopped = true
	a.yield(ev, nil)
}

func (a *artifactSink) handle(rawEv models.Event) {
	if a.stopped || a.err != nil || (a.runCtx != nil && a.runCtx.Err() != nil) {
		return
	}
	switch ev := rawEv.(type) {
	case *models.Log:
		if !ev.Warn {
			a.emit(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateWorking, nil))
		}
	case *models.OutputText:
		a.addText(ev.Text)
	case *models.ToolCalls:
		if a.inputReq != nil {
			// Stop the agent loop after recording the tool batch so no extra LLM turn
			// runs before transitioning to input-required (relies on app's emit checking
			// ctx.Err() before invoking this callback).
			a.stopStream()
			return
		}
		// In JSON mode, discard intermediate preamble text before tool calls so it
		// does not corrupt the final step's JSON payload.
		if a.outputMediaType == jsonOutputMimeType && a.buf.Len() > 0 {
			if text := a.buf.String(); strings.TrimSpace(text) != "" {
				a.fallbackText = text
			}
			a.buf.Reset()
		}
		// Emit a lightweight working heartbeat (nil message avoids polluting
		// task.History) to keep long tool loops alive under inactivity timeouts.
		a.emit(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateWorking, nil))
	case *models.OutputErr:
		a.err = errors.New(ev.Err)
		a.stopStream()
	}
}

func (a *artifactSink) addText(text string) {
	if text == "" || a.inputReq != nil {
		return
	}
	if a.outputMediaType == jsonOutputMimeType {
		if a.buf.Len()+len(text) > maxJSONBufferBytes {
			a.err = errJSONResponseTooLarge
			a.stopStream()
			return
		}
		a.buf.WriteString(text)
		return
	}
	if a.pending == "" || a.emitArtifactPart(a2a.Text(a.pending), false) {
		a.pending = text
	}
}

func (a *artifactSink) conclude() {
	if a.err != nil {
		slog.Error("a2aserver: task execution failed", "taskID", a.execCtx.TaskID, "err", a.err)
		clientMsg := genericFailureMessage
		if errors.Is(a.err, errJSONResponseTooLarge) {
			clientMsg = a.err.Error()
		}
		if a.closeStartedArtifact() {
			errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, a.execCtx, a2a.NewTextPart(clientMsg))
			a.emitFinal(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateFailed, errMsg))
		}
		return
	}
	if a.inputReq != nil {
		if a.closeStartedArtifact() {
			a.emitFinal(buildInputRequiredEvent(a.execCtx, a.outputMediaType, a.inputReq))
		}
		return
	}
	if a.flush() {
		a.emitFinal(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateCompleted, nil))
	}
}

// interrupt ends the stream of a run whose runCtx was cancelled. The task is
// only marked canceled on server shutdown: Cancel does so itself, and nothing
// can be sent once the request's own ctx is done.
func (a *artifactSink) interrupt(ctx context.Context, taskSubmitted bool) {
	if a.stopped {
		return
	}
	if !errors.Is(context.Cause(a.runCtx), errServerShuttingDown) {
		if ctx.Err() == nil {
			a.closeStartedArtifact()
		}
		return
	}
	if !taskSubmitted {
		a.yield(nil, errServerShuttingDown)
		return
	}
	if a.closeStartedArtifact() {
		a.emitFinal(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateCanceled, nil))
	}
}

// closeStartedArtifact finalizes an already-started streaming artifact with
// LastChunk=true without creating a new artifact when nothing was streamed yet.
func (a *artifactSink) closeStartedArtifact() bool {
	if a.artifactID == "" {
		return true
	}
	return a.flushPendingText()
}

func (a *artifactSink) flush() bool {
	if a.outputMediaType == jsonOutputMimeType {
		text := a.buf.String()
		if strings.TrimSpace(text) == "" {
			text = a.fallbackText
		}
		if text == "" {
			return true
		}
		var payload any
		if json.Unmarshal([]byte(text), &payload) != nil {
			payload = map[string]any{"text": text}
		}
		return a.emitArtifactPart(a2a.Data{Value: payload}, true)
	}
	return a.flushPendingText()
}

func (a *artifactSink) flushPendingText() bool {
	if a.pending == "" {
		return true
	}
	chunk := a.pending
	a.pending = ""
	return a.emitArtifactPart(a2a.Text(chunk), true)
}

func (a *artifactSink) emitArtifactPart(content a2a.PartContent, last bool) bool {
	part := &a2a.Part{Content: content, MediaType: a.outputMediaType}
	var ev *a2a.TaskArtifactUpdateEvent
	if a.artifactID == "" {
		ev = a2a.NewArtifactEvent(a.execCtx, part)
		ev.Artifact.Name = defaultArtifactName
		a.artifactID = ev.Artifact.ID
	} else {
		ev = a2a.NewArtifactUpdateEvent(a.execCtx, a.artifactID, part)
	}
	ev.LastChunk = last
	return a.emit(ev)
}

const requestInputToolName = "a2a_request_input"

type requestInputInput struct {
	Prompt   string         `json:"prompt" jsonschema:"Clear question or instructions describing the additional input needed from the caller."`
	Metadata map[string]any `json:"metadata,omitempty" jsonschema:"Optional structured metadata to include with the input-required status update."`
}

type inputRequestKey struct{}

// requestInputTool returns the built-in A2A server tool that lets the agent
// explicitly transition the active A2A task into TASK_STATE_INPUT_REQUIRED
// when additional user input or clarification is needed to continue.
func requestInputTool() *tool.Tool {
	type output struct {
		Message string `json:"message"`
	}
	return tool.NewJSONTool(
		requestInputToolName,
		"Request follow-up input from the A2A client and immediately pause the current task in TASK_STATE_INPUT_REQUIRED state. "+
			"Use this when you cannot complete the request without clarification, confirmation, or missing information from the caller.",
		func(ctx context.Context, in *requestInputInput) (*output, error) {
			prompt := strings.TrimSpace(in.Prompt)
			if prompt == "" {
				return nil, errors.New("prompt is required")
			}
			record, _ := ctx.Value(inputRequestKey{}).(func(*requestInputInput))
			if record == nil {
				return nil, errors.New("not running inside an A2A task execution")
			}
			record(&requestInputInput{Prompt: prompt, Metadata: in.Metadata})
			return &output{
				Message: "Input request recorded; pausing task in input-required state.",
			}, nil
		},
	)
}

func buildInputRequiredEvent(
	execCtx *a2asrv.ExecutorContext,
	outputMediaType string,
	req *requestInputInput,
) *a2a.TaskStatusUpdateEvent {
	var content a2a.PartContent = a2a.Text(req.Prompt)
	if outputMediaType == jsonOutputMimeType {
		payload := map[string]any{"prompt": req.Prompt}
		if len(req.Metadata) > 0 {
			payload["metadata"] = maps.Clone(req.Metadata)
		}
		content = a2a.Data{Value: payload}
	}
	statusPart := &a2a.Part{Content: content, MediaType: outputMediaType}
	msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, statusPart)
	statusEv := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, msg)
	if len(req.Metadata) > 0 {
		msg.Metadata = maps.Clone(req.Metadata)
		statusEv.Metadata = maps.Clone(req.Metadata)
	}
	return statusEv
}

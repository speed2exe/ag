package a2aserver

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/state"
	"github.com/speed2exe/ag/tool"
)

const (
	defaultArtifactName   = "response"
	defaultOutputMimeType = "text/plain"
	jsonOutputMimeType    = "application/json"
)

// AgentExecutor adapts the ag agentic loop (core.GenerateStream) to the
// a2asrv.AgentExecutor interface.
type AgentExecutor struct {
	runtime      *app.Runtime
	toolsByName  map[string]*tool.Tool
	tools        []*tool.Tool
	instructions []string
	outputModes  []string
	contextMap   *ContextMapStore

	mu     sync.Mutex
	active map[a2a.TaskID]*context.CancelFunc
}

var _ a2asrv.AgentExecutor = (*AgentExecutor)(nil)

func executorTools(rt *app.Runtime) (map[string]*tool.Tool, []*tool.Tool) {
	toolsByName := make(map[string]*tool.Tool, len(rt.ToolsByName)+1)
	maps.Copy(toolsByName, rt.ToolsByName)
	if _, exists := toolsByName[consts.A2ARequestInputToolName]; !exists {
		toolsByName[consts.A2ARequestInputToolName] = RequestInputTool()
	}
	return toolsByName, tool.SortedListFromMap(toolsByName)
}

// NewAgentExecutor constructs an AgentExecutor backed by rt and contextMap.
func NewAgentExecutor(rt *app.Runtime, contextMap *ContextMapStore, outputModes []string) *AgentExecutor {
	toolsByName, tools := executorTools(rt)
	return &AgentExecutor{
		runtime:      rt,
		toolsByName:  toolsByName,
		tools:        tools,
		instructions: append(slices.Clone(rt.Instructions), a2aSystemInstruction),
		outputModes:  parseOutputModes(outputModes),
		contextMap:   contextMap,
		active:       make(map[a2a.TaskID]*context.CancelFunc),
	}
}

// Tools returns the sorted tool list exposed to the LLM (including a2a_request_input).
func (e *AgentExecutor) Tools() []*tool.Tool {
	return e.tools
}

// Execute runs one agent turn for execCtx and emits A2A lifecycle, artifact,
// and status update events.
func (e *AgentExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.Message == nil {
			yield(nil, fmt.Errorf("missing message: %w", a2a.ErrInvalidParams))
			return
		}
		outputMediaType, err := e.negotiateOutputMode(execCtx.AcceptedOutputModes)
		if err != nil {
			yield(nil, err)
			return
		}
		prompt, err := formatPrompt(execCtx)
		if err != nil {
			yield(nil, err)
			return
		}
		e.executeTurn(ctx, execCtx, outputMediaType, prompt, yield)
	}
}

func (e *AgentExecutor) executeTurn(
	ctx context.Context,
	execCtx *a2asrv.ExecutorContext,
	outputMediaType string,
	prompt string,
	yield func(a2a.Event, error) bool,
) {
	runCtx, cancel := context.WithCancel(ctx)
	run := new(cancel)
	e.registerRun(execCtx.TaskID, run)
	defer func() {
		cancel()
		e.unregisterRun(execCtx.TaskID, run)
	}()

	if execCtx.StoredTask == nil {
		submitted := a2a.NewSubmittedTask(execCtx, execCtx.Message)
		submitted.Status.Timestamp = new(time.Now().UTC().Truncate(time.Millisecond))
		if !yield(submitted, nil) {
			return
		}
	}

	if runCtx.Err() != nil {
		return
	}
	if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
		return
	}

	unlock, err := e.contextMap.LockContext(runCtx, execCtx.ContextID)
	if err != nil {
		return
	}
	defer unlock()
	if runCtx.Err() != nil {
		return
	}

	// Isolate Printer and State per execution so concurrent tasks never race
	// on indentation or mutate shared tool/skill maps.
	execPrinter := printer.New(runCtx, io.Discard)
	defer execPrinter.Flush()

	execState := e.runtime.NewState(execPrinter)
	execState.ToolsByName = e.toolsByName
	inputReq := &inputRequest{}
	genCtx := withInputRequest(state.WithState(runCtx, execState), inputReq)

	prevAgCtxID := e.contextMap.Get(execCtx.ContextID)
	nextAgCtxID, eventStream := core.GenerateStream(
		genCtx,
		e.runtime.Model,
		e.tools,
		e.instructions,
		prevAgCtxID,
		prompt,
	)

	sink := &artifactSink{
		execCtx:         execCtx,
		outputMediaType: outputMediaType,
		streamText:      outputMediaType != jsonOutputMimeType,
		yield:           yield,
	}

	lastErr, stopped := consumeEventStream(runCtx, cancel, eventStream, sink)
	if stopped || runCtx.Err() != nil {
		return
	}

	if lastErr != "" {
		if sink.streamText && !sink.flushFinal() {
			return
		}
		errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(lastErr))
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, errMsg), nil)
		return
	}

	if err := e.contextMap.Set(execCtx.ContextID, nextAgCtxID); err != nil {
		log.Warnf("a2aserver: failed to persist context mapping %s -> %s: %v", execCtx.ContextID, nextAgCtxID, err)
	}

	if !sink.flushFinal() {
		return
	}

	if requested, inputPrompt, inputMeta := inputReq.get(); requested {
		yield(buildInputRequiredEvent(execCtx, outputMediaType, inputPrompt, inputMeta), nil)
		return
	}

	yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
}

func consumeEventStream(
	runCtx context.Context,
	cancel context.CancelFunc,
	eventStream <-chan models.Event,
	sink *artifactSink,
) (lastErr string, stopped bool) {
	defer func() {
		if !stopped {
			return
		}
		cancel()
		// Drain synchronously so core.GenerateStream finishes persisting and
		// exits before the per-context lock is released.
		for range eventStream {
		}
	}()

	var inSummary bool
	for rawEv := range eventStream {
		if runCtx.Err() != nil {
			return "", true
		}
		switch ev := rawEv.(type) {
		case *models.Log:
			switch ev.Kind {
			case models.LogSummaryStart:
				inSummary = true
			case models.LogSummaryEnd:
				inSummary = false
			}
		case *models.OutputText:
			if inSummary || ev.Text == "" {
				continue
			}
			if !sink.writeText(ev.Text) {
				return "", true
			}
		case *models.ToolCalls:
			inSummary = false
			// Emit a lightweight working heartbeat (nil message avoids polluting
			// task.History) to keep long tool loops alive under inactivity timeouts.
			if !sink.yield(a2a.NewStatusUpdateEvent(sink.execCtx, a2a.TaskStateWorking, nil), nil) {
				return "", true
			}
		case *models.OutputErr:
			lastErr = ev.Err
		}
	}
	return lastErr, false
}

// artifactSink buffers one chunk of lookahead so the final streamed chunk can
// be marked LastChunk=true, or collects full text for a single JSON artifact.
type artifactSink struct {
	execCtx         *a2asrv.ExecutorContext
	outputMediaType string
	streamText      bool
	yield           func(a2a.Event, error) bool

	fullText     strings.Builder
	pendingChunk string
	artifactID   a2a.ArtifactID
}

func (a *artifactSink) writeText(chunk string) bool {
	if !a.streamText {
		a.fullText.WriteString(chunk)
		return true
	}
	if a.pendingChunk != "" {
		if !a.emitTextChunk(a.pendingChunk, false) {
			return false
		}
	}
	a.pendingChunk = chunk
	return true
}

func (a *artifactSink) flushFinal() bool {
	if a.streamText {
		if a.pendingChunk == "" {
			return true
		}
		chunk := a.pendingChunk
		a.pendingChunk = ""
		return a.emitTextChunk(chunk, true)
	}
	if a.fullText.Len() == 0 {
		return true
	}
	return a.emitJSON()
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

func buildInputRequiredEvent(
	execCtx *a2asrv.ExecutorContext,
	outputMediaType string,
	inputPrompt string,
	inputMeta map[string]any,
) *a2a.TaskStatusUpdateEvent {
	statusPart := &a2a.Part{
		Content:   a2a.Text(inputPrompt),
		MediaType: defaultOutputMimeType,
	}
	if outputMediaType == jsonOutputMimeType {
		payload := map[string]any{"prompt": inputPrompt}
		if len(inputMeta) > 0 {
			payload["metadata"] = maps.Clone(inputMeta)
		}
		statusPart = &a2a.Part{
			Content:   a2a.Data{Value: payload},
			MediaType: jsonOutputMimeType,
		}
	}
	msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, statusPart)
	if len(inputMeta) > 0 {
		msg.Metadata = maps.Clone(inputMeta)
	}
	statusEv := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, msg)
	if len(inputMeta) > 0 {
		statusEv.Metadata = maps.Clone(inputMeta)
	}
	return statusEv
}

// Cancel stops any active execution for execCtx.TaskID and emits TaskStateCanceled.
func (e *AgentExecutor) Cancel(_ context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.StoredTask == nil {
			yield(nil, a2a.ErrTaskNotFound)
			return
		}
		e.cancelRun(execCtx.TaskID)
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func (e *AgentExecutor) registerRun(taskID a2a.TaskID, run *context.CancelFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.active[taskID] = run
}

func (e *AgentExecutor) unregisterRun(taskID a2a.TaskID, run *context.CancelFunc) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active[taskID] == run {
		delete(e.active, taskID)
	}
}

func (e *AgentExecutor) cancelRun(taskID a2a.TaskID) {
	e.mu.Lock()
	run := e.active[taskID]
	e.mu.Unlock()
	if run != nil {
		(*run)()
	}
}

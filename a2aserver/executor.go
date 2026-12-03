package a2aserver

import (
	"context"
	"fmt"
	"io"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
// a2asrv.AgentExecutor and a2asrv.AgentExecutionCleaner interfaces.
type AgentExecutor struct {
	runtime      *app.Runtime
	toolsByName  map[string]*tool.Tool
	tools        []*tool.Tool
	instructions []string
	outputModes  []string
	contextMap   *ContextMapStore

	mu     sync.Mutex
	active map[a2a.TaskID]*activeRun
}

type activeRun struct {
	cancel   context.CancelFunc
	canceled atomic.Bool
}

var (
	_ a2asrv.AgentExecutor         = (*AgentExecutor)(nil)
	_ a2asrv.AgentExecutionCleaner = (*AgentExecutor)(nil)
)

// NewAgentExecutor constructs an AgentExecutor backed by rt and contextMap.
func NewAgentExecutor(rt *app.Runtime, contextMap *ContextMapStore, outputModes []string) *AgentExecutor {
	toolsByName := make(map[string]*tool.Tool, len(rt.ToolsByName)+1)
	maps.Copy(toolsByName, rt.ToolsByName)
	if _, exists := toolsByName[consts.A2ARequestInputToolName]; !exists {
		toolsByName[consts.A2ARequestInputToolName] = RequestInputTool()
	}

	return &AgentExecutor{
		runtime:      rt,
		toolsByName:  toolsByName,
		tools:        tool.SortedListFromMap(toolsByName),
		instructions: append(slices.Clone(rt.Instructions), a2aSystemInstruction),
		outputModes:  parseOutputModes(outputModes),
		contextMap:   contextMap,
		active:       make(map[a2a.TaskID]*activeRun),
	}
}

// SetOutputModes replaces the negotiated output MIME types (used to align the
// executor with final AgentCard overrides before serving requests).
func (e *AgentExecutor) SetOutputModes(outputModes []string) {
	e.outputModes = parseOutputModes(outputModes)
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
	run := &activeRun{cancel: cancel}
	e.registerRun(execCtx.TaskID, run)
	defer func() {
		cancel()
		e.unregisterRun(execCtx.TaskID, run)
	}()

	if execCtx.StoredTask == nil {
		submitted := a2a.NewSubmittedTask(execCtx, execCtx.Message)
		now := time.Now().UTC().Truncate(time.Millisecond)
		submitted.Status.Timestamp = &now
		if !yield(submitted, nil) {
			return
		}
	}

	if run.canceled.Load() || runCtx.Err() != nil {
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
	if run.canceled.Load() || runCtx.Err() != nil {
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

	lastErr, stopped := e.consumeEventStream(eventStream, execCtx, run, cancel, sink, yield)
	if stopped || run.canceled.Load() || runCtx.Err() != nil {
		return
	}

	if err := e.contextMap.Set(execCtx.ContextID, nextAgCtxID); err != nil {
		log.Warnf("a2aserver: failed to persist context mapping %s -> %s: %v", execCtx.ContextID, nextAgCtxID, err)
	}

	if lastErr != "" {
		if sink.streamText && !sink.flushFinal() {
			return
		}
		errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(lastErr))
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, errMsg), nil)
		return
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

func (e *AgentExecutor) consumeEventStream(
	eventStream <-chan models.Event,
	execCtx *a2asrv.ExecutorContext,
	run *activeRun,
	cancel context.CancelFunc,
	sink *artifactSink,
	yield func(a2a.Event, error) bool,
) (lastErr string, stopped bool) {
	drainRemaining := func() {
		cancel()
		// Drain synchronously so core.GenerateStream finishes persisting and
		// exits before the per-context lock is released.
		for range eventStream {
		}
	}

	var inSummary bool
	for rawEv := range eventStream {
		if run.canceled.Load() {
			drainRemaining()
			return "", true
		}
		switch ev := rawEv.(type) {
		case *models.Log:
			inSummary = !strings.HasPrefix(ev.Text, "Finished")
		case *models.Compacted:
			inSummary = false
		case *models.OutputText:
			if inSummary || ev.Text == "" {
				continue
			}
			if !sink.writeText(ev.Text) {
				drainRemaining()
				return "", true
			}
		case *models.ToolCalls:
			inSummary = false
			// Emit a lightweight working heartbeat (nil message avoids polluting
			// task.History) to keep long tool loops alive under inactivity timeouts.
			if !yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
				drainRemaining()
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
	return emitJSONArtifact(a.execCtx, a.fullText.String(), a.yield)
}

func (a *artifactSink) emitTextChunk(chunk string, last bool) bool {
	part := &a2a.Part{
		Content:   a2a.Text(chunk),
		MediaType: a.outputMediaType,
	}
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
			payload["metadata"] = inputMeta
		}
		statusPart = &a2a.Part{
			Content:   a2a.Data{Value: payload},
			MediaType: jsonOutputMimeType,
		}
	}
	msg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, statusPart)
	if len(inputMeta) > 0 {
		msg.Metadata = inputMeta
	}
	statusEv := a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateInputRequired, msg)
	if len(inputMeta) > 0 {
		statusEv.Metadata = inputMeta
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

// Cleanup implements a2asrv.AgentExecutionCleaner.
func (e *AgentExecutor) Cleanup(_ context.Context, execCtx *a2asrv.ExecutorContext, _ a2a.SendMessageResult, _ error) {
	e.cancelRun(execCtx.TaskID)
}

func (e *AgentExecutor) registerRun(taskID a2a.TaskID, run *activeRun) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.active[taskID] = run
}

func (e *AgentExecutor) unregisterRun(taskID a2a.TaskID, run *activeRun) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if cur, ok := e.active[taskID]; ok && cur == run {
		delete(e.active, taskID)
	}
}

func (e *AgentExecutor) cancelRun(taskID a2a.TaskID) {
	e.mu.Lock()
	run := e.active[taskID]
	e.mu.Unlock()
	if run != nil {
		run.canceled.Store(true)
		run.cancel()
	}
}

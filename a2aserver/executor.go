package a2aserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/app"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
)

const (
	defaultArtifactName   = "response"
	jsonOutputMimeType    = "application/json"
	maxJSONBufferBytes    = 16 << 20 // 16 MiB
	genericFailureMessage = "agent execution failed"
	a2aSessionPrefix      = "a2a:"
)

const a2aSystemInstruction = `You are serving requests over the A2A (Agent2Agent) protocol.
- Provide clear, self-contained responses to the caller's request.
- If you need clarification, confirmation, or missing information from the caller before you can complete the task, call the ` + requestInputToolName + ` tool with the exact question to pause the task in input-required state so the caller can reply on the same task.`

var (
	errServerShuttingDown   = errors.New("server shutting down")
	errJSONResponseTooLarge = fmt.Errorf("JSON response exceeded maximum size (%d bytes)", maxJSONBufferBytes)
)

type activeRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// agentExecutor adapts an app.Agent to the a2asrv.AgentExecutor and
// a2asrv.CallInterceptor interfaces.
type agentExecutor struct {
	a2asrv.PassthroughCallInterceptor
	agent       *app.Agent
	outputModes []string
	store       *store.Store
	ctxLocks    keyedLock

	mu           sync.Mutex
	shuttingDown bool
	active       map[a2a.TaskID]*activeRun
}

var _ a2asrv.AgentExecutor = (*agentExecutor)(nil)

func newAgentExecutor(
	agent *app.Agent,
	st *store.Store,
	outputModes []string,
) *agentExecutor {
	return &agentExecutor{
		agent:       agent,
		outputModes: parseOutputModes(outputModes),
		store:       st,
		active:      make(map[a2a.TaskID]*activeRun),
	}
}

type preparedSendKey struct{}

type preparedSend struct {
	outputMediaType string
	msgText         string
}

// Before validates SendMessage / SendStreamingMessage parameters (output modes,
// message parts, non-empty content) before a2asrv mutates any stored task and
// attaches the prepared result to ctx so Execute does not repeat the work.
func (e *agentExecutor) Before(ctx context.Context, _ *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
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
	outputMediaType, msgText, err := prepareSend(e.outputModes, accepted, sendReq.Message)
	if err != nil {
		return ctx, nil, err
	}
	hasRef := slices.ContainsFunc(sendReq.Message.ReferenceTasks, func(id a2a.TaskID) bool { return id != "" })
	if msgText == "" && len(sendReq.Message.Metadata) == 0 && len(sendReq.Metadata) == 0 && !hasRef {
		return ctx, nil, fmt.Errorf("message contains no usable content: %w", a2a.ErrInvalidParams)
	}
	return context.WithValue(ctx, preparedSendKey{}, preparedSend{
		outputMediaType: outputMediaType,
		msgText:         msgText,
	}), nil, nil
}

// Execute runs one agent turn for execCtx and emits A2A lifecycle, artifact,
// and status update events.
func (e *agentExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		e.execute(ctx, execCtx, yield)
	}
}

func (e *agentExecutor) execute(ctx context.Context, execCtx *a2asrv.ExecutorContext, yield func(a2a.Event, error) bool) {
	runCtx, cleanupRun, ok := e.startRun(ctx, execCtx.TaskID)
	if !ok {
		yield(nil, errServerShuttingDown)
		return
	}
	defer cleanupRun()

	prep, hasPrep := ctx.Value(preparedSendKey{}).(preparedSend)
	if !hasPrep {
		var err error
		prep.outputMediaType, prep.msgText, err = prepareSend(e.outputModes, execCtx.AcceptedOutputModes, execCtx.Message)
		if err != nil {
			yield(nil, err)
			return
		}
	}
	outputMediaType := prep.outputMediaType
	prompt, err := assemblePrompt(execCtx, prep.msgText)
	if err != nil {
		yield(nil, err)
		return
	}

	streamCtx, cancelStream := context.WithCancel(runCtx)
	defer cancelStream()
	sink := &artifactSink{
		runCtx:          runCtx,
		cancelStream:    cancelStream,
		execCtx:         execCtx,
		outputMediaType: outputMediaType,
		yield:           yield,
	}

	taskSubmitted := execCtx.StoredTask != nil
	defer func() {
		if !sink.stopped && errors.Is(context.Cause(runCtx), errServerShuttingDown) {
			if taskSubmitted {
				sink.emitFinal(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil))
			} else {
				yield(nil, errServerShuttingDown)
			}
		}
	}()

	if !taskSubmitted {
		if runCtx.Err() != nil {
			return
		}
		submitted := a2a.NewSubmittedTask(execCtx, execCtx.Message)
		submitted.Status.Timestamp = new(time.Now().UTC().Truncate(time.Millisecond))
		if !sink.emit(submitted) {
			return
		}
		taskSubmitted = true
	}

	// Serialize turns per context before transitioning from submitted to working.
	sessionKey := a2aSessionPrefix + scopedContextKey(ctx, execCtx.ContextID)
	unlock, err := e.ctxLocks.lock(runCtx, sessionKey)
	if err != nil {
		return
	}
	defer unlock()
	if runCtx.Err() != nil || !sink.emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil)) {
		return
	}

	var prevAgCtxID string
	if e.store != nil {
		if prevAgCtxID, err = e.store.GetSession(sessionKey); err != nil {
			slog.Warn("a2aserver: failed to load context mapping", "contextID", execCtx.ContextID, "err", err)
		}
	}

	genCtx := context.WithValue(streamCtx, inputRequestKey{}, &sink.inputReq)
	nextAgCtxID := e.agent.Run(genCtx, prevAgCtxID, prompt, sink.handle)
	if runCtx.Err() != nil || sink.stopped {
		return
	}

	if sink.err == nil && nextAgCtxID != "" && e.store != nil {
		if err := e.store.SaveSession(sessionKey, nextAgCtxID); err != nil {
			slog.Warn("a2aserver: failed to persist context mapping", "contextID", execCtx.ContextID, "agCtxID", nextAgCtxID, "err", err)
		}
	}
	sink.conclude()
}

// Cancel stops any active execution for execCtx.TaskID and emits TaskStateCanceled.
func (e *agentExecutor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		e.mu.Lock()
		run := e.active[execCtx.TaskID]
		e.mu.Unlock()
		if run != nil {
			run.cancel(nil)
			select {
			case <-run.done:
			case <-ctx.Done():
			case <-time.After(3 * time.Second):
			}
		}
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func (e *agentExecutor) startRun(ctx context.Context, taskID a2a.TaskID) (context.Context, func(), bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shuttingDown {
		return nil, nil, false
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	run := &activeRun{cancel: cancel, done: make(chan struct{})}
	e.active[taskID] = run
	return runCtx, func() {
		cancel(nil)
		e.mu.Lock()
		if e.active[taskID] == run {
			delete(e.active, taskID)
		}
		e.mu.Unlock()
		close(run.done)
	}, true
}

// shutdown rejects new executions, cancels all active runs, and waits for them
// to drain until ctx expires.
func (e *agentExecutor) shutdown(ctx context.Context) {
	e.mu.Lock()
	e.shuttingDown = true
	runs := slices.Collect(maps.Values(e.active))
	e.mu.Unlock()

	for _, run := range runs {
		run.cancel(errServerShuttingDown)
	}
	for _, run := range runs {
		select {
		case <-run.done:
		case <-ctx.Done():
			return
		}
	}
}

// scopedContextKey isolates A2A context mappings and locks per authenticated
// principal so distinct auth schemes/users cannot access or overwrite each
// other's conversation history.
func scopedContextKey(ctx context.Context, contextID string) string {
	if user := authenticatedUser(ctx); user != "" {
		return user + "\x00" + contextID
	}
	return contextID
}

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
		if ev.Text == "" || a.inputReq != nil {
			return
		}
		if a.outputMediaType == jsonOutputMimeType {
			if a.buf.Len()+len(ev.Text) > maxJSONBufferBytes {
				a.err = errJSONResponseTooLarge
				a.stopStream()
				return
			}
			a.buf.WriteString(ev.Text)
			return
		}
		if a.pending != "" && !a.emitArtifactPart(a2a.Text(a.pending), false) {
			return
		}
		a.pending = ev.Text
	case *models.ToolCalls:
		if a.inputReq != nil {
			// Stop the agent loop immediately after recording the tool call so no
			// extra LLM turn or follow-up tool calls run before input-required.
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
	}
}

func (a *artifactSink) conclude() {
	if a.err != nil {
		slog.Error("a2aserver: task execution failed", "taskID", a.execCtx.TaskID, "err", a.err)
		clientMsg := genericFailureMessage
		if errors.Is(a.err, errJSONResponseTooLarge) {
			clientMsg = a.err.Error()
		}
		if a.finish(true) {
			errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, a.execCtx, a2a.NewTextPart(clientMsg))
			a.emitFinal(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateFailed, errMsg))
		}
		return
	}
	if a.inputReq != nil {
		// Avoid duplicating the clarification question as a separate "response"
		// artifact if nothing has been streamed out yet; if an artifact was
		// already started, finalize it cleanly with LastChunk=true.
		if a.artifactID == "" || a.finish(false) {
			a.emitFinal(buildInputRequiredEvent(a.execCtx, a.outputMediaType, a.inputReq))
		}
		return
	}
	if a.finish(false) {
		a.emitFinal(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateCompleted, nil))
	}
}

func (a *artifactSink) finish(failed bool) bool {
	if a.outputMediaType == jsonOutputMimeType {
		if failed {
			return true
		}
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

// keyedLock provides per-key context-aware mutual exclusion so operations on
// the same key are serialized without blocking unrelated keys.
type keyedLock struct {
	mu      sync.Mutex
	entries map[string]chan struct{}
}

func (k *keyedLock) lock(ctx context.Context, key string) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		k.mu.Lock()
		wait := k.entries[key]
		if wait == nil {
			if k.entries == nil {
				k.entries = make(map[string]chan struct{})
			}
			ch := make(chan struct{})
			k.entries[key] = ch
			k.mu.Unlock()
			return func() {
				k.mu.Lock()
				delete(k.entries, key)
				k.mu.Unlock()
				close(ch)
			}, nil
		}
		k.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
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
			req, _ := ctx.Value(inputRequestKey{}).(**requestInputInput)
			if req == nil {
				return nil, errors.New("not running inside an A2A task execution")
			}
			*req = &requestInputInput{Prompt: prompt, Metadata: in.Metadata}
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

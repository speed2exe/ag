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
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/core"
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
- If you need clarification, confirmation, or missing information from the caller before you can complete the task, call the ` + requestInputToolName + ` tool with the exact question, then end your turn without calling further tools so the task transitions to input-required state and the caller can reply on the same task.`

var (
	errServerShuttingDown   = errors.New("server shutting down")
	errJSONResponseTooLarge = fmt.Errorf("JSON response exceeded maximum size (%d bytes)", maxJSONBufferBytes)
)

type activeRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// agentExecutor adapts a core.Agent to the a2asrv.AgentExecutor and
// a2asrv.CallInterceptor interfaces.
type agentExecutor struct {
	a2asrv.PassthroughCallInterceptor
	agent       *core.Agent
	outputModes []string
	store       *store.Store
	ctxLocks    keyedLock

	mu           sync.Mutex
	shuttingDown bool
	active       map[a2a.TaskID]*activeRun
}

var _ a2asrv.AgentExecutor = (*agentExecutor)(nil)

func newAgentExecutor(
	agent *core.Agent,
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

// Before validates SendMessage / SendStreamingMessage parameters (output modes,
// message parts, non-empty content) before a2asrv mutates any stored task.
func (e *agentExecutor) Before(ctx context.Context, _ *a2asrv.CallContext, req *a2asrv.Request) (context.Context, any, error) {
	if req == nil {
		return ctx, nil, nil
	}
	sendReq, _ := req.Payload.(*a2a.SendMessageRequest)
	if sendReq == nil {
		return ctx, nil, nil
	}
	if sendReq.Message == nil {
		return ctx, nil, fmt.Errorf("missing message: %w", a2a.ErrInvalidParams)
	}
	var accepted []string
	if sendReq.Config != nil {
		accepted = sendReq.Config.AcceptedOutputModes
	}
	_, msgText, err := prepareSend(e.outputModes, accepted, sendReq.Message.Parts)
	if err != nil {
		return ctx, nil, err
	}
	hasRef := slices.ContainsFunc(sendReq.Message.ReferenceTasks, func(id a2a.TaskID) bool { return id != "" })
	if msgText == "" && len(sendReq.Message.Metadata) == 0 && len(sendReq.Metadata) == 0 && !hasRef {
		return ctx, nil, fmt.Errorf("message contains no supported content: %w", a2a.ErrInvalidParams)
	}
	return ctx, nil, nil
}

// Execute runs one agent turn for execCtx and emits A2A lifecycle, artifact,
// and status update events.
func (e *agentExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.Message == nil {
			yield(nil, fmt.Errorf("missing message: %w", a2a.ErrInvalidParams))
			return
		}
		outputMediaType, msgText, err := prepareSend(e.outputModes, execCtx.AcceptedOutputModes, execCtx.Message.Parts)
		if err != nil {
			yield(nil, err)
			return
		}
		prompt, err := assemblePrompt(execCtx, msgText)
		if err != nil {
			yield(nil, err)
			return
		}

		runCtx, cleanupRun, ok := e.startRun(ctx, execCtx.TaskID)
		if !ok {
			yield(nil, errServerShuttingDown)
			return
		}
		defer cleanupRun()

		streamCtx, cancelStream := context.WithCancel(runCtx)
		defer cancelStream()
		sink := &artifactSink{
			runCtx:          runCtx,
			cancelStream:    cancelStream,
			execCtx:         execCtx,
			outputMediaType: outputMediaType,
			yield:           yield,
		}

		var finished bool
		taskSubmitted := execCtx.StoredTask != nil
		defer func() {
			if !finished && errors.Is(context.Cause(runCtx), errServerShuttingDown) {
				if taskSubmitted {
					sink.emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil))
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
		contextKey := scopedContextKey(ctx, execCtx.ContextID)
		sessionKey := a2aSessionPrefix + contextKey
		unlock, err := e.ctxLocks.lock(runCtx, contextKey)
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

		finish := func(ev a2a.Event) {
			finished = true
			sink.emit(ev)
		}

		if sink.err != nil {
			slog.Error("a2aserver: task execution failed", "taskID", execCtx.TaskID, "err", sink.err)
			clientMsg := genericFailureMessage
			if errors.Is(sink.err, errJSONResponseTooLarge) {
				clientMsg = sink.err.Error()
			}
			if !sink.finish(true) {
				return
			}
			errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(clientMsg))
			finish(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, errMsg))
			return
		}

		if nextAgCtxID != "" && e.store != nil {
			if err := e.store.SaveSession(sessionKey, nextAgCtxID); err != nil {
				slog.Warn("a2aserver: failed to persist context mapping", "contextID", execCtx.ContextID, "agCtxID", nextAgCtxID, "err", err)
			}
		}

		if runCtx.Err() != nil {
			return
		}
		if req := sink.inputReq.Load(); req != nil {
			// Avoid duplicating the clarification question as a separate "response"
			// artifact if nothing has been streamed out yet; if an artifact was
			// already started, finalize it cleanly with LastChunk=true.
			if sink.artifactID != "" && !sink.finish(false) {
				return
			}
			finish(buildInputRequiredEvent(execCtx, outputMediaType, req))
			return
		}
		if !sink.finish(false) {
			return
		}
		finish(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil))
	}
}

// Cancel stops any active execution for execCtx.TaskID and emits TaskStateCanceled.
func (e *agentExecutor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.StoredTask == nil {
			yield(nil, a2a.ErrTaskNotFound)
			return
		}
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
	inputReq        atomic.Pointer[requestInputInput]
	yield           func(a2a.Event, error) bool

	pending      string
	buf          strings.Builder
	fallbackText string
	artifactID   a2a.ArtifactID
	inSummary    bool
	err          error
	stopped      bool
}

func (a *artifactSink) emit(ev a2a.Event) bool {
	if !a.stopped && a.yield(ev, nil) {
		return true
	}
	a.stopped = true
	if a.cancelStream != nil {
		a.cancelStream()
	}
	return false
}

func (a *artifactSink) handle(rawEv models.Event) {
	if a.stopped || a.err != nil || (a.runCtx != nil && a.runCtx.Err() != nil) {
		return
	}
	switch ev := rawEv.(type) {
	case *models.Log:
		if ev.Kind == models.LogSummaryStart || ev.Kind == models.LogSummaryEnd {
			a.inSummary = ev.Kind == models.LogSummaryStart
			a.emit(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateWorking, nil))
		}
	case *models.OutputText:
		if a.inSummary || ev.Text == "" || (a.artifactID == "" && a.inputReq.Load() != nil) {
			return
		}
		if a.outputMediaType == jsonOutputMimeType {
			if a.buf.Len()+len(ev.Text) > maxJSONBufferBytes {
				a.err = errJSONResponseTooLarge
				if a.cancelStream != nil {
					a.cancelStream()
				}
				return
			}
			a.buf.WriteString(ev.Text)
			return
		}
		if a.pending != "" && !a.emitArtifactPart(&a2a.Part{Content: a2a.Text(a.pending), MediaType: a.outputMediaType}, false) {
			return
		}
		a.pending = ev.Text
	case *models.ToolCalls:
		a.inSummary = false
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
		return a.emitArtifactPart(&a2a.Part{Content: a2a.Data{Value: payload}, MediaType: jsonOutputMimeType}, true)
	}
	if a.pending == "" {
		return true
	}
	chunk := a.pending
	a.pending = ""
	return a.emitArtifactPart(&a2a.Part{Content: a2a.Text(chunk), MediaType: a.outputMediaType}, true)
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
		"Request follow-up input from the A2A client and pause the current task in TASK_STATE_INPUT_REQUIRED state. "+
			"Use this when you cannot complete the request without clarification, confirmation, or missing information from the caller. "+
			"After calling this tool, stop calling additional tools and present the question clearly.",
		func(ctx context.Context, in *requestInputInput) (*output, error) {
			prompt := strings.TrimSpace(in.Prompt)
			if prompt == "" {
				return nil, errors.New("prompt is required")
			}
			req, _ := ctx.Value(inputRequestKey{}).(*atomic.Pointer[requestInputInput])
			if req == nil {
				return nil, errors.New("not running inside an A2A task execution")
			}
			req.Store(&requestInputInput{Prompt: prompt, Metadata: in.Metadata})
			return &output{
				Message: "Input request recorded. Do not call more tools; conclude your response concisely with the question for the caller so the task transitions to input-required.",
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

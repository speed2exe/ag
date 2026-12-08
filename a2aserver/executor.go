package a2aserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

const (
	defaultArtifactName   = "response"
	jsonOutputMimeType    = "application/json"
	maxJSONBufferBytes    = 16 << 20 // 16 MiB
	artifactFlushBytes    = 4 << 10  // 4 KiB coalescing threshold
	artifactFlushInterval = 150 * time.Millisecond
	genericFailureMessage = "agent execution failed"
)

const a2aSystemInstruction = `You are serving requests over the A2A (Agent2Agent) protocol.
- Provide clear, self-contained responses to the caller's request.
- If you need clarification, confirmation, or missing information from the caller before you can complete the task, call the ` + requestInputToolName + ` tool with the exact question, then end your turn without calling further tools so the task transitions to input-required state and the caller can reply on the same task.`

var errServerShuttingDown = errors.New("server shutting down")

type clientVisibleError struct{ error }

type activeRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// agentExecutor adapts a core.Agent to the a2asrv.AgentExecutor interface.
type agentExecutor struct {
	agent       *core.Agent
	outputModes []string
	contextMap  *contextMapStore
	ctxLocks    keyedLock

	mu           sync.Mutex
	shuttingDown bool
	active       map[a2a.TaskID]*activeRun
}

var _ a2asrv.AgentExecutor = (*agentExecutor)(nil)

func newAgentExecutor(
	agent *core.Agent,
	contextMap *contextMapStore,
	outputModes []string,
) *agentExecutor {
	return &agentExecutor{
		agent:       agent,
		outputModes: parseOutputModes(outputModes),
		contextMap:  contextMap,
		active:      make(map[a2a.TaskID]*activeRun),
	}
}

// Execute runs one agent turn for execCtx and emits A2A lifecycle, artifact,
// and status update events.
func (e *agentExecutor) Execute(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.Message == nil {
			yield(nil, fmt.Errorf("missing message: %w", a2a.ErrInvalidParams))
			return
		}
		prep, ok := ctx.Value(preparedSendKey{}).(preparedSend)
		if !ok {
			var err error
			prep, err = prepareSend(e.outputModes, execCtx.AcceptedOutputModes, execCtx.Message.Parts)
			if err != nil {
				yield(nil, err)
				return
			}
		}
		prompt, err := assemblePrompt(execCtx, prep.msgText)
		if err != nil {
			yield(nil, err)
			return
		}
		e.executeTurn(ctx, execCtx, prep.outputMediaType, prompt, yield)
	}
}

func (e *agentExecutor) executeTurn(
	ctx context.Context,
	execCtx *a2asrv.ExecutorContext,
	outputMediaType string,
	prompt string,
	yield func(a2a.Event, error) bool,
) {
	runCtx, cancel := context.WithCancelCause(ctx)
	run := &activeRun{cancel: cancel, done: make(chan struct{})}
	if !e.registerRun(execCtx.TaskID, run) {
		cancel(nil)
		yield(nil, errServerShuttingDown)
		return
	}
	defer func() {
		cancel(nil)
		e.unregisterRun(execCtx.TaskID, run)
		close(run.done)
	}()

	var yieldStopped, finished bool
	taskSubmitted := execCtx.StoredTask != nil
	emit := func(ev a2a.Event, err error) bool {
		if yieldStopped {
			return false
		}
		if !yield(ev, err) {
			yieldStopped = true
			return false
		}
		return true
	}
	defer func() {
		if !finished && errors.Is(context.Cause(runCtx), errServerShuttingDown) {
			if taskSubmitted {
				emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
			} else {
				emit(nil, errServerShuttingDown)
			}
		}
	}()

	if !taskSubmitted {
		if runCtx.Err() != nil {
			return
		}
		submitted := a2a.NewSubmittedTask(execCtx, execCtx.Message)
		submitted.Status.Timestamp = new(time.Now().UTC().Truncate(time.Millisecond))
		if !emit(submitted, nil) {
			return
		}
		taskSubmitted = true
	}

	// Serialize turns per context before transitioning from submitted to working.
	contextKey := scopedContextKey(ctx, execCtx.ContextID)
	unlock, err := e.ctxLocks.lock(runCtx, contextKey)
	if err != nil {
		return
	}
	defer unlock()
	if runCtx.Err() != nil || !emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateWorking, nil), nil) {
		return
	}

	streamCtx, cancelStream := context.WithCancel(runCtx)
	var inputReq atomic.Pointer[requestInputInput]
	genCtx := context.WithValue(streamCtx, inputRequestKey{}, &inputReq)

	prevAgCtxID := e.contextMap.get(contextKey)
	eventStream, getNextAgCtxID := e.agent.Run(genCtx, prevAgCtxID, prompt)

	sink := &artifactSink{
		execCtx:         execCtx,
		outputMediaType: outputMediaType,
		yield:           emit,
	}

	runErr, stopped := consumeEventStream(runCtx, cancelStream, eventStream, sink, &inputReq)
	if runCtx.Err() != nil || stopped {
		return
	}

	complete := func(flushFailed, flushOnlyIfStarted bool, ev a2a.Event) {
		if (!flushOnlyIfStarted || sink.artifactID != "") && !sink.finish(flushFailed) {
			return
		}
		finished = true
		emit(ev, nil)
	}

	if runErr != nil {
		log.Errorf("a2aserver: task %s execution failed: %v", execCtx.TaskID, runErr)
		clientMsg := genericFailureMessage
		if _, ok := errors.AsType[clientVisibleError](runErr); ok {
			clientMsg = runErr.Error()
		}
		errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(clientMsg))
		complete(true, false, a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, errMsg))
		return
	}

	if nextAgCtxID := getNextAgCtxID(); nextAgCtxID != "" {
		if err := e.contextMap.set(contextKey, nextAgCtxID); err != nil {
			log.Warnf("a2aserver: failed to persist context mapping %s -> %s: %v", execCtx.ContextID, nextAgCtxID, err)
		}
	}

	if runCtx.Err() != nil {
		return
	}
	if req := inputReq.Load(); req != nil {
		// Avoid duplicating the clarification question as a separate "response"
		// artifact if nothing has been streamed out yet; if an artifact was
		// already started, finalize it cleanly with LastChunk=true.
		complete(false, true, buildInputRequiredEvent(execCtx, outputMediaType, req))
		return
	}
	complete(false, false, a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil))
}

func consumeEventStream(
	runCtx context.Context,
	cancelStream context.CancelFunc,
	eventStream <-chan models.Event,
	sink *artifactSink,
	inputReq *atomic.Pointer[requestInputInput],
) (lastErr error, stopped bool) {
	defer func() {
		cancelStream()
		// Drain synchronously so core.Agent.Run finishes persisting and
		// exits before the per-context lock is released or shutdown events are yielded.
		for range eventStream {
		}
	}()

	var inSummary bool
	emitHeartbeat := func() bool {
		return sink.yield(a2a.NewStatusUpdateEvent(sink.execCtx, a2a.TaskStateWorking, nil), nil)
	}

	for {
		select {
		case <-runCtx.Done():
			return nil, true
		case rawEv, ok := <-eventStream:
			if !ok {
				return lastErr, false
			}
			if runCtx.Err() != nil {
				return nil, true
			}
			switch ev := rawEv.(type) {
			case *models.Log:
				if ev.Kind == models.LogSummaryStart || ev.Kind == models.LogSummaryEnd {
					inSummary = ev.Kind == models.LogSummaryStart
					if !emitHeartbeat() {
						return nil, true
					}
				}
			case *models.OutputText:
				if inSummary || ev.Text == "" {
					continue
				}
				if sink.artifactID == "" && inputReq != nil && inputReq.Load() != nil {
					continue
				}
				if ok, err := sink.writeText(ev.Text); err != nil {
					return clientVisibleError{err}, false
				} else if !ok {
					return nil, true
				}
			case *models.ToolCalls:
				inSummary = false
				sink.onToolCalls()
				// Emit a lightweight working heartbeat (nil message avoids polluting
				// task.History) to keep long tool loops alive under inactivity timeouts.
				if !emitHeartbeat() {
					return nil, true
				}
			case *models.OutputErr:
				lastErr = errors.New(ev.Err)
			}
		}
	}
}

// Cancel stops any active execution for execCtx.TaskID and emits TaskStateCanceled.
func (e *agentExecutor) Cancel(ctx context.Context, execCtx *a2asrv.ExecutorContext) iter.Seq2[a2a.Event, error] {
	return func(yield func(a2a.Event, error) bool) {
		if execCtx.StoredTask == nil {
			yield(nil, a2a.ErrTaskNotFound)
			return
		}
		e.cancelRun(ctx, execCtx.TaskID)
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCanceled, nil), nil)
	}
}

func (e *agentExecutor) registerRun(taskID a2a.TaskID, run *activeRun) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.shuttingDown {
		return false
	}
	e.active[taskID] = run
	return true
}

func (e *agentExecutor) unregisterRun(taskID a2a.TaskID, run *activeRun) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.active[taskID] == run {
		delete(e.active, taskID)
	}
}

func (e *agentExecutor) cancelRun(ctx context.Context, taskID a2a.TaskID) {
	e.mu.Lock()
	run := e.active[taskID]
	e.mu.Unlock()
	if run == nil {
		return
	}
	run.cancel(nil)
	select {
	case <-run.done:
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
	}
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

func (a *artifactSink) onToolCalls() {
	// In JSON mode, discard intermediate preamble text before tool calls so it
	// does not corrupt the final step's JSON payload.
	if a.outputMediaType == jsonOutputMimeType && a.buf.Len() > 0 {
		if text := a.buf.String(); strings.TrimSpace(text) != "" {
			a.fallbackText = text
		}
		a.buf.Reset()
	}
}

func (a *artifactSink) writeText(chunk string) (bool, error) {
	if a.outputMediaType == jsonOutputMimeType {
		if a.buf.Len()+len(chunk) > maxJSONBufferBytes {
			return false, fmt.Errorf("JSON response exceeded maximum size (%d bytes)", maxJSONBufferBytes)
		}
		a.buf.WriteString(chunk)
		return true, nil
	}
	if a.buf.Len() == 0 {
		a.lastFlush = time.Now()
	} else if a.buf.Len()+len(chunk) >= artifactFlushBytes || time.Since(a.lastFlush) >= artifactFlushInterval {
		a.lastFlush = time.Now()
		if !a.flushText(false) {
			return false, nil
		}
	}
	a.buf.WriteString(chunk)
	return true, nil
}

func (a *artifactSink) finish(failed bool) bool {
	if a.outputMediaType == jsonOutputMimeType {
		if failed || (a.buf.Len() == 0 && a.fallbackText == "") {
			return true
		}
		text := a.buf.String()
		if strings.TrimSpace(text) == "" {
			text = a.fallbackText
		}
		var payload any
		if json.Unmarshal([]byte(text), &payload) != nil {
			payload = map[string]any{"text": text}
		}
		return a.emitArtifactPart(&a2a.Part{Content: a2a.Data{Value: payload}, MediaType: jsonOutputMimeType}, true)
	}
	if a.buf.Len() == 0 {
		return true
	}
	return a.flushText(true)
}

func (a *artifactSink) flushText(last bool) bool {
	chunk := a.buf.String()
	a.buf.Reset()
	return a.emitArtifactPart(&a2a.Part{Content: a2a.Text(chunk), MediaType: a.outputMediaType}, last)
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

type lockEntry struct {
	sem  chan struct{}
	refs int
}

// keyedLock provides per-key context-aware mutual exclusion so operations on
// the same key are serialized without blocking unrelated keys.
type keyedLock struct {
	mu      sync.Mutex
	entries map[string]*lockEntry
}

func (k *keyedLock) lock(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k.mu.Lock()
	if k.entries == nil {
		k.entries = make(map[string]*lockEntry)
	}
	entry := k.entries[key]
	if entry == nil {
		entry = &lockEntry{sem: make(chan struct{}, 1)}
		k.entries[key] = entry
	}
	entry.refs++
	k.mu.Unlock()

	select {
	case entry.sem <- struct{}{}:
		return func() {
			<-entry.sem
			k.release(key, entry)
		}, nil
	case <-ctx.Done():
		k.release(key, entry)
		return nil, ctx.Err()
	}
}

func (k *keyedLock) release(key string, entry *lockEntry) {
	k.mu.Lock()
	entry.refs--
	if entry.refs == 0 {
		delete(k.entries, key)
	}
	k.mu.Unlock()
}

const requestInputToolName = "a2a_request_input"

type requestInputInput struct {
	Prompt   string         `json:"prompt" jsonschema:"Clear question or instructions describing the additional input needed from the caller."`
	Metadata map[string]any `json:"metadata,omitempty" jsonschema:"Optional structured metadata to include with the input-required status update."`
}

type requestInputOutput struct {
	Requested bool   `json:"requested"`
	Message   string `json:"message"`
}

type inputRequestKey struct{}

// requestInputTool returns the built-in A2A server tool that lets the agent
// explicitly transition the active A2A task into TASK_STATE_INPUT_REQUIRED
// when additional user input or clarification is needed to continue.
func requestInputTool() *tool.Tool {
	return tool.NewJSONTool(
		requestInputToolName,
		"Request follow-up input from the A2A client and pause the current task in TASK_STATE_INPUT_REQUIRED state. "+
			"Use this when you cannot complete the request without clarification, confirmation, or missing information from the caller. "+
			"After calling this tool, stop calling additional tools and present the question clearly.",
		func(ctx context.Context, in *requestInputInput) (*requestInputOutput, error) {
			prompt := strings.TrimSpace(in.Prompt)
			if prompt == "" {
				return nil, errors.New("prompt is required")
			}
			req, _ := ctx.Value(inputRequestKey{}).(*atomic.Pointer[requestInputInput])
			if req == nil {
				return &requestInputOutput{
					Requested: false,
					Message:   "not running inside an A2A task execution",
				}, nil
			}
			req.Store(&requestInputInput{Prompt: prompt, Metadata: in.Metadata})
			return &requestInputOutput{
				Requested: true,
				Message:   "Input request recorded. Do not call more tools; conclude your response concisely with the question for the caller so the task transitions to input-required.",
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

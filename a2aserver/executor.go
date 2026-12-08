package a2aserver

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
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

type activeRun struct {
	cancel context.CancelCauseFunc
	done   chan struct{}
}

// agentExecutor adapts a core.Agent to the a2asrv.AgentExecutor interface.
type agentExecutor struct {
	agent       *core.Agent
	outputModes []string
	contextMap  *contextMapStore
	ctxLocks    keyedLock[string]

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
	inputReq := &inputRequest{}
	genCtx := context.WithValue(streamCtx, inputRequestKey{}, inputReq)

	prevAgCtxID := e.contextMap.get(contextKey)
	eventStream, getNextAgCtxID := e.agent.Run(genCtx, prevAgCtxID, prompt)

	sink := &artifactSink{
		execCtx:         execCtx,
		outputMediaType: outputMediaType,
		yield:           emit,
	}

	lastErr, clientErr, stopped := consumeEventStream(runCtx, cancelStream, eventStream, sink, inputReq)
	if runCtx.Err() != nil || stopped {
		return
	}

	if lastErr != "" {
		log.Errorf("a2aserver: task %s execution failed: %s", execCtx.TaskID, lastErr)
		if !sink.finish(true) {
			return
		}
		errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(cmp.Or(clientErr, genericFailureMessage)))
		finished = true
		emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, errMsg), nil)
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
	if req := inputReq.val.Load(); req != nil {
		// Avoid duplicating the clarification question as a separate "response"
		// artifact if nothing has been streamed out yet; if an artifact was
		// already started, finalize it cleanly with LastChunk=true.
		if sink.artifactID != "" && !sink.finish(false) {
			return
		}
		finished = true
		emit(buildInputRequiredEvent(execCtx, outputMediaType, req.Prompt, req.Metadata), nil)
		return
	}

	if !sink.finish(false) {
		return
	}
	finished = true
	emit(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateCompleted, nil), nil)
}

func consumeEventStream(
	runCtx context.Context,
	cancelStream context.CancelFunc,
	eventStream <-chan models.Event,
	sink *artifactSink,
	inputReq *inputRequest,
) (lastErr, clientErr string, stopped bool) {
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
			return "", "", true
		case rawEv, ok := <-eventStream:
			if !ok {
				return lastErr, "", false
			}
			if runCtx.Err() != nil {
				return "", "", true
			}
			switch ev := rawEv.(type) {
			case *models.Log:
				if ev.Kind == models.LogSummaryStart || ev.Kind == models.LogSummaryEnd {
					inSummary = ev.Kind == models.LogSummaryStart
					if !emitHeartbeat() {
						return "", "", true
					}
				}
			case *models.OutputText:
				if inSummary || ev.Text == "" {
					continue
				}
				if sink.artifactID == "" && inputReq.isRequested() {
					continue
				}
				if ok, err := sink.writeText(ev.Text); err != nil {
					return err.Error(), err.Error(), false
				} else if !ok {
					return "", "", true
				}
			case *models.ToolCalls:
				inSummary = false
				sink.onToolCalls()
				// Emit a lightweight working heartbeat (nil message avoids polluting
				// task.History) to keep long tool loops alive under inactivity timeouts.
				if !emitHeartbeat() {
					return "", "", true
				}
			case *models.OutputErr:
				lastErr = ev.Err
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
	if chunk == "" {
		return true, nil
	}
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
		flushed := a.buf.String()
		a.buf.Reset()
		a.lastFlush = time.Now()
		if !a.emitArtifactPart(&a2a.Part{Content: a2a.Text(flushed), MediaType: a.outputMediaType}, false) {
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
	chunk := a.buf.String()
	a.buf.Reset()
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
	return a.yield(ev, nil)
}

type lockEntry struct {
	sem  chan struct{}
	refs int
}

// keyedLock provides per-key context-aware mutual exclusion so operations on
// the same key are serialized without blocking unrelated keys.
type keyedLock[K comparable] struct {
	mu      sync.Mutex
	entries map[K]*lockEntry
}

func (k *keyedLock[K]) lock(ctx context.Context, key K) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k.mu.Lock()
	if k.entries == nil {
		k.entries = make(map[K]*lockEntry)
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
		return sync.OnceFunc(func() {
			<-entry.sem
			k.release(key, entry)
		}), nil
	case <-ctx.Done():
		k.release(key, entry)
		return nil, ctx.Err()
	}
}

func (k *keyedLock[K]) release(key K, entry *lockEntry) {
	k.mu.Lock()
	entry.refs--
	if entry.refs == 0 {
		delete(k.entries, key)
	}
	k.mu.Unlock()
}

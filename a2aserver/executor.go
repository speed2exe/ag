package a2aserver

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"iter"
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
	defaultOutputMimeType = "text/plain"
	jsonOutputMimeType    = "application/json"
	maxJSONBufferBytes    = 16 << 20 // 16 MiB
)

const a2aSystemInstruction = `You are serving requests over the A2A (Agent2Agent) protocol.
- Provide clear, self-contained responses to the caller's request.
- If you need clarification, confirmation, or missing information from the caller before you can complete the task, call the ` + requestInputToolName + ` tool with the exact question, then end your turn without calling further tools so the task transitions to input-required state and the caller can reply on the same task.`

type activeRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// agentExecutor adapts a core.Agent to the a2asrv.AgentExecutor interface.
type agentExecutor struct {
	agent       *core.Agent
	outputModes []string
	contextMap  *contextMapStore
	ctxLocks    keyedLock

	mu     sync.Mutex
	active map[a2a.TaskID]*activeRun
}

var _ a2asrv.AgentExecutor = (*agentExecutor)(nil)

func newAgentExecutor(agent *core.Agent, contextMap *contextMapStore, outputModes []string) *agentExecutor {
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
		outputMediaType, err := negotiateOutputMode(e.outputModes, execCtx.AcceptedOutputModes)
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

func (e *agentExecutor) executeTurn(
	ctx context.Context,
	execCtx *a2asrv.ExecutorContext,
	outputMediaType string,
	prompt string,
	yield func(a2a.Event, error) bool,
) {
	runCtx, cancel := context.WithCancel(ctx)
	run := &activeRun{cancel: cancel, done: make(chan struct{})}
	e.registerRun(execCtx.TaskID, run)
	defer func() {
		cancel()
		e.unregisterRun(execCtx.TaskID, run)
		close(run.done)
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

	contextKey := scopedContextKey(ctx, execCtx.ContextID)
	unlock, err := e.ctxLocks.lock(runCtx, contextKey)
	if err != nil {
		return
	}
	defer unlock()
	if runCtx.Err() != nil {
		return
	}

	streamCtx, cancelStream := context.WithCancel(runCtx)
	defer cancelStream()

	inputReq := &inputRequest{}
	genCtx := withInputRequest(streamCtx, inputReq)

	prevAgCtxID := e.contextMap.get(contextKey)
	nextAgCtxID, eventStream := e.agent.Run(genCtx, prevAgCtxID, prompt)

	sink := &artifactSink{
		execCtx:         execCtx,
		outputMediaType: outputMediaType,
		yield:           yield,
	}

	lastErr, stopped := consumeEventStream(runCtx, cancelStream, eventStream, sink)
	if stopped || runCtx.Err() != nil {
		return
	}

	if lastErr != "" {
		if !sink.finish(true) {
			return
		}
		errMsg := a2a.NewMessageForTask(a2a.MessageRoleAgent, execCtx, a2a.NewTextPart(lastErr))
		yield(a2a.NewStatusUpdateEvent(execCtx, a2a.TaskStateFailed, errMsg), nil)
		return
	}

	if runCtx.Err() != nil {
		return
	}
	if err := e.contextMap.set(contextKey, nextAgCtxID); err != nil {
		log.Warnf("a2aserver: failed to persist context mapping %s -> %s: %v", execCtx.ContextID, nextAgCtxID, err)
	}

	if runCtx.Err() != nil || !sink.finish(false) {
		return
	}

	if runCtx.Err() != nil {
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
	cancelStream context.CancelFunc,
	eventStream <-chan models.Event,
	sink *artifactSink,
) (lastErr string, stopped bool) {
	var abortStream bool
	defer func() {
		if !abortStream {
			return
		}
		cancelStream()
		// Drain synchronously so core.Agent.Run finishes persisting and
		// exits before the per-context lock is released.
		for range eventStream {
		}
	}()

	var inSummary bool
	for rawEv := range eventStream {
		if runCtx.Err() != nil {
			abortStream = true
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
				abortStream = true
				if sink.err != nil {
					return sink.err.Error(), false
				}
				return "", true
			}
		case *models.ToolCalls:
			inSummary = false
			// Emit a lightweight working heartbeat (nil message avoids polluting
			// task.History) to keep long tool loops alive under inactivity timeouts.
			if !sink.heartbeat() {
				abortStream = true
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
	yield           func(a2a.Event, error) bool

	fullText     strings.Builder
	pendingChunk string
	artifactID   a2a.ArtifactID
	err          error
}

func (a *artifactSink) isJSON() bool {
	return a.outputMediaType == jsonOutputMimeType
}

func (a *artifactSink) heartbeat() bool {
	return a.yield(a2a.NewStatusUpdateEvent(a.execCtx, a2a.TaskStateWorking, nil), nil)
}

func (a *artifactSink) writeText(chunk string) bool {
	if a.isJSON() {
		if a.fullText.Len()+len(chunk) > maxJSONBufferBytes {
			a.err = fmt.Errorf("JSON response exceeded maximum size (%d bytes)", maxJSONBufferBytes)
			return false
		}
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

func (a *artifactSink) finish(failed bool) bool {
	if a.isJSON() {
		if failed || a.fullText.Len() == 0 {
			return true
		}
		return a.emitJSON()
	}
	if a.pendingChunk == "" {
		return true
	}
	chunk := a.pendingChunk
	a.pendingChunk = ""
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

func (e *agentExecutor) registerRun(taskID a2a.TaskID, run *activeRun) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.active[taskID] = run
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
	run.cancel()
	select {
	case <-run.done:
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
	}
}

// scopedContextKey isolates A2A context mappings and locks per authenticated
// principal so distinct auth schemes/users cannot access or overwrite each
// other's conversation history.
func scopedContextKey(ctx context.Context, contextID string) string {
	if callCtx, ok := a2asrv.CallContextFrom(ctx); ok && callCtx.User != nil && callCtx.User.Authenticated && callCtx.User.Name != "" {
		return callCtx.User.Name + "\x00" + contextID
	}
	return contextID
}

type lockEntry struct {
	sem  chan struct{}
	refs int
}

// keyedLock provides per-key context-aware mutual exclusion so multi-turn
// conversations in the same A2A contextId are serialized without blocking
// unrelated contexts. Zero value is ready for use.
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
		return sync.OnceFunc(func() {
			<-entry.sem
			k.release(key, entry)
		}), nil
	case <-ctx.Done():
		k.release(key, entry)
		return nil, ctx.Err()
	}
}

func (k *keyedLock) release(key string, entry *lockEntry) {
	k.mu.Lock()
	entry.refs--
	if entry.refs == 0 && k.entries[key] == entry {
		delete(k.entries, key)
	}
	k.mu.Unlock()
}

// Package app initializes the shared agent Runtime used by both the CLI
// (cmd/cli) and A2A server (cmd/a2a) entrypoints.
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/speed2exe/ag/agentsmd"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/a2a"
	"github.com/speed2exe/ag/tool/builtin"
	"github.com/speed2exe/ag/tool/mcp"
	"github.com/speed2exe/ag/tool/skill"
)

// Options configures Runtime initialization.
type Options struct {
	// Log receives human-readable startup messages (loaded skills, MCP/A2A servers, etc.).
	// If nil, startup messages are discarded.
	Log func(string)
}

// AgentOptions customizes a core.Agent constructed from a Runtime.
type AgentOptions struct {
	// ExtraTools are registered alongside built-in, MCP, and A2A tools.
	ExtraTools []*tool.Tool
	// ExtraInstructions are appended after Runtime.Instructions.
	ExtraInstructions []string
	// SubagentObserver optionally observes subagent streaming events (e.g. for CLI rendering).
	SubagentObserver builtin.TurnObserver
	// SubagentExcludedTools lists tool names available to the parent agent that
	// must not be delegated to subagents.
	SubagentExcludedTools []string
	// RestrictSubagentContexts limits the agent tool's context_id parameter to
	// contexts in the active turn's lineage (its loaded prior context, subagent
	// contexts referenced in its loaded history, and subagent contexts created
	// during the turn) instead of any context in Runtime.Store. Nested subagents
	// are always restricted regardless of this setting.
	RestrictSubagentContexts bool
}

// Runtime bundles initialized agent dependencies shared by CLI and server binaries.
type Runtime struct {
	Settings     *setting.Settings
	Model        llm.Model
	Skills       *skill.Skills
	A2aClients   *a2a.Clients
	McpClients   *mcp.Clients
	Store        *store.Store
	Instructions []string

	logFn   func(string)
	ownsLog bool
	bgWg    sync.WaitGroup
}

// Init initializes logging, SQLite store, LLM client, skills, outbound A2A and
// MCP clients, and system instructions, returning a ready Runtime.
func Init(ctx context.Context, settings *setting.Settings, opts Options) (*Runtime, error) {
	var (
		ok      bool
		ownsLog bool
		st      *store.Store
	)
	defer func() {
		if ok {
			return
		}
		if st != nil {
			_ = st.Close()
		}
		if ownsLog {
			_ = log.Close()
		}
	}()

	if settings.LoggingEnabled {
		if err := log.Init(settings.LogFilePath); err != nil {
			return nil, fmt.Errorf("failed to initialize log: %w", err)
		}
		ownsLog = true
	}

	var err error
	st, err = store.Open(settings.DBPath)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize sqlite store: %w", err)
	}

	model, err := llm.New(settings)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize LLM client: %w", err)
	}

	var logFn func(string)
	if opts.Log != nil {
		var logMu sync.Mutex
		origLog := opts.Log
		logFn = func(msg string) {
			logMu.Lock()
			defer logMu.Unlock()
			origLog(msg)
		}
	}

	var (
		skills     *skill.Skills
		a2aClients *a2a.Clients
		mcpClients *mcp.Clients
		initWg     sync.WaitGroup
	)
	initWg.Go(func() { skills = skill.New(logFn, settings.SkillPaths, settings.PreloadSkillPaths) })
	initWg.Go(func() { a2aClients = a2a.New(ctx, logFn, settings.A2aUrls) })
	initWg.Go(func() { mcpClients = mcp.New(ctx, logFn, settings.McpConfPaths) })
	initWg.Wait()

	rt := &Runtime{
		Settings:     settings,
		Model:        model,
		Skills:       skills,
		A2aClients:   a2aClients,
		McpClients:   mcpClients,
		Store:        st,
		Instructions: buildInstructions(logFn, settings.InstructionPath, skills, a2aClients),
		logFn:        logFn,
		ownsLog:      ownsLog,
	}
	rt.bgWg.Go(func() {
		removeOldContexts(st, settings.ContextTtl)
	})

	ok = true
	return rt, nil
}

// NewAgent builds a core.Agent wired with built-in, MCP, A2A, and any extra
// tools and instructions, with isolated recursive subagent delegation.
func (r *Runtime) NewAgent(opts AgentOptions) *core.Agent {
	toolsByName := make(map[string]*tool.Tool)
	addTools := func(tools []*tool.Tool) {
		for _, t := range tools {
			if t == nil {
				continue
			}
			if _, exists := toolsByName[t.Name]; exists {
				r.logf("warning: tool %s already exists, skipping\n", t.Name)
				continue
			}
			toolsByName[t.Name] = t
		}
	}

	addTools([]*tool.Tool{
		builtin.Bash(),
		builtin.Lua(),
		builtin.Compact(),
	})
	addTools(r.McpClients.Tools())
	addTools(r.A2aClients.Tools())
	addTools(opts.ExtraTools)
	if _, exists := toolsByName[models.AgentToolName]; exists {
		r.logf("warning: tool %s collides with built-in agent tool, replacing\n", models.AgentToolName)
	}
	subagentAllowed := toolsByName
	var excluded map[string]bool
	if len(opts.SubagentExcludedTools) > 0 {
		subagentAllowed = make(map[string]*tool.Tool, len(toolsByName))
		excluded = make(map[string]bool, len(opts.SubagentExcludedTools))
		for _, name := range opts.SubagentExcludedTools {
			excluded[name] = true
		}
		for name, t := range toolsByName {
			if !excluded[name] {
				subagentAllowed[name] = t
			}
		}
	}
	agentTool := r.newAgentTool(subagentAllowed, r.Skills, opts.SubagentObserver, opts.RestrictSubagentContexts)
	if !excluded[models.AgentToolName] {
		subagentAllowed[models.AgentToolName] = agentTool
	}
	toolsByName[models.AgentToolName] = agentTool

	instructions := slices.Clone(r.Instructions)
	instructions = append(instructions, opts.ExtraInstructions...)

	return r.buildCoreAgent(tool.SortedListFromMap(toolsByName), instructions)
}

func (r *Runtime) buildCoreAgent(tools []*tool.Tool, instructions []string) *core.Agent {
	var maxMsgs, maxSteps int
	if r.Settings != nil {
		maxMsgs = r.Settings.MaxMessagesBeforeUserPrompt
		maxSteps = r.Settings.MaxStepsAfterUserPrompt
	}
	var ctxStore core.ContextStore
	if r.Store != nil {
		ctxStore = r.Store
	}
	return &core.Agent{
		Model:                       r.Model,
		Store:                       ctxStore,
		Tools:                       tools,
		Instructions:                instructions,
		MaxMessagesBeforeUserPrompt: maxMsgs,
		MaxStepsAfterUserPrompt:     maxSteps,
	}
}

type subagentContextStore struct {
	base       core.ContextStore
	preloadID  string
	preloadMsg []models.Message
	parentCtx  context.Context
	saved      atomic.Bool
}

func (s *subagentContextStore) LoadContext(contextId string) ([]models.Message, error) {
	if s.preloadID != "" && contextId == s.preloadID {
		return s.preloadMsg, nil
	}
	return s.base.LoadContext(contextId)
}

func (s *subagentContextStore) SaveContext(contextId string, messages []models.Message) error {
	if err := s.base.SaveContext(contextId, messages); err != nil {
		return err
	}
	s.saved.Store(true)
	core.AllowTurnContext(s.parentCtx, contextId)
	return nil
}

func (r *Runtime) newAgentTool(
	allowedTools map[string]*tool.Tool,
	allowedSkills *skill.Skills,
	observer builtin.TurnObserver,
	restrictContexts bool,
) *tool.Tool {
	return builtin.Agent(func(ctx context.Context, contextId string, toolNames, skillPaths []string, prompt string) (*builtin.SubagentTurn, error) {
		var preloaded []models.Message
		if contextId != "" {
			if r.Store == nil {
				return nil, errors.New("context store is not configured")
			}
			// Check session/lineage scope before querying the store so
			// unauthorized callers cannot probe arbitrary context IDs.
			if restrictContexts && !core.IsTurnContextAllowed(ctx, contextId) {
				return nil, fmt.Errorf("context %q not found or not accessible", contextId)
			}
			msgs, err := r.Store.LoadContext(contextId)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) && !strings.Contains(err.Error(), "previous context") {
					return nil, fmt.Errorf("context %q not found", contextId)
				}
				return nil, fmt.Errorf("failed to load context %q: %w", contextId, err)
			}
			preloaded = msgs
		}

		subTools := make(map[string]*tool.Tool, len(toolNames))
		hasA2a := false
		for _, name := range toolNames {
			subTool, ok := allowedTools[name]
			if !ok {
				return nil, fmt.Errorf("tool %s not found", name)
			}
			subTools[name] = subTool
			if strings.HasPrefix(name, a2a.ToolPrefix) {
				hasA2a = true
			}
		}

		subSkills, err := allowedSkills.Subset(skillPaths)
		if err != nil {
			return nil, err
		}

		// Re-scope the agent tool when delegated so nested subagents cannot
		// escalate beyond their parent's allow-listed tools, skills, or
		// conversation lineage.
		if _, ok := subTools[models.AgentToolName]; ok {
			subTools[models.AgentToolName] = r.newAgentTool(subTools, subSkills, observer, true)
		}

		instructions := subSkills.BuildInstructions()
		if hasA2a {
			if s := r.A2aClients.BuildInstructions(); s != "" {
				instructions = append(instructions, s)
			}
		}

		subAgent := r.buildCoreAgent(tool.SortedListFromMap(subTools), instructions)
		var subStore *subagentContextStore
		if r.Store != nil {
			subStore = &subagentContextStore{
				base:       r.Store,
				preloadID:  contextId,
				preloadMsg: preloaded,
				parentCtx:  ctx,
			}
			subAgent.Store = subStore
		}
		ctxID, stream := subAgent.Run(ctx, contextId, prompt)
		return &builtin.SubagentTurn{
			Events: stream,
			ContextId: func() string {
				if subStore != nil && subStore.saved.Load() {
					return ctxID
				}
				return ""
			},
		}, nil
	}, observer)
}

func (r *Runtime) logf(format string, args ...any) {
	if r.logFn != nil {
		r.logFn(fmt.Sprintf(format, args...))
	}
}

// Close releases resources held by the runtime, including outbound A2A/MCP
// clients, background cleanup tasks, and any open debug log file.
func (r *Runtime) Close() {
	if r == nil {
		return
	}
	r.bgWg.Wait()
	if r.A2aClients != nil {
		r.A2aClients.Close()
	}
	if r.McpClients != nil {
		r.McpClients.Close()
	}
	if r.Store != nil {
		if err := r.Store.Close(); err != nil {
			log.Warnf("failed to close sqlite store: %v", err)
		}
	}
	if r.ownsLog {
		_ = log.Close()
	}
}

// buildInstructions assembles the ordered system prompt sections from the user
// instruction file, discovered AGENTS.md files, skills, and A2A agent cards.
func buildInstructions(logFn func(string), instructionPath string, skills *skill.Skills, a2aClients *a2a.Clients) []string {
	var instructions []string
	if content := loadInstructionFile(logFn, instructionPath); content != "" {
		instructions = append(instructions, content)
	}
	if s := agentsmd.Load(logFn, "."); s != "" {
		instructions = append(instructions, s)
	}
	instructions = append(instructions, skills.BuildInstructions()...)
	if s := a2aClients.BuildInstructions(); s != "" {
		instructions = append(instructions, s)
	}
	return instructions
}

func loadInstructionFile(logFn func(string), path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Warnf("load instructions from %s error: %v", path, err)
		}
		return ""
	}
	content := strings.TrimSpace(string(data))
	if content == "" {
		return ""
	}
	if logFn != nil {
		logFn(fmt.Sprintf("loaded %s\n", path))
	}
	return content
}

func removeOldContexts(st *store.Store, contextTtl time.Duration) {
	if st == nil || contextTtl <= 0 {
		return
	}
	removed, err := st.RemoveOldContexts(contextTtl)
	if err != nil {
		log.Warnf("failed to remove old contexts: %v", err)
		return
	}
	if removed > 0 {
		log.Infof("removed %d old context(s)", removed)
	}
}

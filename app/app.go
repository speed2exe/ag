// Package app initializes the shared agent Runtime used by both the CLI
// (cmd/cli) and A2A server (cmd/a2a) entrypoints.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/a2a"
	"github.com/speed2exe/ag/tool/builtin"
	"github.com/speed2exe/ag/tool/mcp"
	"github.com/speed2exe/ag/tool/skill"
)

func init() {
	slog.SetDefault(slog.New(slog.DiscardHandler))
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
	logFile *os.File
}

// Init initializes logging, SQLite store, LLM client, skills, outbound A2A and
// MCP clients, and system instructions, returning a ready Runtime. If logFn is
// non-nil, human-readable startup messages are sent to it (serialized across
// concurrent init goroutines).
func Init(ctx context.Context, settings *setting.Settings, logFn func(string)) (rt *Runtime, retErr error) {
	if settings == nil {
		return nil, errors.New("settings cannot be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if logFn != nil {
		var logMu sync.Mutex
		raw := logFn
		logFn = func(msg string) {
			logMu.Lock()
			defer logMu.Unlock()
			raw(msg)
		}
	}
	rt = &Runtime{
		Settings: settings,
		logFn:    logFn,
	}
	defer func() {
		if retErr != nil {
			rt.Close()
		}
	}()

	if settings.LoggingEnabled {
		if err := os.MkdirAll(filepath.Dir(settings.LogFilePath), 0o700); err != nil {
			return nil, fmt.Errorf("failed to create log directory: %w", err)
		}
		f, err := os.OpenFile(settings.LogFilePath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("failed to open log file: %w", err)
		}
		rt.logFile = f
		slog.SetDefault(slog.New(slog.NewTextHandler(f, nil)))
	}

	var err error
	rt.Store, err = store.Open(settings.DBPath)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize sqlite store: %w", err)
	}

	rt.Model, err = llm.New(settings)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize LLM client: %w", err)
	}

	var initWg sync.WaitGroup
	initWg.Go(func() { rt.Skills = skill.New(rt.logFn, settings.SkillPaths, settings.PreloadSkillPaths) })
	initWg.Go(func() { rt.A2aClients = a2a.New(ctx, rt.logFn, settings.A2aUrls) })
	initWg.Go(func() { rt.McpClients = mcp.New(ctx, rt.logFn, settings.McpConfPaths) })
	if settings.ContextTtl > 0 {
		initWg.Go(func() {
			removed, err := rt.Store.RemoveOldContexts(settings.ContextTtl)
			if err != nil {
				slog.Warn("failed to remove old contexts", "err", err)
			} else if removed > 0 {
				slog.Info("removed old contexts", "count", removed)
			}
		})
	}
	initWg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rt.Instructions = rt.buildInstructions()

	return rt, nil
}

// NewAgent builds a core.Agent wired with built-in, MCP, A2A, and any extra
// tools and instructions, with isolated recursive subagent delegation.
func (r *Runtime) NewAgent(opts AgentOptions) *core.Agent {
	allTools := slices.Concat(
		[]*tool.Tool{builtin.Bash(), builtin.Lua(), builtin.Compact(core.RequestCompact)},
		r.McpClients.Tools(),
		r.A2aClients.Tools(),
		opts.ExtraTools,
	)
	toolsByName := make(map[string]*tool.Tool, len(allTools))
	for _, t := range allTools {
		if t == nil {
			continue
		}
		if _, exists := toolsByName[t.Name]; exists {
			r.logf("warning: tool %s already exists, skipping\n", t.Name)
			continue
		}
		toolsByName[t.Name] = t
	}
	if _, exists := toolsByName[models.AgentToolName]; exists {
		r.logf("warning: tool %s collides with built-in agent tool, replacing\n", models.AgentToolName)
	}

	subagentAllowed := maps.Clone(toolsByName)
	agentTool := r.newAgentTool(subagentAllowed, r.Skills, opts.SubagentObserver, opts.RestrictSubagentContexts)
	toolsByName[models.AgentToolName] = agentTool
	subagentAllowed[models.AgentToolName] = agentTool
	for _, name := range opts.SubagentExcludedTools {
		delete(subagentAllowed, name)
	}

	instructions := slices.Concat(r.Instructions, opts.ExtraInstructions)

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

func (r *Runtime) logf(format string, args ...any) {
	if r.logFn != nil {
		r.logFn(fmt.Sprintf(format, args...))
	}
}

// Close releases resources held by the runtime, including outbound A2A/MCP
// clients, SQLite store, and any open debug log file.
func (r *Runtime) Close() {
	if r == nil {
		return
	}
	r.A2aClients.Close()
	r.McpClients.Close()
	if err := r.Store.Close(); err != nil {
		slog.Warn("failed to close sqlite store", "err", err)
	}
	if r.logFile != nil {
		slog.SetDefault(slog.New(slog.DiscardHandler))
		_ = r.logFile.Close()
		r.logFile = nil
	}
}

// buildInstructions assembles the ordered system prompt sections from the user
// instruction file, discovered AGENTS.md files, skills, and A2A agent cards.
func (r *Runtime) buildInstructions() []string {
	var instructions []string
	if content := r.loadInstructionFile(r.Settings.InstructionPath); content != "" {
		instructions = append(instructions, content)
	}
	if s := r.loadAgentsMD(); s != "" {
		instructions = append(instructions, s)
	}
	instructions = append(instructions, r.Skills.BuildInstructions()...)
	if s := r.A2aClients.BuildInstructions(); s != "" {
		instructions = append(instructions, s)
	}
	return instructions
}

func (r *Runtime) loadInstructionFile(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("load instructions error", "path", path, "err", err)
		}
		return ""
	}
	content := strings.TrimSpace(string(data))
	if content == "" {
		return ""
	}
	r.logf("loaded %s\n", path)
	return content
}

// loadAgentsMD discovers and concatenates all AGENTS.md files from the nearest
// .git root down to the working directory (or only "." if no .git root is found),
// outermost-first.
func (r *Runtime) loadAgentsMD() string {
	const filename = "AGENTS.md"
	dirs := []string{"."}
	if abs, err := filepath.Abs("."); err == nil {
		dirs = []string{abs}
		for cur, walked := abs, []string(nil); ; {
			walked = append(walked, cur)
			if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
				slices.Reverse(walked)
				dirs = walked
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	var sections []string
	for _, d := range dirs {
		if content := r.loadInstructionFile(filepath.Join(d, filename)); content != "" {
			sections = append(sections, content)
		}
	}
	if len(sections) == 0 {
		return ""
	}
	return "The following project instructions come from " + filename + " files found in this project:\n\n" + strings.Join(sections, "\n\n")
}

func (r *Runtime) newAgentTool(
	allowedTools map[string]*tool.Tool,
	allowedSkills *skill.Skills,
	observer builtin.TurnObserver,
	restrictContexts bool,
) *tool.Tool {
	return builtin.Agent(func(ctx context.Context, contextId string, toolNames, skillPaths []string, prompt string) (*builtin.SubagentTurn, error) {
		if err := r.validateSubagentContext(ctx, contextId, restrictContexts); err != nil {
			return nil, err
		}

		subTools := make(map[string]*tool.Tool, len(toolNames))
		for _, name := range toolNames {
			subTool, ok := allowedTools[name]
			if !ok {
				return nil, fmt.Errorf("tool %s not found", name)
			}
			subTools[name] = subTool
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
		if slices.ContainsFunc(toolNames, func(name string) bool { return strings.HasPrefix(name, a2a.ToolPrefix) }) {
			if s := r.A2aClients.BuildInstructions(); s != "" {
				instructions = append(instructions, s)
			}
		}

		subAgent := r.buildCoreAgent(tool.SortedListFromMap(subTools), instructions)
		stream, nextCtxID := subAgent.Run(ctx, contextId, prompt)
		return &builtin.SubagentTurn{
			Events:    stream,
			ContextId: nextCtxID,
		}, nil
	}, observer)
}

func (r *Runtime) validateSubagentContext(ctx context.Context, contextId string, restrictContexts bool) error {
	if contextId == "" {
		return nil
	}
	if r.Store == nil {
		return errors.New("context store is not configured")
	}
	// Check session/lineage scope before querying the store so
	// unauthorized callers cannot probe arbitrary context IDs.
	if restrictContexts && !core.IsTurnContextAllowed(ctx, contextId) {
		return fmt.Errorf("context %q not found or not accessible", contextId)
	}
	if _, err := r.Store.LoadContext(contextId); err != nil {
		if errors.Is(err, store.ErrContextNotFound) {
			return fmt.Errorf("context %q not found", contextId)
		}
		return fmt.Errorf("failed to load context %q: %w", contextId, err)
	}
	return nil
}

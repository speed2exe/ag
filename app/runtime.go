// Package app initializes the shared agent Runtime and implements the streaming
// agentic turn engine, context compaction, and isolated subagent delegation used
// by both the CLI (cmd/cli) and A2A server (cmd/a2a) entrypoints.
package app

import (
	"cmp"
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

	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/skill"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/a2a"
	"github.com/speed2exe/ag/tool/builtin"
	"github.com/speed2exe/ag/tool/mcp"
)

// AgentOptions customizes an Agent constructed from a Runtime.
type AgentOptions struct {
	// ExtraTools are registered alongside built-in, MCP, and A2A tools.
	ExtraTools []*tool.Tool
	// ExtraInstructions are appended after Runtime.Instructions.
	ExtraInstructions []string
	// SubagentObserver optionally observes subagent streaming events (e.g. for CLI rendering).
	SubagentObserver TurnObserver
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
	Settings *setting.Settings
	Skills   *skill.Skills
	Store    *store.Store

	model        llm.Model
	a2aClients   *a2a.Clients
	mcpClients   *mcp.Clients
	luaFuncs     *builtin.LuaFuncs
	instructions []string
	logFn        func(string)
	logFile      *os.File
	prevLogger   *slog.Logger
	closeOnce    sync.Once
}

// Init initializes logging, SQLite store, LLM client, skills, outbound A2A and
// MCP clients, and system instructions, returning a ready Runtime. If logFn is
// non-nil, human-readable startup messages are sent to it (serialized across
// concurrent init goroutines).
func Init(ctx context.Context, settings *setting.Settings, logFn func(string)) (_ *Runtime, retErr error) {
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
	rt := &Runtime{
		Settings: settings,
		logFn:    logFn,
	}
	defer func() {
		if retErr != nil {
			rt.Close()
		}
	}()

	if settings.LoggingEnabled {
		if err := rt.openLogFile(settings.LogFilePath); err != nil {
			return nil, err
		}
	}

	var err error
	rt.Store, err = store.Open(settings.DBPath)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize sqlite store: %w", err)
	}

	rt.model, err = newModel(settings.LLM)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize LLM client: %w", err)
	}

	var initWg sync.WaitGroup
	initWg.Go(func() { rt.Skills = skill.New(rt.logFn, settings.SkillPaths, settings.PreloadSkillPaths) })
	initWg.Go(func() { rt.a2aClients = a2a.New(ctx, rt.logFn, settings.A2aUrls) })
	initWg.Go(func() { rt.mcpClients = mcp.New(ctx, rt.logFn, settings.McpConfPaths) })
	initWg.Go(func() { rt.luaFuncs = builtin.LoadLuaFuncs(ctx, rt.logFn, settings.LuaFuncDir) })
	if settings.ContextTtl > 0 {
		initWg.Go(rt.removeOldContexts)
	}
	initWg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	rt.instructions = slices.DeleteFunc(slices.Concat(
		[]string{rt.loadInstructionFile(settings.InstructionPath), rt.loadAgentsMD()},
		rt.Skills.BuildInstructions(),
		[]string{rt.a2aClients.BuildInstructions(), rt.luaFuncs.BuildInstructions()},
	), func(s string) bool { return s == "" })

	return rt, nil
}

// openLogFile makes the file at path the default slog output until Close.
func (r *Runtime) openLogFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("failed to create log directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("failed to open log file: %w", err)
	}
	r.logFile = f
	r.prevLogger = slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(f, nil)))
	return nil
}

func (r *Runtime) removeOldContexts() {
	removed, err := r.Store.RemoveOldContexts(r.Settings.ContextTtl)
	if err != nil {
		slog.Warn("failed to remove old contexts", "err", err)
	} else if removed > 0 {
		slog.Info("removed old contexts", "count", removed)
	}
}

// NewAgent builds an Agent wired with built-in, MCP, A2A, and any extra
// tools and instructions, with isolated recursive subagent delegation.
func (r *Runtime) NewAgent(opts AgentOptions) *Agent {
	allTools := slices.Concat(
		[]*tool.Tool{builtin.Bash(), builtin.Lua(r.luaFuncs.PackagePath()), compactTool()},
		opts.ExtraTools,
		r.luaFuncs.Tools(),
		r.a2aClients.Tools(),
		r.mcpClients.Tools(),
	)
	toolsByName := make(map[string]*tool.Tool, len(allTools)+1)
	for _, t := range allTools {
		if t == nil {
			continue
		}
		if _, exists := toolsByName[t.Name]; exists || t.Name == models.AgentToolName {
			r.logf("warning: tool %s already exists, skipping\n", t.Name)
			continue
		}
		toolsByName[t.Name] = t
	}

	subagentAllowed := maps.Clone(toolsByName)
	for _, name := range opts.SubagentExcludedTools {
		delete(subagentAllowed, name)
	}
	toolsByName[models.AgentToolName] = r.newAgentTool(subagentConfig{
		allowedTools:     subagentAllowed,
		allowedSkills:    r.Skills,
		observer:         opts.SubagentObserver,
		restrictContexts: opts.RestrictSubagentContexts,
		allowNested:      !slices.Contains(opts.SubagentExcludedTools, models.AgentToolName),
	})

	return r.buildAgent(toolsByName, slices.Concat(r.instructions, opts.ExtraInstructions))
}

func (r *Runtime) buildAgent(toolsByName map[string]*tool.Tool, instructions []string) *Agent {
	agent := &Agent{
		Model: r.model,
		Tools: slices.SortedFunc(maps.Values(toolsByName), func(a, b *tool.Tool) int {
			return cmp.Compare(a.Name, b.Name)
		}),
		Instructions: instructions,
	}
	if r.Settings != nil {
		agent.MaxMessagesBeforeUserPrompt = r.Settings.MaxMessagesBeforeUserPrompt
		agent.MaxStepsAfterUserPrompt = r.Settings.MaxStepsAfterUserPrompt
		agent.MaxContextTokens = r.Settings.MaxContextTokens
		agent.CompactReminderTokens = r.Settings.CompactReminderTokens
	}
	if r.Store != nil {
		agent.Store = r.Store
	}
	return agent
}

// instructionsForTools returns any runtime-owned tool instructions (such as
// remote A2A agent cards) required by the selected tool set.
func (r *Runtime) instructionsForTools(selected map[string]*tool.Tool) []string {
	if slices.ContainsFunc(r.a2aClients.Tools(), func(t *tool.Tool) bool {
		return selected[t.Name] == t
	}) {
		if s := r.a2aClients.BuildInstructions(); s != "" {
			return []string{s}
		}
	}
	return nil
}

func (r *Runtime) logf(format string, args ...any) {
	if r.logFn != nil {
		r.logFn(fmt.Sprintf(format, args...))
	}
}

// Close releases resources held by the runtime, including outbound A2A/MCP
// clients, SQLite store, and any open debug log file. Close is safe to call
// multiple times.
func (r *Runtime) Close() {
	if r == nil {
		return
	}
	r.closeOnce.Do(func() {
		r.a2aClients.Close()
		r.mcpClients.Close()
		if err := r.Store.Close(); err != nil {
			slog.Warn("failed to close sqlite store", "err", err)
		}
		if r.logFile != nil {
			slog.SetDefault(r.prevLogger)
			r.prevLogger = nil
			_ = r.logFile.Close()
			r.logFile = nil
		}
	})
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
	if cwd, err := os.Getwd(); err == nil {
		dirs = []string{cwd}
		var walked []string
		for cur, prev := cwd, ""; cur != prev; prev, cur = cur, filepath.Dir(cur) {
			walked = append(walked, cur)
			if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
				slices.Reverse(walked)
				dirs = walked
				break
			}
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

func newModel(cfg setting.LLMSettings) (llm.Model, error) {
	switch cfg.Provider {
	case setting.LLMProviderAnthropic:
		return llm.NewAnthropic(cfg.AnthropicAPIKey, cfg.AnthropicBaseURL, cfg.AnthropicModel), nil
	case setting.LLMProviderOpenAI:
		return llm.NewOpenAI(cfg.OpenAIAPIKey, cfg.OpenAIBaseURL, cfg.OpenAIModel), nil
	case setting.LLMProviderGemini:
		return llm.NewGemini(cfg.GeminiAPIKey, cfg.GeminiBaseURL, cfg.GeminiModel)
	default:
		return nil, fmt.Errorf("unsupported llm provider: %s", cfg.Provider)
	}
}

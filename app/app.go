// Package app initializes the shared agent Runtime used by both the CLI
// (cmd/cli) and A2A server (cmd/a2a) entrypoints.
package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/speed2exe/ag/agentsmd"
	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/log"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/state"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/a2a"
	"github.com/speed2exe/ag/tool/builtin"
	"github.com/speed2exe/ag/tool/mcp"
	"github.com/speed2exe/ag/tool/skill"
)

// Runtime bundles initialized agent dependencies shared by CLI and server binaries.
type Runtime struct {
	Settings     *setting.Settings
	Model        llm.Model
	Skills       *skill.Skills
	A2aClients   *a2a.Clients
	McpClients   *mcp.Clients
	ToolsByName  map[string]*tool.Tool
	Tools        []*tool.Tool
	Store        *store.Store
	Instructions []string

	bgWg sync.WaitGroup
}

// Init initializes logging, LLM client, skills, outbound A2A clients, tools,
// context store, and instructions, returning a Runtime and a context carrying state.State.
func Init(ctx context.Context, p *printer.Printer, settings *setting.Settings) (*Runtime, context.Context, error) {
	var (
		ok bool
		st *store.Store
	)
	defer func() {
		if ok {
			return
		}
		if st != nil {
			_ = st.Close()
		}
		_ = log.Close()
	}()

	if settings.LoggingEnabled {
		if err := log.Init(settings.LogFilePath); err != nil {
			return nil, ctx, fmt.Errorf("failed to initialize log: %w", err)
		}
	}

	var err error
	st, err = store.Open(settings.DBPath)
	if err != nil {
		return nil, ctx, fmt.Errorf("failed to initialize sqlite store: %w", err)
	}

	model, err := llm.New(settings)
	if err != nil {
		return nil, ctx, fmt.Errorf("failed to initialize LLM client: %w", err)
	}

	var (
		skills     *skill.Skills
		a2aClients *a2a.Clients
		mcpClients *mcp.Clients
		initWg     sync.WaitGroup
	)
	initWg.Go(func() { skills = skill.New(settings, p.Log) })
	initWg.Go(func() { a2aClients = a2a.New(ctx, p.Log, settings.A2aUrls) })
	initWg.Go(func() { mcpClients = mcp.New(ctx, p.Log, settings.McpConfPaths) })
	initWg.Wait()

	toolsByName := BuildTools(p, mcpClients, a2aClients)

	rt := &Runtime{
		Settings:     settings,
		Model:        model,
		Skills:       skills,
		A2aClients:   a2aClients,
		McpClients:   mcpClients,
		ToolsByName:  toolsByName,
		Tools:        tool.SortedListFromMap(toolsByName),
		Store:        st,
		Instructions: BuildInstructions(p, settings, skills, a2aClients),
	}
	rt.bgWg.Go(func() {
		RemoveOldContexts(st, settings.ContextTtl)
	})

	ok = true
	return rt, state.WithState(ctx, rt.NewState(p)), nil
}

// NewState constructs a *state.State backed by this Runtime and the given Printer.
// Both CLI initialization and per-request A2A server executions use this helper
// so all State fields stay populated from a single source of truth.
func (r *Runtime) NewState(p *printer.Printer) *state.State {
	return &state.State{
		Printer:     p,
		Settings:    r.Settings,
		Llm:         r.Model,
		ToolsByName: r.ToolsByName,
		Skills:      r.Skills,
		A2a:         r.A2aClients,
		Store:       r.Store,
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
	_ = log.Close()
}

// BuildTools registers all built-in tools alongside configured MCP and A2A tools.
// Duplicate tool names are skipped with a warning logged to p.
func BuildTools(p *printer.Printer, mcpClients *mcp.Clients, a2aClients *a2a.Clients) map[string]*tool.Tool {
	res := make(map[string]*tool.Tool)
	addTools := func(tools []*tool.Tool) {
		for _, t := range tools {
			if _, exists := res[t.Name]; exists {
				p.Log(fmt.Sprintf("warning: tool %s already exists, skipping\n", t.Name))
				continue
			}
			res[t.Name] = t
		}
	}
	addTools([]*tool.Tool{
		builtin.Bash(),
		builtin.Agent(),
		builtin.Lua(),
		builtin.Compact(),
	})
	addTools(mcpClients.Tools())
	addTools(a2aClients.Tools())
	return res
}

// BuildInstructions assembles the ordered system prompt sections from the user
// instruction file, discovered AGENTS.md files, skills, and A2A agent cards.
func BuildInstructions(p *printer.Printer, settings *setting.Settings, skills *skill.Skills, a2aClients *a2a.Clients) []string {
	var instructions []string
	if content := loadInstructionFile(p, settings.InstructionPath); content != "" {
		instructions = append(instructions, content)
	}
	if s := agentsmd.Load(p.Log, "."); s != "" {
		instructions = append(instructions, s)
	}
	instructions = append(instructions, skills.BuildInstructions()...)
	if s := a2aClients.BuildInstructions(); s != "" {
		instructions = append(instructions, s)
	}
	return instructions
}

func loadInstructionFile(p *printer.Printer, path string) string {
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
	p.Log(fmt.Sprintf("loaded %s\n", path))
	return content
}

// RemoveOldContexts deletes persisted contexts older than contextTtl from st.
func RemoveOldContexts(st *store.Store, contextTtl time.Duration) {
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

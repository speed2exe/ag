// Package state carries request-scoped runtime dependencies inside a
// context.Context.
//
// core.GenerateStream and built-in tools (such as agent and compact) read
// runtime dependencies from State via GetState. Callers must attach a State
// with WithState before calling core.GenerateStream. Subagents isolate
// themselves by shallow-copying State and replacing scoped maps (ToolsByName,
// Skills) rather than mutating a shared parent State.
package state

import (
	"context"

	"github.com/speed2exe/ag/llm"
	"github.com/speed2exe/ag/printer"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/a2a"
	"github.com/speed2exe/ag/tool/skill"
)

type stateKey struct{}

// State holds the runtime dependencies for an agent execution context.
type State struct {
	Printer     *printer.Printer
	Settings    *setting.Settings
	Llm         llm.Model
	ToolsByName map[string]*tool.Tool
	Skills      *skill.Skills
	A2a         *a2a.Clients
	CtxStore    *store.CtxStore
}

// WithState returns a derived context carrying s.
func WithState(ctx context.Context, s *State) context.Context {
	return context.WithValue(ctx, stateKey{}, s)
}

// GetState extracts the *State attached by WithState, or nil if absent.
func GetState(ctx context.Context) *State {
	s, _ := ctx.Value(stateKey{}).(*State)
	return s
}

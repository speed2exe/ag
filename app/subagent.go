package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/store"
	"github.com/speed2exe/ag/tool"
	"github.com/speed2exe/ag/tool/a2a"
	"github.com/speed2exe/ag/tool/builtin"
	"github.com/speed2exe/ag/tool/skill"
)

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

func filterSubagentTools(toolsByName map[string]*tool.Tool, excludedNames []string) (allowed map[string]*tool.Tool, agentExcluded bool) {
	if len(excludedNames) == 0 {
		return toolsByName, false
	}
	excluded := make(map[string]bool, len(excludedNames))
	for _, name := range excludedNames {
		excluded[name] = true
	}
	allowed = make(map[string]*tool.Tool, len(toolsByName))
	for name, t := range toolsByName {
		if !excluded[name] {
			allowed[name] = t
		}
	}
	return allowed, excluded[models.AgentToolName]
}

func (r *Runtime) newAgentTool(
	allowedTools map[string]*tool.Tool,
	allowedSkills *skill.Skills,
	observer builtin.TurnObserver,
	restrictContexts bool,
) *tool.Tool {
	return builtin.Agent(func(ctx context.Context, contextId string, toolNames, skillPaths []string, prompt string) (*builtin.SubagentTurn, error) {
		preloaded, err := r.preloadSubagentContext(ctx, contextId, restrictContexts)
		if err != nil {
			return nil, err
		}

		subTools, hasA2a, err := selectSubagentTools(allowedTools, toolNames)
		if err != nil {
			return nil, err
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

func (r *Runtime) preloadSubagentContext(ctx context.Context, contextId string, restrictContexts bool) ([]models.Message, error) {
	if contextId == "" {
		return nil, nil
	}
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
		if errors.Is(err, store.ErrContextNotFound) {
			return nil, fmt.Errorf("context %q not found", contextId)
		}
		return nil, fmt.Errorf("failed to load context %q: %w", contextId, err)
	}
	return msgs, nil
}

func selectSubagentTools(allowedTools map[string]*tool.Tool, toolNames []string) (map[string]*tool.Tool, bool, error) {
	subTools := make(map[string]*tool.Tool, len(toolNames))
	hasA2a := false
	for _, name := range toolNames {
		subTool, ok := allowedTools[name]
		if !ok {
			return nil, false, fmt.Errorf("tool %s not found", name)
		}
		subTools[name] = subTool
		if strings.HasPrefix(name, a2a.ToolPrefix) {
			hasA2a = true
		}
	}
	return subTools, hasA2a, nil
}

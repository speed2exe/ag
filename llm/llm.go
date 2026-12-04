// Package llm defines the provider-agnostic Model interface and factory for
// streaming LLM generations across Anthropic, OpenAI, and Gemini.
package llm

import (
	"context"
	"fmt"

	"github.com/speed2exe/ag/llm/anthropic"
	"github.com/speed2exe/ag/llm/gemini"
	"github.com/speed2exe/ag/llm/openai"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/setting"
	"github.com/speed2exe/ag/tool"
)

// Model abstracts a streaming LLM provider.
//
// GenerateStream initiates a model generation for the given system instructions,
// available tools, and conversation history, returning a channel of streaming
// models.Event values. The returned channel is closed when the turn finishes
// or ctx is cancelled. Provider and transport errors are emitted on the channel
// as *models.OutputErr events.
//
// Callers must expand any *models.ContextId entries (via store.Store.LoadContext)
// before calling GenerateStream; providers panic on *models.ContextId or
// unknown models.Message types.
type Model interface {
	GenerateStream(
		ctx context.Context,
		instructions []string,
		tools []*tool.Tool,
		messages []models.Message,
	) <-chan models.Event
}

// New constructs the Model configured by s.LlmProvider.
func New(s *setting.Settings) (Model, error) {
	if s == nil {
		return nil, fmt.Errorf("settings cannot be nil")
	}
	switch s.LlmProvider {
	case setting.LlmProviderAnthropic:
		return anthropic.New(s), nil
	case setting.LlmProviderOpenAI:
		return openai.New(s), nil
	case setting.LlmProviderGemini:
		c, err := gemini.New(s)
		if err != nil {
			return nil, fmt.Errorf("failed to create gemini client: %w", err)
		}
		return c, nil
	default:
		return nil, fmt.Errorf("unsupported llm provider: %s", s.LlmProvider)
	}
}

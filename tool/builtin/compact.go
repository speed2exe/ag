package builtin

import (
	"context"
	"errors"

	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/core"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// Compact returns the built-in conversation compaction tool, which schedules
// on-demand history summarization via core.RequestCompact.
func Compact() *tool.Tool {
	return tool.NewJSONTool(
		consts.CompactToolName,
		`Compact the conversation history into a summary to reduce context size. Use this when the context becomes long or noisy (e.g., after finishing a subtask or accumulating large tool outputs), or when the user asks to compact the conversation.`,
		func(ctx context.Context, input *models.CompactInput) (*models.CompactOutput, error) {
			if !core.RequestCompact(ctx, input.Instructions) {
				return nil, errors.New("no active conversation to compact")
			}
			return &models.CompactOutput{
				Compacted: true,
				Message:   "Conversation compaction scheduled; history will be compacted before the next turn.",
			}, nil
		},
	)
}

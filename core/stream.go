package core

import (
	"slices"
	"strings"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/store"
)

// toolCallExtractor collects streaming OutputFnCall and OutputFnArgs events
// from a single model turn into a models.ToolCalls batch.
type toolCallExtractor struct {
	currentCallId   string
	currentToolName string
	currentArgs     strings.Builder

	toolCalls *models.ToolCalls
}

func (t *toolCallExtractor) extract(event models.Event) {
	switch e := event.(type) {
	case *models.OutputFnCall:
		t.finalize()
		t.currentCallId = e.CallId
		t.currentToolName = e.Name
	case *models.OutputFnArgs:
		t.currentArgs.WriteString(e.Args)
	default:
		t.finalize()
	}
}

func (t *toolCallExtractor) finalize() {
	if t.currentCallId != "" && t.currentToolName != "" {
		args := t.currentArgs.String()
		if args == "" {
			// Some models (e.g. GLM) emit an empty arguments string for
			// tools that take no parameters, instead of "{}" like others do.
			// Default to an empty JSON object so downstream JSON decoding
			// does not fail and the call is not silently dropped.
			args = "{}"
		}
		t.toolCalls.Items = append(t.toolCalls.Items, &models.ToolCall{
			CallId: t.currentCallId,
			Name:   t.currentToolName,
			Args:   args,
		})
	}
	t.currentCallId = ""
	t.currentToolName = ""
	t.currentArgs.Reset()
}

// outputAccumulator coalesces consecutive OutputText and OutputReasoning chunks
// into AgentResponse and AgentReasoning messages.
type outputAccumulator struct {
	reasoning strings.Builder
	text      strings.Builder
	messages  []models.Message
}

func (o *outputAccumulator) collect(event models.Event) {
	switch e := event.(type) {
	case *models.OutputReasoning:
		if o.text.Len() > 0 {
			o.finalize()
		}
		o.reasoning.WriteString(e.Reasoning)
	case *models.OutputText:
		if o.reasoning.Len() > 0 {
			o.finalize()
		}
		o.text.WriteString(e.Text)
	default:
		o.finalize()
	}
}

func (o *outputAccumulator) finalize() {
	if o.text.Len() > 0 {
		o.messages = append(o.messages, &models.AgentResponse{Text: o.text.String()})
		o.text.Reset()
	}
	if o.reasoning.Len() > 0 {
		o.messages = append(o.messages, &models.AgentReasoning{Reasoning: o.reasoning.String()})
		o.reasoning.Reset()
	}
}

// contextRecorder records the messages of a conversation turn so they can be
// persisted to store.CtxStore and reloaded on subsequent turns.
type contextRecorder struct {
	outputAccumulator
	store *store.CtxStore
}

func (c *contextRecorder) record(event models.Event) {
	if e, ok := event.(*models.Compacted); ok {
		// Discard any output accumulated from summarization before replacing messages.
		c.outputAccumulator = outputAccumulator{messages: slices.Clone(e.Messages)}
		return
	}
	c.collect(event)
	switch e := event.(type) {
	case *models.OutputErr, *models.ToolCalls:
		c.messages = append(c.messages, e.(models.Message))
	}
}

func (c *contextRecorder) saveToStore(ctxId string) error {
	c.finalize()
	return c.store.Save(ctxId, c.messages)
}

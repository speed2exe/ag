package core

import (
	"cmp"
	"strings"

	"github.com/speed2exe/ag/models"
)

// stepCollector coalesces streaming events from a single model step into:
//   - AgentResponse, AgentReasoning, and interleaved OutputErr messages,
//   - collected tool calls for the step, and
//   - the latest reported input token count.
type stepCollector struct {
	reasoning       strings.Builder
	text            strings.Builder
	messages        []models.Message
	currentCallId   string
	currentToolName string
	currentArgs     strings.Builder
	toolCalls       []*models.ToolCall
	inputTokens     int
	hasErr          bool
}

func (c *stepCollector) collect(event models.Event) {
	switch e := event.(type) {
	case *models.OutputFnCall:
		c.flushOutput()
		c.flushToolCall()
		c.currentCallId = e.CallId
		c.currentToolName = e.Name
	case *models.OutputFnArgs:
		if c.currentCallId != "" {
			c.currentArgs.WriteString(e.Args)
		}
	case *models.OutputReasoning:
		c.flushToolCall()
		c.flushText()
		c.reasoning.WriteString(e.Reasoning)
	case *models.OutputText:
		c.flushToolCall()
		c.flushReasoning()
		c.text.WriteString(e.Text)
	case *models.OutputErr:
		c.flushOutput()
		c.discardToolCall()
		c.messages = append(c.messages, e)
		c.hasErr = true
	case *models.TokenUsage:
		if e.InputTokens > 0 {
			c.inputTokens = e.InputTokens
		}
	}
}

func (c *stepCollector) finalize() {
	c.flushOutput()
	c.flushToolCall()
}

func (c *stepCollector) flushOutput() {
	c.flushText()
	c.flushReasoning()
}

func (c *stepCollector) flushText() {
	if c.text.Len() == 0 {
		return
	}
	c.messages = append(c.messages, &models.AgentResponse{Text: c.text.String()})
	c.text.Reset()
}

func (c *stepCollector) flushReasoning() {
	if c.reasoning.Len() == 0 {
		return
	}
	c.messages = append(c.messages, &models.AgentReasoning{Reasoning: c.reasoning.String()})
	c.reasoning.Reset()
}

func (c *stepCollector) flushToolCall() {
	if c.currentCallId != "" && c.currentToolName != "" {
		// Some models (e.g. GLM) emit an empty arguments string for tools that
		// take no parameters instead of "{}". Default to an empty JSON object so
		// downstream JSON decoding does not fail and the call is not dropped.
		args := cmp.Or(strings.TrimSpace(c.currentArgs.String()), "{}")
		c.toolCalls = append(c.toolCalls, &models.ToolCall{
			CallId: c.currentCallId,
			Name:   c.currentToolName,
			Args:   args,
		})
	}
	c.discardToolCall()
}

func (c *stepCollector) discardToolCall() {
	c.currentCallId = ""
	c.currentToolName = ""
	c.currentArgs.Reset()
}

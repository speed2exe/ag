package core

import (
	"cmp"
	"strings"

	"github.com/speed2exe/ag/models"
)

// stepCollector coalesces streaming events from a single model step into:
//   - AgentResponse, AgentReasoning, and interleaved OutputErr messages, and
//   - collected tool calls for the step.
type stepCollector struct {
	buf         strings.Builder
	isReasoning bool
	messages    []models.Message
	currentTool *models.ToolCall
	currentArgs strings.Builder
	toolCalls   []*models.ToolCall
	hasErr      bool
}

func (c *stepCollector) collect(event models.Event) {
	switch e := event.(type) {
	case *models.OutputFnCall:
		c.flushBuf()
		c.flushToolCall(true)
		if e.CallId != "" && e.Name != "" {
			c.currentTool = &models.ToolCall{CallId: e.CallId, Name: e.Name}
		}
	case *models.OutputFnArgs:
		if c.currentTool != nil {
			c.currentArgs.WriteString(e.Args)
		}
	case *models.OutputReasoning:
		c.flushToolCall(true)
		c.writeOutput(true, e.Reasoning)
	case *models.OutputText:
		c.flushToolCall(true)
		c.writeOutput(false, e.Text)
	case *models.OutputErr:
		c.flushBuf()
		c.flushToolCall(false)
		c.messages = append(c.messages, e)
		c.hasErr = true
	}
}

func (c *stepCollector) finalize() {
	c.flushBuf()
	c.flushToolCall(true)
}

func (c *stepCollector) writeOutput(reasoning bool, s string) {
	if c.isReasoning != reasoning {
		c.flushBuf()
		c.isReasoning = reasoning
	}
	c.buf.WriteString(s)
}

func (c *stepCollector) flushBuf() {
	if c.buf.Len() == 0 {
		return
	}
	if c.isReasoning {
		c.messages = append(c.messages, &models.AgentReasoning{Reasoning: c.buf.String()})
	} else {
		c.messages = append(c.messages, &models.AgentResponse{Text: c.buf.String()})
	}
	c.buf.Reset()
}

func (c *stepCollector) flushToolCall(keep bool) {
	if keep && c.currentTool != nil {
		// Some models (e.g. GLM) emit an empty arguments string for tools that
		// take no parameters instead of "{}". Default to an empty JSON object so
		// downstream JSON decoding does not fail and the call is not dropped.
		c.currentTool.Args = cmp.Or(strings.TrimSpace(c.currentArgs.String()), "{}")
		c.toolCalls = append(c.toolCalls, c.currentTool)
	}
	c.currentTool = nil
	c.currentArgs.Reset()
}

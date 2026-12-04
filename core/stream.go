package core

import (
	"cmp"
	"strings"

	"github.com/speed2exe/ag/models"
)

// stepCollector coalesces streaming events from a single model step into:
//   - AgentResponse and AgentReasoning messages (for both model context and recorded history),
//   - interleaved OutputErr events (for recorded history),
//   - a batched models.ToolCalls value, and
//   - the latest reported input token count.
type stepCollector struct {
	reasoning       strings.Builder
	text            strings.Builder
	model           []models.Message
	recorded        []models.Message
	currentCallId   string
	currentToolName string
	currentArgs     strings.Builder
	toolCalls       models.ToolCalls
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
		c.flushOutput()
		c.currentArgs.WriteString(e.Args)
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
		c.recorded = append(c.recorded, e)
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
	c.recordMessage(&models.AgentResponse{Text: c.text.String()})
	c.text.Reset()
}

func (c *stepCollector) flushReasoning() {
	if c.reasoning.Len() == 0 {
		return
	}
	c.recordMessage(&models.AgentReasoning{Reasoning: c.reasoning.String()})
	c.reasoning.Reset()
}

func (c *stepCollector) recordMessage(msg models.Message) {
	c.model = append(c.model, msg)
	c.recorded = append(c.recorded, msg)
}

func (c *stepCollector) flushToolCall() {
	if c.currentCallId != "" && c.currentToolName != "" {
		// Some models (e.g. GLM) emit an empty arguments string for tools that
		// take no parameters instead of "{}". Default to an empty JSON object so
		// downstream JSON decoding does not fail and the call is not dropped.
		args := cmp.Or(strings.TrimSpace(c.currentArgs.String()), "{}")
		c.toolCalls.Items = append(c.toolCalls.Items, &models.ToolCall{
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

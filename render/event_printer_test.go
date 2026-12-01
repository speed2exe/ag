package render

import (
	"bytes"
	"context"
	"strings"
	"testing"

	xansi "github.com/charmbracelet/x/ansi"
	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/printer"
)

func TestEventPrinterTransitionsAndTokens(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var buf bytes.Buffer
	p := printer.New(ctx, &buf)
	ep := NewEventPrinter(p)

	ep.Print(&models.OutputReasoning{Reasoning: "plan"})
	ep.Print(&models.OutputFnCall{CallId: "1", Name: consts.BashToolName})
	ep.Print(&models.OutputFnArgs{Args: `{invalid-json`})
	ep.Print(&models.Compacted{})
	ep.Print(&models.TokenUsage{InputTokens: 10, InputTokensCached: 2, OutputTokens: 5, OutputTokensReasoning: 1})
	ep.Print(&models.ToolCalls{Items: []*models.ToolCall{{
		CallId: "2",
		Name:   consts.AgentToolName,
		Result: `{"total_input_tokens":7,"total_input_tokens_cached":1,"total_output_tokens":3,"total_output_tokens_reasoning":2,"last_response_text":"ok"}`,
	}}})
	ep.Print(&models.OutputText{Text: "hello world"})
	ep.FinishCurrentOutput()
	p.Flush()

	if ep.TotalInputTokens != 17 || ep.TotalInputTokensCached != 3 || ep.TotalOutputTokens != 8 || ep.TotalOutputTokensReasoning != 3 {
		t.Fatalf("unexpected token totals: in=%d cached=%d out=%d reasoning=%d",
			ep.TotalInputTokens, ep.TotalInputTokensCached, ep.TotalOutputTokens, ep.TotalOutputTokensReasoning)
	}
	out := xansi.Strip(buf.String())
	if !strings.Contains(out, "hello world") {
		t.Fatalf("expected rendered text in output, got %q", out)
	}
}

func TestRenderTextSafety(t *testing.T) {
	// Malformed leading quote should fall back cleanly to Markdown instead of erroring.
	out, err := RenderText(80, `"unclosed quote`)
	if err != nil {
		t.Fatalf("RenderText failed on leading quote: %v", err)
	}
	if !strings.Contains(xansi.Strip(out), "unclosed quote") {
		t.Fatalf("unexpected RenderText output: %q", out)
	}

	// Negative width should not panic or fail.
	if _, err := RenderText(-10, "**bold**"); err != nil {
		t.Fatalf("RenderText failed on negative width: %v", err)
	}
}

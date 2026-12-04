package builtin

import (
	"context"
	"encoding/json/v2"
	"errors"
	"testing"
	"time"

	"github.com/speed2exe/ag/models"
)

func TestLuaExecutionNestedTableAndPrint(t *testing.T) {
	luaTool := Lua()
	args, err := json.Marshal(models.LuaInput{
		Name: "nested.lua",
		Script: `
			io = nil
			print("hello", 42)

			local t = { leaf = "ok" }
			for i = 1, 25 do
				t = { child = t }
			end
			return t
		`,
	})
	if err != nil {
		t.Fatalf("marshal input: %v", err)
	}
	outBytes, err := luaTool.Call(t.Context(), args)
	if err != nil {
		t.Fatalf("lua call failed: %v", err)
	}
	var out models.LuaOutput
	if err := json.Unmarshal(outBytes, &out); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if out.Stdout != "hello\t42\n" {
		t.Fatalf("Stdout = %q, want %q", out.Stdout, "hello\t42\n")
	}
	if out.Result == nil {
		t.Fatal("expected non-nil nested table result")
	}
}

func TestLuaCancelInfiniteLoop(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	luaTool := Lua()
	args, _ := json.Marshal(models.LuaInput{
		Name:   "loop.lua",
		Script: "while true do end",
	})
	if _, err := luaTool.Call(ctx, args); err == nil {
		t.Fatal("expected cancellation error for infinite Lua loop, got nil")
	}
}

func TestBashCancelKillsChildProcessGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	bashTool := Bash()
	args, _ := json.Marshal(models.BashInput{
		Command: "sleep 30 & wait",
	})
	start := time.Now()
	if _, err := bashTool.Call(ctx, args); err == nil {
		t.Fatal("expected cancellation error for bash command, got nil")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("bash cancel took too long (%v), child process may have leaked", elapsed)
	}
}

func TestLuaCaptureErrors(t *testing.T) {
	luaTool := Lua()
	tests := []struct {
		name   string
		script string
		want   error
	}{
		{name: "cyclic table", script: "local t = {}; t.self = t; return t", want: errLuaCyclicTable},
		{name: "non-finite number", script: "return 0/0", want: errLuaNonFinite},
		{name: "invalid key", script: "return {[true] = 1}", want: errLuaInvalidKey},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args, _ := json.Marshal(models.LuaInput{Name: "err.lua", Script: tc.script})
			_, err := luaTool.Call(t.Context(), args)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want errors.Is(_, %v)", err, tc.want)
			}
		})
	}
}

func TestAgentToolAggregatesTokensAndInvokesObserver(t *testing.T) {
	nestedOut, _ := json.Marshal(models.AgentOutput{
		TotalInputTokens:           100,
		TotalInputTokensCached:     20,
		TotalOutputTokens:          30,
		TotalOutputTokensReasoning: 5,
		LastResponseText:           "nested",
	})

	var observedEvents int
	var observedCtxID string
	agentTool := Agent(
		func(_ context.Context, toolNames, skillPaths []string, prompt string) (string, <-chan models.Event, error) {
			ch := make(chan models.Event, 5)
			ch <- &models.OutputText{Text: "first"}
			ch <- &models.ToolCalls{Items: []*models.ToolCall{
				{CallId: "1", Name: models.AgentToolName, Result: string(nestedOut)},
			}}
			ch <- &models.TokenUsage{InputTokens: 200, InputTokensCached: 50, OutputTokens: 40, OutputTokensReasoning: 10}
			ch <- &models.OutputText{Text: "final "}
			ch <- &models.OutputText{Text: "answer"}
			close(ch)
			return "ctx-123", ch, nil
		},
		func() (func(models.Event), func(string)) {
			return func(models.Event) { observedEvents++ }, func(ctxID string) { observedCtxID = ctxID }
		},
	)

	args, _ := json.Marshal(models.AgentInput{Prompts: "go"})
	raw, err := agentTool.Call(t.Context(), args)
	if err != nil {
		t.Fatalf("agent call failed: %v", err)
	}
	var out models.AgentOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if out.LastResponseText != "final answer" {
		t.Fatalf("LastResponseText = %q, want %q", out.LastResponseText, "final answer")
	}
	if out.TotalInputTokens != 300 || out.TotalInputTokensCached != 70 || out.TotalOutputTokens != 70 || out.TotalOutputTokensReasoning != 15 {
		t.Fatalf("unexpected token totals: %+v", out)
	}
	if observedEvents != 5 || observedCtxID != "ctx-123" {
		t.Fatalf("observer saw events=%d ctxID=%q, want 5, ctx-123", observedEvents, observedCtxID)
	}
}

func TestLuaSandboxDAGInt64AndCoroutineCancel(t *testing.T) {
	luaTool := Lua()

	t.Run("sandbox disables dangerous globals", func(t *testing.T) {
		args, _ := json.Marshal(models.LuaInput{
			Name: "sandbox.lua",
			Script: `
				return {
					debug = debug == nil,
					exec = os.execute == nil,
					exit = os.exit == nil,
					locale = os.setlocale == nil,
					popen = io.popen == nil,
					loadlib = package.loadlib == nil,
				}
			`,
		})
		raw, err := luaTool.Call(t.Context(), args)
		if err != nil {
			t.Fatalf("sandbox call failed: %v", err)
		}
		var out models.LuaOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		m, ok := out.Result.(map[string]any)
		if !ok || m["debug"] != true || m["exec"] != true || m["exit"] != true || m["locale"] != true || m["popen"] != true || m["loadlib"] != true {
			t.Fatalf("unexpected sandbox result: %#v", out.Result)
		}
	})

	t.Run("preserves 64-bit integer precision", func(t *testing.T) {
		args, _ := json.Marshal(models.LuaInput{
			Name:   "int64.lua",
			Script: `return 9007199254740993`,
		})
		raw, err := luaTool.Call(t.Context(), args)
		if err != nil {
			t.Fatalf("int64 call failed: %v", err)
		}
		if !containsSubstring(string(raw), "9007199254740993") {
			t.Fatalf("expected exact 64-bit integer in JSON output, got %s", string(raw))
		}
	})

	t.Run("rejects exponential DAG expansion", func(t *testing.T) {
		args, _ := json.Marshal(models.LuaInput{
			Name: "dag.lua",
			Script: `
				local t = {1, 2}
				for i = 1, 25 do
					t = {t, t}
				end
				return t
			`,
		})
		_, err := luaTool.Call(t.Context(), args)
		if err == nil {
			t.Fatalf("expected node budget error for DAG return, got nil")
		}
	})

	t.Run("pcall and coroutine cannot bypass cancellation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		args, _ := json.Marshal(models.LuaInput{
			Name: "coro_cancel.lua",
			Script: `
				local co = coroutine.create(function()
					while true do
						pcall(function()
							for i = 1, 1000000 do end
						end)
					end
				end)
				coroutine.resume(co)
			`,
		})
		_, err := luaTool.Call(ctx, args)
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context cancellation error", err)
		}
	})

	t.Run("coroutine.wrap cannot bypass cancellation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		args, _ := json.Marshal(models.LuaInput{
			Name: "coro_wrap_cancel.lua",
			Script: `
				local f = coroutine.wrap(function()
					while true do end
				end)
				f()
			`,
		})
		_, err := luaTool.Call(ctx, args)
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context cancellation error", err)
		}
	})
}

func TestAgentToolExcludesCompactionSummaryFromLastResponseText(t *testing.T) {
	agentTool := Agent(func(ctx context.Context, toolNames, skillPaths []string, prompt string) (string, <-chan models.Event, error) {
		ch := make(chan models.Event, 8)
		ch <- &models.Log{Text: "Compacting...", Kind: models.LogSummaryStart}
		ch <- &models.OutputText{Text: "internal summary text"}
		ch <- &models.Log{Text: "Done", Kind: models.LogSummaryEnd}
		ch <- &models.OutputText{Text: "final answer"}
		close(ch)
		return "ctx-sum", ch, nil
	}, nil)

	args, _ := json.Marshal(models.AgentInput{Prompts: "work"})
	raw, err := agentTool.Call(t.Context(), args)
	if err != nil {
		t.Fatalf("agent tool call failed: %v", err)
	}
	var out models.AgentOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.LastResponseText != "final answer" {
		t.Fatalf("LastResponseText = %q, want %q", out.LastResponseText, "final answer")
	}
}

func containsSubstring(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

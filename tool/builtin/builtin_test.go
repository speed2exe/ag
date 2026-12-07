package builtin

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
		{name: "too many return values", script: "local t = {}; for i = 1, 100001 do t[i] = 1 end; return table.unpack(t)", want: errLuaResultTooLarge},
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
		func(_ context.Context, _ string, toolNames, skillPaths []string, prompt string) (*SubagentTurn, error) {
			ch := make(chan models.Event, 5)
			ch <- &models.OutputText{Text: "first"}
			ch <- &models.ToolCalls{Items: []*models.ToolCall{
				{CallId: "1", Name: models.AgentToolName, Result: string(nestedOut)},
			}}
			ch <- &models.TokenUsage{InputTokens: 200, InputTokensCached: 50, OutputTokens: 40, OutputTokensReasoning: 10}
			ch <- &models.OutputText{Text: "final "}
			ch <- &models.OutputText{Text: "answer"}
			close(ch)
			return &SubagentTurn{
				Events:    ch,
				ContextId: func() string { return "ctx-123" },
			}, nil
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
	if out.ContextId != "ctx-123" {
		t.Fatalf("ContextId = %q, want %q", out.ContextId, "ctx-123")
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
	agentTool := Agent(func(ctx context.Context, _ string, toolNames, skillPaths []string, prompt string) (*SubagentTurn, error) {
		ch := make(chan models.Event, 8)
		ch <- &models.Log{Text: "Compacting...", Kind: models.LogSummaryStart}
		ch <- &models.OutputText{Text: "internal summary text"}
		ch <- &models.Log{Text: "Done", Kind: models.LogSummaryEnd}
		ch <- &models.OutputText{Text: "final answer"}
		close(ch)
		return &SubagentTurn{
			Events:    ch,
			ContextId: func() string { return "ctx-sum" },
		}, nil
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

func TestBashNonUTF8Output(t *testing.T) {
	bashTool := Bash()
	args, _ := json.Marshal(models.BashInput{Command: `printf 'ok\377'`})
	raw, err := bashTool.Call(t.Context(), args)
	if err != nil {
		t.Fatalf("bash tool failed on non-UTF-8 output: %v", err)
	}
	var out models.BashOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal bash output: %v", err)
	}
	if !strings.Contains(out.Stdout, "ok\ufffd") {
		t.Fatalf("Stdout = %q, want to contain %q", out.Stdout, "ok\ufffd")
	}
}

func TestLuaSandboxHardeningAndCumulativeBytes(t *testing.T) {
	luaTool := Lua()

	t.Run("package cpath and C searchers cleared", func(t *testing.T) {
		args, _ := json.Marshal(models.LuaInput{
			Name:   "cpath.lua",
			Script: `return package.cpath == "" and package.loadlib == nil and package.searchers[3] == nil and package.searchers[4] == nil`,
		})
		raw, err := luaTool.Call(t.Context(), args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var out models.LuaOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.Result != true {
			t.Fatalf("Result = %v, want true", out.Result)
		}
	})

	t.Run("load rejects binary bytecode", func(t *testing.T) {
		args, _ := json.Marshal(models.LuaInput{
			Name: "bytecode.lua",
			Script: `
				local bin = string.dump(function() return 1 end)
				local f1, e1 = load(bin, "bin", "b")
				local f2, e2 = load(bin)
				return f1 == nil and e1 ~= nil and f2 == nil and e2 ~= nil
			`,
		})
		raw, err := luaTool.Call(t.Context(), args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var out models.LuaOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if out.Result != true {
			t.Fatalf("Result = %v, want true", out.Result)
		}
	})

	t.Run("shared string amplification bounded", func(t *testing.T) {
		args, _ := json.Marshal(models.LuaInput{
			Name: "amp.lua",
			Script: `
				local big = string.rep("a", 1024 * 1024)
				local t = {}
				for i = 1, 20 do t[i] = big end
				return t
			`,
		})
		_, err := luaTool.Call(t.Context(), args)
		if err == nil {
			t.Fatal("expected error for cumulative string bytes exceeding limit")
		}
	})

	t.Run("require rejects binary bytecode but allows text modules", func(t *testing.T) {
		dir := t.TempDir()
		textModPath := filepath.Join(dir, "textmod.lua")
		if err := os.WriteFile(textModPath, []byte("return { answer = 42 }\n"), 0o600); err != nil {
			t.Fatalf("write text module: %v", err)
		}
		binModPath := filepath.Join(dir, "binmod.lua")
		pathPattern := filepath.Join(dir, "?.lua")

		// Write a binary bytecode file using string.dump from inside Lua, then verify
		// require rejects it while still allowing the text module.
		script := fmt.Sprintf(`
			local f = assert(io.open(%q, "wb"))
			f:write(string.dump(function() return { hacked = true } end))
			f:close()

			package.path = %q
			local mod = require("textmod")
			local ok, err = pcall(require, "binmod")
			return {
				text_answer = mod.answer,
				bin_ok = ok,
				bin_err = tostring(err),
			}
		`, binModPath, pathPattern)

		args, _ := json.Marshal(models.LuaInput{
			Name:   "require_test.lua",
			Script: script,
		})
		raw, err := luaTool.Call(t.Context(), args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var out models.LuaOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		m, ok := out.Result.(map[string]any)
		if !ok {
			t.Fatalf("unexpected result type: %#v", out.Result)
		}
		if m["text_answer"] != float64(42) {
			t.Fatalf("text_answer = %#v, want 42", m["text_answer"])
		}
		if m["bin_ok"] != false {
			t.Fatalf("expected require('binmod') to fail, got result: %#v", m)
		}
		binErr, _ := m["bin_err"].(string)
		if !strings.Contains(binErr, "binary") {
			t.Fatalf("bin_err = %q, want error mentioning binary chunk", binErr)
		}
	})

	t.Run("loadfile and dofile reject nil filename instead of blocking on stdin", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		args, _ := json.Marshal(models.LuaInput{
			Name: "nil_file.lua",
			Script: `
				local lf, lerr = loadfile()
				local dok, derr = pcall(dofile)
				return {
					lf_nil = lf == nil,
					lerr = tostring(lerr),
					dok = dok,
					derr = tostring(derr),
				}
			`,
		})
		raw, err := luaTool.Call(ctx, args)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var out models.LuaOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		m, ok := out.Result.(map[string]any)
		if !ok {
			t.Fatalf("unexpected result type: %#v", out.Result)
		}
		if m["lf_nil"] != true || m["dok"] != false {
			t.Fatalf("expected loadfile() and dofile() to reject nil filename, got %#v", m)
		}
		if !strings.Contains(fmt.Sprint(m["lerr"]), "filename must be a string") ||
			!strings.Contains(fmt.Sprint(m["derr"]), "filename must be a string") {
			t.Fatalf("unexpected error messages: %#v", m)
		}
	})
}

func TestAgentToolOptionalContextIdAndSchema(t *testing.T) {
	var gotCtxIDs []string
	agentTool := Agent(func(_ context.Context, contextId string, _, _ []string, _ string) (*SubagentTurn, error) {
		gotCtxIDs = append(gotCtxIDs, contextId)
		id := fmt.Sprintf("ctx-%d", len(gotCtxIDs))
		ch := make(chan models.Event, 1)
		ch <- &models.OutputText{Text: "ok"}
		close(ch)
		return &SubagentTurn{
			Events:    ch,
			ContextId: func() string { return id },
		}, nil
	}, nil)

	// Verify context_id is present in schema properties and not required.
	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
		Required   []string                  `json:"required"`
	}
	if err := json.Unmarshal(agentTool.InputSchema, &schema); err != nil {
		t.Fatalf("unmarshal InputSchema: %v", err)
	}
	if _, ok := schema.Properties["context_id"]; !ok {
		t.Fatalf("expected context_id property in schema: %s", string(agentTool.InputSchema))
	}
	for _, req := range schema.Required {
		if req == "context_id" {
			t.Fatalf("expected context_id to be optional, required = %v", schema.Required)
		}
	}

	// Call without context_id.
	args1, _ := json.Marshal(models.AgentInput{Prompts: "first"})
	raw1, err := agentTool.Call(t.Context(), args1)
	if err != nil {
		t.Fatalf("first call failed: %v", err)
	}
	var out1 models.AgentOutput
	if err := json.Unmarshal(raw1, &out1); err != nil {
		t.Fatalf("unmarshal out1: %v", err)
	}
	if out1.ContextId != "ctx-1" {
		t.Fatalf("out1.ContextId = %q, want %q", out1.ContextId, "ctx-1")
	}

	// Call with context_id (including surrounding whitespace).
	args2, _ := json.Marshal(models.AgentInput{ContextId: "  ctx-1  ", Prompts: "follow up"})
	raw2, err := agentTool.Call(t.Context(), args2)
	if err != nil {
		t.Fatalf("second call failed: %v", err)
	}
	var out2 models.AgentOutput
	if err := json.Unmarshal(raw2, &out2); err != nil {
		t.Fatalf("unmarshal out2: %v", err)
	}
	if out2.ContextId != "ctx-2" {
		t.Fatalf("out2.ContextId = %q, want %q", out2.ContextId, "ctx-2")
	}
	if len(gotCtxIDs) != 2 || gotCtxIDs[0] != "" || gotCtxIDs[1] != "ctx-1" {
		t.Fatalf("runner saw context IDs %q, want [\"\" \"ctx-1\"]", gotCtxIDs)
	}
}

func TestAgentToolOmitsUnpersistedContextId(t *testing.T) {
	var observedCtxID = "sentinel"
	agentTool := Agent(
		func(_ context.Context, _ string, _, _ []string, _ string) (*SubagentTurn, error) {
			ch := make(chan models.Event, 1)
			ch <- &models.OutputText{Text: "ok"}
			close(ch)
			return &SubagentTurn{
				Events:    ch,
				ContextId: func() string { return "" },
			}, nil
		},
		func() (func(models.Event), func(string)) {
			return func(models.Event) {}, func(ctxID string) { observedCtxID = ctxID }
		},
	)

	args, _ := json.Marshal(models.AgentInput{Prompts: "hi"})
	raw, err := agentTool.Call(t.Context(), args)
	if err != nil {
		t.Fatalf("agent call failed: %v", err)
	}
	if strings.Contains(string(raw), `"context_id"`) {
		t.Fatalf("expected context_id to be omitted when unpersisted, got %s", string(raw))
	}
	if observedCtxID != "" {
		t.Fatalf("observer ctxID = %q, want empty", observedCtxID)
	}
}

func TestCollectSubagentOutputDrainsBeforeOnDoneOnPanic(t *testing.T) {
	ch := make(chan models.Event)
	producerDone := make(chan struct{})
	go func() {
		defer close(producerDone)
		ch <- &models.OutputText{Text: "first"}
		ch <- &models.OutputText{Text: "second"}
		ch <- &models.OutputText{Text: "third"}
		close(ch)
	}()

	drainedBeforeOnDone := false
	onDoneCalled := false
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = collectSubagentOutput(t.Context(), &SubagentTurn{Events: ch}, func() (func(models.Event), func(string)) {
			return func(models.Event) {
					panic("observer boom")
				}, func(string) {
					onDoneCalled = true
					// Channel must already be closed/drained before onDone executes.
					select {
					case _, ok := <-ch:
						drainedBeforeOnDone = !ok
					default:
						drainedBeforeOnDone = false
					}
				}
		})
	}()

	<-producerDone
	if recovered != "observer boom" {
		t.Fatalf("recovered = %v, want %q", recovered, "observer boom")
	}
	if !onDoneCalled {
		t.Fatal("expected onDone to be called on panic")
	}
	if !drainedBeforeOnDone {
		t.Fatal("expected turn.Events to be completely drained before onDone ran")
	}
}

func TestLuaCoroutineWithUncancellableContext(t *testing.T) {
	luaTool := Lua()
	args, _ := json.Marshal(models.LuaInput{
		Name: "coro_bg.lua",
		Script: `
			local co = coroutine.create(function()
				local sum = 0
				for i = 1, 20000 do sum = sum + i end
				return sum
			end)
			local ok, res = coroutine.resume(co)
			return ok and res or -1
		`,
	})
	raw, err := luaTool.Call(context.Background(), args)
	if err != nil {
		t.Fatalf("lua coroutine with context.Background() failed: %v", err)
	}
	var out models.LuaOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.Result != float64(200010000) {
		t.Fatalf("Result = %#v, want 200010000", out.Result)
	}
}

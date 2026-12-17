package builtin

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/speed2exe/ag/tool"
)

func writeLuaFile(t *testing.T, dir, relPath, content string) {
	t.Helper()
	full := filepath.Join(dir, relPath)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", full, err)
	}
}

func findTool(t *testing.T, tools []*tool.Tool, name string) *tool.Tool {
	t.Helper()
	for _, tl := range tools {
		if tl.Name == name {
			return tl
		}
	}
	t.Fatalf("tool %q not found in %d tools", name, len(tools))
	return nil
}

func TestLoadLuaFuncsDiscoveryAndExecution(t *testing.T) {
	dir := t.TempDir()

	// Private helper skipped during discovery but require-able from modules.
	writeLuaFile(t, dir, "_helper.lua", `
		return {
			double = function(n) return n * 2 end,
		}
	`)
	writeLuaFile(t, dir, ".hidden.lua", `
		return { call = function() return "hidden" end }
	`)
	writeLuaFile(t, dir, "README.txt", "not a lua file")

	// Top-level .lua file with explicit metadata + helper require + print/warn.
	writeLuaFile(t, dir, "word_count.lua", `
		local helper = require("_helper")
		return {
			name = "count_words",
			description = "Count words and double them",
			input_schema = {
				properties = {
					text = { type = "string", description = "Input text" },
					tags = { type = "array", items = { type = "string" } },
					big = { type = "integer" },
				},
				required = { "text" },
			},
			call = function(args)
				print("counting", args.text)
				warn("@on")
				warn("minor note")
				local count = 0
				for _ in args.text:gmatch("%S+") do
					count = count + 1
				end
				return {
					words = count,
					doubled = helper.double(count),
					first_tag = args.tags and args.tags[1] or "",
					big_exact = args.big,
					big_is_int = math.type(args.big),
				}
			end,
		}
	`)

	// Subdirectory <name>/init.lua using default name & default input_schema.
	writeLuaFile(t, dir, "greet/init.lua", `
		return {
			description = "Greet a person",
			call = function(args)
				return "hello " .. (args.who or "world")
			end,
		}
	`)

	var logs []string
	lf := LoadLuaFuncs(t.Context(), func(msg string) { logs = append(logs, msg) }, dir)
	tools := lf.Tools()
	if len(tools) != 2 {
		t.Fatalf("loaded %d tools, want 2 (logs: %v)", len(tools), logs)
	}
	wantLog := "loaded 2 lua functions from " + dir + "\n"
	if len(logs) != 1 || logs[0] != wantLog {
		t.Fatalf("logs = %q, want [%q]", logs, wantLog)
	}
	if inst := lf.BuildInstructions(); !strings.Contains(inst, dir) {
		t.Fatalf("BuildInstructions() = %q, want dir %q", inst, dir)
	}

	// Verify count_words metadata & deterministic JSON schema (defaulting type: "object").
	wc := findTool(t, tools, "count_words")
	if wc.Description != "Count words and double them" {
		t.Fatalf("Description = %q", wc.Description)
	}
	var schema map[string]any
	if err := json.Unmarshal(wc.InputSchema, &schema); err != nil {
		t.Fatalf("unmarshal InputSchema: %v", err)
	}
	if schema["type"] != "object" {
		t.Fatalf("schema.type = %v, want object", schema["type"])
	}

	raw, err := wc.Call(t.Context(), []byte(`{"text":"one two three","tags":["a","b"],"big":9007199254740993}`))
	if err != nil {
		t.Fatalf("count_words.Call: %v", err)
	}
	if !strings.Contains(string(raw), "9007199254740993") {
		t.Fatalf("expected exact int64 in JSON output, got %s", raw)
	}
	var out luaFuncOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if out.Stdout != "counting\tone two three\n" {
		t.Fatalf("Stdout = %q", out.Stdout)
	}
	if !strings.Contains(out.Stderr, "Lua warning: minor note\n") {
		t.Fatalf("Stderr = %q", out.Stderr)
	}
	res := mustResultMap(t, out.Result)
	if res["words"] != float64(3) || res["doubled"] != float64(6) || res["first_tag"] != "a" || res["big_is_int"] != "integer" {
		t.Fatalf("unexpected result map: %#v", res)
	}

	// Verify greet/init.lua defaults, empty/null/empty-string args handling, and omitted empty stdout/stderr.
	greet := findTool(t, tools, "greet")
	if string(greet.InputSchema) != `{"type":"object"}` {
		t.Fatalf("greet InputSchema = %s, want {\"type\":\"object\"}", greet.InputSchema)
	}
	for _, args := range [][]byte{nil, []byte("  "), []byte("null")} {
		rawGreet, err := greet.Call(t.Context(), args)
		if err != nil {
			t.Fatalf("greet.Call(%q): %v", args, err)
		}
		if string(rawGreet) != `{"result":"hello world"}` {
			t.Fatalf("greet.Call(%q) = %s, want {\"result\":\"hello world\"}", args, rawGreet)
		}
	}
	rawEmptyStr, err := greet.Call(t.Context(), []byte(`{"who":""}`))
	if err != nil {
		t.Fatalf("greet.Call empty string: %v", err)
	}
	if string(rawEmptyStr) != `{"result":"hello "}` {
		t.Fatalf("greet.Call empty string = %s, want {\"result\":\"hello \"}", rawEmptyStr)
	}
}

func TestLoadLuaFuncsStatelessAndConcurrent(t *testing.T) {
	dir := t.TempDir()
	writeLuaFile(t, dir, "counter.lua", `
		return {
			call = function(args)
				GLOBAL_COUNT = (GLOBAL_COUNT or 0) + 1
				return { count = GLOBAL_COUNT, id = args.id }
			end,
		}
	`)

	tools := LoadLuaFuncs(t.Context(), nil, dir).Tools()
	if len(tools) != 1 {
		t.Fatalf("loaded %d tools, want 1", len(tools))
	}
	tl := tools[0]

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Go(func() {
			args, _ := json.Marshal(map[string]any{"id": i})
			raw, err := tl.Call(t.Context(), args)
			if err != nil {
				errs <- err
				return
			}
			var out luaFuncOutput
			if err := json.Unmarshal(raw, &out); err != nil {
				errs <- err
				return
			}
			m, ok := out.Result.(map[string]any)
			if !ok || m["count"] != float64(1) || m["id"] != float64(i) {
				errs <- errors.New("unexpected stateless output: " + string(raw))
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestLoadLuaFuncsErrorsAndSandbox(t *testing.T) {
	dir := t.TempDir()

	// Invalid modules that must be skipped with warnings without crashing.
	writeLuaFile(t, dir, "not_a_table.lua", `return 123`)
	writeLuaFile(t, dir, "missing_call.lua", `return { description = "no call" }`)
	writeLuaFile(t, dir, "bad_name.lua", `return { name = "bad name!", call = function() end }`)
	writeLuaFile(t, dir, "bad_name_type.lua", `return { name = 123, call = function() end }`)
	writeLuaFile(t, dir, "bad_desc_type.lua", `return { description = {}, call = function() end }`)
	writeLuaFile(t, dir, "bad_schema_type.lua", `return { input_schema = { type = "array" }, call = function() end }`)
	writeLuaFile(t, dir, "bad_schema_str.lua", `return { input_schema = "object", call = function() end }`)
	writeLuaFile(t, dir, "bad_schema_arr.lua", `return { input_schema = { "a", "b" }, call = function() end }`)
	writeLuaFile(t, dir, "syntax_err.lua", `return { call = function( `)
	writeLuaFile(t, dir, "tamper_globals.lua", `type = nil; error = nil; return 42`)
	writeLuaFile(t, dir, "meta_panic.lua", `
		return setmetatable({}, {
			__index = function() error("boom from __index") end,
		})
	`)
	writeLuaFile(t, dir, "io.lua", `return { call = function() return "shadow" end }`)

	// Duplicate tool names: dup_a loads first, dup_b is skipped.
	writeLuaFile(t, dir, "dup_a.lua", `return { name = "shared_tool", call = function() return "a" end }`)
	writeLuaFile(t, dir, "dup_b.lua", `return { name = "shared_tool", call = function() return "b" end }`)

	// Valid sandbox check tool.
	writeLuaFile(t, dir, "sandbox_check.lua", `
		return {
			call = function()
				return {
					debug = debug == nil,
					exec = os.execute == nil,
					popen = io.popen == nil,
					loadlib = package.loadlib == nil,
					cpath = package.cpath == "",
				}
			end,
		}
	`)

	var logBuf strings.Builder
	tools := LoadLuaFuncs(t.Context(), func(msg string) { logBuf.WriteString(msg) }, dir).Tools()
	if len(tools) != 2 {
		t.Fatalf("loaded %d tools, want 2 (logs:\n%s)", len(tools), logBuf.String())
	}

	// Verify shared_tool came from dup_a.
	shared := findTool(t, tools, "shared_tool")
	raw, err := shared.Call(t.Context(), []byte(`{}`))
	if err != nil {
		t.Fatalf("shared_tool.Call: %v", err)
	}
	if string(raw) != `{"result":"a"}` {
		t.Fatalf("shared_tool output = %s, want {\"result\":\"a\"}", raw)
	}

	// Verify sandbox applies inside Lua function calls.
	sb := findTool(t, tools, "sandbox_check")
	rawSB, err := sb.Call(t.Context(), []byte(`{}`))
	if err != nil {
		t.Fatalf("sandbox_check.Call: %v", err)
	}
	var sbOut luaFuncOutput
	if err := json.Unmarshal(rawSB, &sbOut); err != nil {
		t.Fatalf("unmarshal sandbox_check: %v", err)
	}
	for k, v := range mustResultMap(t, sbOut.Result) {
		if v != true {
			t.Fatalf("sandbox[%q] = %#v, want true", k, v)
		}
	}

	// Invalid and non-object JSON arguments fail cleanly.
	for _, bad := range []string{`{bad json`, `{} trailing`, `[1,2]`, `"str"`, `123`} {
		if _, err := shared.Call(t.Context(), []byte(bad)); err == nil {
			t.Fatalf("expected error for invalid JSON input %q", bad)
		}
	}

	// Non-existent dir & file path return no tools with warnings.
	missingDir := filepath.Join(dir, "does-not-exist")
	if got := LoadLuaFuncs(t.Context(), nil, missingDir); len(got.Tools()) != 0 || !strings.Contains(got.BuildInstructions(), missingDir) {
		t.Fatalf("missing dir: tools=%v, instructions=%q", got.Tools(), got.BuildInstructions())
	}
	if got := LoadLuaFuncs(t.Context(), nil, filepath.Join(dir, "dup_a.lua")); len(got.Tools()) != 0 || got.BuildInstructions() != "" {
		t.Fatalf("file path: tools=%v, instructions=%q", got.Tools(), got.BuildInstructions())
	}
	// Empty dir skips the loaded-count log and still exposes the path in instructions.
	emptyDir := t.TempDir()
	var emptyLogs []string
	if got := LoadLuaFuncs(t.Context(), func(msg string) { emptyLogs = append(emptyLogs, msg) }, emptyDir); len(got.Tools()) != 0 || !strings.Contains(got.BuildInstructions(), emptyDir) {
		t.Fatalf("empty dir: tools=%v, instructions=%q", got.Tools(), got.BuildInstructions())
	} else if len(emptyLogs) != 0 {
		t.Fatalf("empty dir logs = %q, want none", emptyLogs)
	}
	// Unconfigured dir logs nothing and emits no instructions.
	var unconfLogs []string
	if got := LoadLuaFuncs(t.Context(), func(msg string) { unconfLogs = append(unconfLogs, msg) }, ""); len(got.Tools()) != 0 || got.BuildInstructions() != "" || len(unconfLogs) != 0 {
		t.Fatalf("empty config: tools=%v, instructions=%q, logs=%v", got.Tools(), got.BuildInstructions(), unconfLogs)
	}
}

func TestLoadLuaFuncsCancellation(t *testing.T) {
	t.Run("infinite loop during call respects ctx cancellation", func(t *testing.T) {
		dir := t.TempDir()
		writeLuaFile(t, dir, "spin.lua", `
			return {
				call = function()
					while true do end
				end,
			}
		`)
		tools := LoadLuaFuncs(t.Context(), nil, dir).Tools()
		if len(tools) != 1 {
			t.Fatalf("loaded %d tools, want 1", len(tools))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err := tools[0].Call(ctx, []byte(`{}`))
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context cancellation", err)
		}
	})

	t.Run("infinite loop during init require respects ctx cancellation", func(t *testing.T) {
		dir := t.TempDir()
		writeLuaFile(t, dir, "hang.lua", `while true do end`)
		ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
		defer cancel()
		var logBuf strings.Builder
		tools := LoadLuaFuncs(ctx, func(msg string) { logBuf.WriteString(msg) }, dir).Tools()
		if len(tools) != 0 {
			t.Fatalf("loaded %d tools, want 0", len(tools))
		}
		if !strings.Contains(logBuf.String(), "warning: failed to load lua function hang") {
			t.Fatalf("expected load failure warning, got: %q", logBuf.String())
		}
	})
}

func TestLuaFuncsBuildInstructions(t *testing.T) {
	if got := (*LuaFuncs)(nil).BuildInstructions(); got != "" {
		t.Fatalf("nil LuaFuncs BuildInstructions() = %q, want empty", got)
	}
	for _, blank := range []string{"", "   ", "\t\n"} {
		if got := LoadLuaFuncs(t.Context(), nil, blank).BuildInstructions(); got != "" {
			t.Fatalf("LoadLuaFuncs(%q).BuildInstructions() = %q, want empty", blank, got)
		}
	}

	dir := t.TempDir()
	writeLuaFile(t, dir, "my_tool.lua", luaFuncTemplate)

	lf := LoadLuaFuncs(t.Context(), nil, dir)
	inst := lf.BuildInstructions()
	if !strings.Contains(inst, dir) || !strings.Contains(inst, luaFuncTemplate) {
		t.Fatalf("BuildInstructions() = %q, want dir %q and template", inst, dir)
	}

	tl := findTool(t, lf.Tools(), "my_tool")
	out, err := tl.Call(t.Context(), []byte(`{"text":"hi"}`))
	if err != nil {
		t.Fatalf("template tool Call: %v", err)
	}
	if string(out) != `{"result":{"echo":"hi"}}` {
		t.Fatalf("template tool output = %s, want %s", out, `{"result":{"echo":"hi"}}`)
	}
}

func TestLuaFuncsPackagePath(t *testing.T) {
	if got := (*LuaFuncs)(nil).PackagePath(); got != "" {
		t.Fatalf("nil LuaFuncs PackagePath() = %q, want empty", got)
	}
	if got := LoadLuaFuncs(t.Context(), nil, "").PackagePath(); got != "" {
		t.Fatalf("empty dir PackagePath() = %q, want empty", got)
	}

	dir := t.TempDir()
	filePath := filepath.Join(dir, "not_a_dir.lua")
	writeLuaFile(t, dir, "not_a_dir.lua", `return { call = function() return 1 end }`)
	if got := LoadLuaFuncs(t.Context(), nil, filePath).PackagePath(); got != "" {
		t.Fatalf("file path PackagePath() = %q, want empty", got)
	}

	writeLuaFile(t, dir, "_helper.lua", `return { triple = function(n) return n * 3 end }`)
	lf := LoadLuaFuncs(t.Context(), nil, dir)
	want := filepath.Join(dir, "?.lua") + ";" + filepath.Join(dir, "?", "init.lua")
	if got := lf.PackagePath(); got != want {
		t.Fatalf("PackagePath() = %q, want %q", got, want)
	}

	luaTool := Lua(lf.PackagePath())
	raw, err := luaTool.Call(t.Context(), []byte(`{"name":"use_helper.lua","script":"return require('_helper').triple(7)"}`))
	if err != nil {
		t.Fatalf("Lua(lf.PackagePath()).Call: %v", err)
	}
	if string(raw) != `{"stdout":"","stderr":"","result":21}` {
		t.Fatalf("output = %s, want %s", raw, `{"stdout":"","stderr":"","result":21}`)
	}
}

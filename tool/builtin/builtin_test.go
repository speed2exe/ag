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
	"github.com/speed2exe/ag/tool"
)

func callTool[In any](t *testing.T, ctx context.Context, tl *tool.Tool, in In) ([]byte, error) {
	t.Helper()
	args, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal %s input: %v", tl.Name, err)
	}
	return tl.Call(ctx, args)
}

func mustCallTool[In, Out any](t *testing.T, ctx context.Context, tl *tool.Tool, in In) Out {
	t.Helper()
	raw, err := callTool(t, ctx, tl, in)
	if err != nil {
		t.Fatalf("%s call failed: %v", tl.Name, err)
	}
	var out Out
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s output: %v", tl.Name, err)
	}
	return out
}

func callLua(t *testing.T, ctx context.Context, name, script string) ([]byte, error) {
	t.Helper()
	return callTool(t, ctx, Lua(), models.LuaInput{Name: name, Script: script})
}

func mustCallLua(t *testing.T, ctx context.Context, name, script string) models.LuaOutput {
	t.Helper()
	return mustCallTool[models.LuaInput, models.LuaOutput](t, ctx, Lua(), models.LuaInput{Name: name, Script: script})
}

func mustResultMap(t *testing.T, result any) map[string]any {
	t.Helper()
	m, ok := result.(map[string]any)
	if !ok {
		t.Fatalf("unexpected result type: %#v", result)
	}
	return m
}

func TestLuaExecutionNestedTableAndPrint(t *testing.T) {
	out := mustCallLua(t, t.Context(), "nested.lua", `
		io = nil
		print("hello", 42)

		local t = { leaf = "ok" }
		for i = 1, 25 do
			t = { child = t }
		end
		return t
	`)
	if out.Stdout != "hello\t42\n" {
		t.Fatalf("Stdout = %q, want %q", out.Stdout, "hello\t42\n")
	}
	if out.Result == nil {
		t.Fatal("expected non-nil nested table result")
	}
}

func TestBashCancelKillsChildProcessGroup(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := callTool(t, ctx, Bash(), models.BashInput{Command: "sleep 30 & wait"}); err == nil {
		t.Fatal("expected cancellation error for bash command, got nil")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("bash cancel took too long (%v), child process may have leaked", elapsed)
	}
}

func TestLuaCaptureErrors(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   error
	}{
		{"cyclic table", "local t = {}; t.self = t; return t", errLuaCyclicTable},
		{"non-finite number", "return 0/0", errLuaNonFinite},
		{"invalid key", "return {[true] = 1}", errLuaInvalidKey},
		{"too many return values", "local t = {}; for i = 1, 100001 do t[i] = 1 end; return table.unpack(t)", errLuaResultTooLarge},
		{
			name: "exponential DAG expansion",
			script: `
				local t = {1, 2}
				for i = 1, 25 do
					t = {t, t}
				end
				return t
			`,
			want: errLuaResultTooLarge,
		},
		{
			name: "shared string amplification",
			script: `
				local big = string.rep("a", 1024 * 1024)
				local t = {}
				for i = 1, 20 do t[i] = big end
				return t
			`,
			want: errLuaResultTooLarge,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := callLua(t, t.Context(), "err.lua", tc.script); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want errors.Is(_, %v)", err, tc.want)
			}
		})
	}
}

func TestLuaSandboxInt64AndCoroutineCancel(t *testing.T) {
	t.Run("sandbox disables dangerous globals and C loaders", func(t *testing.T) {
		out := mustCallLua(t, t.Context(), "sandbox.lua", `
			return {
				debug = debug == nil and not pcall(require, "debug"),
				exec = os.execute == nil,
				exit = os.exit == nil,
				locale = os.setlocale == nil,
				popen = io.popen == nil,
				loadlib = package.loadlib == nil,
				cpath = package.cpath == "",
				searcher3 = package.searchers[3] == nil,
				searcher4 = package.searchers[4] == nil,
			}
		`)
		m := mustResultMap(t, out.Result)
		for _, k := range []string{"debug", "exec", "exit", "locale", "popen", "loadlib", "cpath", "searcher3", "searcher4"} {
			if m[k] != true {
				t.Fatalf("sandbox[%q] = %#v, want true (full: %#v)", k, m[k], m)
			}
		}
	})

	t.Run("preserves 64-bit integer precision", func(t *testing.T) {
		raw, err := callLua(t, t.Context(), "int64.lua", `return 9007199254740993`)
		if err != nil {
			t.Fatalf("int64 call failed: %v", err)
		}
		if !strings.Contains(string(raw), "9007199254740993") {
			t.Fatalf("expected exact 64-bit integer in JSON output, got %s", raw)
		}
	})

	for _, tc := range []struct {
		name, file, script string
	}{
		{"infinite loop", "loop.lua", "while true do end"},
		{
			name: "pcall and coroutine cannot bypass cancellation",
			file: "coro_cancel.lua",
			script: `
				local co = coroutine.create(function()
					while true do
						pcall(function()
							for i = 1, 1000000 do end
						end)
					end
				end)
				coroutine.resume(co)
			`,
		},
		{
			name: "coroutine.wrap cannot bypass cancellation",
			file: "coro_wrap_cancel.lua",
			script: `
				local f = coroutine.wrap(function()
					while true do end
				end)
				f()
			`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			_, err := callLua(t, ctx, tc.file, tc.script)
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context cancellation error", err)
			}
		})
	}
}

func TestBashNonUTF8Output(t *testing.T) {
	out := mustCallTool[models.BashInput, models.BashOutput](t, t.Context(), Bash(), models.BashInput{Command: `printf 'ok\377'`})
	if !strings.Contains(out.Stdout, "ok\ufffd") {
		t.Fatalf("Stdout = %q, want to contain %q", out.Stdout, "ok\ufffd")
	}
}

func TestLuaSandboxHardening(t *testing.T) {
	t.Run("load rejects binary bytecode", func(t *testing.T) {
		out := mustCallLua(t, t.Context(), "bytecode.lua", `
			local bin = string.dump(function() return 1 end)
			local f1, e1 = load(bin, "bin", "b")
			local f2, e2 = load(bin)
			return f1 == nil and e1 ~= nil and f2 == nil and e2 ~= nil
		`)
		if out.Result != true {
			t.Fatalf("Result = %v, want true", out.Result)
		}
	})

	t.Run("require rejects binary bytecode but allows text modules", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "textmod.lua"), []byte("return { answer = 42 }\n"), 0o600); err != nil {
			t.Fatalf("write text module: %v", err)
		}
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
		`, filepath.Join(dir, "binmod.lua"), filepath.Join(dir, "?.lua"))

		out := mustCallLua(t, t.Context(), "require_test.lua", script)
		m := mustResultMap(t, out.Result)
		if m["text_answer"] != float64(42) || m["bin_ok"] != false || !strings.Contains(fmt.Sprint(m["bin_err"]), "binary") {
			t.Fatalf("unexpected require result: %#v", m)
		}
	})

	t.Run("loadfile and dofile reject nil filename instead of blocking on stdin", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()

		out := mustCallLua(t, ctx, "nil_file.lua", `
			local lf, lerr = loadfile()
			local dok, derr = pcall(dofile)
			return {
				lf_nil = lf == nil,
				lerr = tostring(lerr),
				dok = dok,
				derr = tostring(derr),
			}
		`)
		m := mustResultMap(t, out.Result)
		if m["lf_nil"] != true || m["dok"] != false ||
			!strings.Contains(fmt.Sprint(m["lerr"]), "filename must be a string") ||
			!strings.Contains(fmt.Sprint(m["derr"]), "filename must be a string") {
			t.Fatalf("unexpected loadfile/dofile result: %#v", m)
		}
	})
}

func TestLuaCoroutineWithUncancellableContext(t *testing.T) {
	out := mustCallLua(t, context.Background(), "coro_bg.lua", `
		local co = coroutine.create(function()
			local sum = 0
			for i = 1, 20000 do sum = sum + i end
			return sum
		end)
		local ok, res = coroutine.resume(co)
		return ok and res or -1
	`)
	if out.Result != float64(200010000) {
		t.Fatalf("Result = %#v, want 200010000", out.Result)
	}
}

func TestLuaEmptyResultPreservedAndNonStringErrors(t *testing.T) {
	t.Run("empty string and empty table preserved in JSON", func(t *testing.T) {
		for _, tc := range []struct {
			script string
			want   string
		}{
			{`return ""`, `"result":""`},
			{`return {}`, `"result":{}`},
		} {
			raw, err := callLua(t, t.Context(), "empty.lua", tc.script)
			if err != nil {
				t.Fatalf("Call(%q): %v", tc.script, err)
			}
			if !strings.Contains(string(raw), tc.want) {
				t.Fatalf("Call(%q) JSON = %s, want substring %s", tc.script, raw, tc.want)
			}
		}
		raw, err := callLua(t, t.Context(), "nil.lua", `return nil`)
		if err != nil {
			t.Fatalf("Call(return nil): %v", err)
		}
		if strings.Contains(string(raw), `"result"`) {
			t.Fatalf("Call(return nil) JSON = %s, want result omitted", raw)
		}
	})

	t.Run("non-string Lua errors use tostring/metamethod", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			script string
			want   string
		}{
			{"meta_err.lua", `error(setmetatable({}, {__tostring = function() return "custom meta error" end}))`, "custom meta error"},
			{"table_err.lua", `error({code = 42})`, "table:"},
			{"throwing_tostring.lua", `error(setmetatable({}, {__tostring = function() error("tostring failed") end}))`, "tostring failed"},
		} {
			_, err := callLua(t, t.Context(), tc.name, tc.script)
			if err == nil || strings.Contains(err.Error(), "unknown Lua error") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s: err = %v, want substring %q", tc.name, err, tc.want)
			}
		}
	})
}

func TestLuaWarnRoutesToStderr(t *testing.T) {
	out := mustCallLua(t, t.Context(), "warn.lua", `
		warn("@on")
		warn("hello ", "warning")
		warn("@off")
		warn("suppressed")
		return 1
	`)
	if !strings.Contains(out.Stderr, "Lua warning: hello warning\n") {
		t.Fatalf("Stderr = %q, want Lua warning", out.Stderr)
	}
	if strings.Contains(out.Stderr, "suppressed") {
		t.Fatalf("Stderr unexpectedly contains suppressed warning: %q", out.Stderr)
	}
}

func TestLuaExtraPackagePathPrependsDefault(t *testing.T) {
	dir := t.TempDir()
	writeLuaFile(t, dir, "sum.lua", `
		return {
			call = function(args)
				local total = 0
				for _, n in ipairs(args.numbers) do total = total + n end
				return total
			end,
		}
	`)
	writeLuaFile(t, dir, "pkg/init.lua", `return { greeting = "hi" }`)

	defaultOut := mustCallLua(t, t.Context(), "default_path.lua", `return package.path`)
	defaultPath, ok := defaultOut.Result.(string)
	if !ok || defaultPath == "" {
		t.Fatalf("default package.path = %#v, want non-empty string", defaultOut.Result)
	}

	emptyArgOut := mustCallTool[models.LuaInput, models.LuaOutput](t, t.Context(), Lua(""), models.LuaInput{
		Name:   "empty_arg_path.lua",
		Script: `return package.path`,
	})
	if emptyArgOut.Result != defaultPath {
		t.Fatalf(`Lua("") package.path = %#v, want %q`, emptyArgOut.Result, defaultPath)
	}

	extraPath := filepath.Join(dir, "?.lua") + ";" + filepath.Join(dir, "?", "init.lua")
	out := mustCallTool[models.LuaInput, models.LuaOutput](t, t.Context(), Lua("", extraPath, ""), models.LuaInput{
		Name: "require_extra.lua",
		Script: `
			local sum = require("sum")
			local pkg = require("pkg")
			return {
				total = sum.call({ numbers = { 1, 2, 3, 4 } }),
				greeting = pkg.greeting,
				path = package.path,
			}
		`,
	})
	m := mustResultMap(t, out.Result)
	if m["total"] != float64(10) || m["greeting"] != "hi" {
		t.Fatalf("unexpected require result: %#v", m)
	}
	wantPath := extraPath + ";" + defaultPath
	if m["path"] != wantPath {
		t.Fatalf("package.path = %#v, want %q", m["path"], wantPath)
	}
}

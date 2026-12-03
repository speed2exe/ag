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

func TestLuaCaptureErrorParity(t *testing.T) {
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

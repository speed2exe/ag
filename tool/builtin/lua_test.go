package builtin

import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/speed2exe/ag/models"
)

func TestLuaToolExecutionParity(t *testing.T) {
	luaTool := Lua()

	call := func(name, script string) (*models.LuaOutput, error) {
		args, err := json.Marshal(&models.LuaInput{Name: name, Script: script})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := luaTool.Call(context.Background(), args)
		if err != nil {
			return nil, err
		}
		var out models.LuaOutput
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return &out, nil
	}

	out, err := call("basic", `print("hi"); return {a = 1, b = "two"}`)
	if err != nil {
		t.Fatalf("basic script failed: %v", err)
	}
	if strings.TrimSpace(out.Stdout) != "hi" {
		t.Fatalf("stdout = %q, want hi", out.Stdout)
	}
	obj, ok := out.Result.(map[string]any)
	if !ok || obj["b"] != "two" {
		t.Fatalf("result = %#v, want object with b=two", out.Result)
	}

	multi, err := call("multi", `return 1, "x", true`)
	if err != nil {
		t.Fatalf("multi return failed: %v", err)
	}
	arr, ok := multi.Result.([]any)
	if !ok || len(arr) != 3 {
		t.Fatalf("multi result = %#v, want 3-element slice", multi.Result)
	}

	if _, err := call("bad\x00name", `return 1`); err == nil {
		t.Fatal("expected error for NUL byte in script name")
	}
	if _, err := call("cycle", `local t = {}; t.self = t; return t`); err == nil {
		t.Fatal("expected error for cyclic table return value")
	}
	if _, err := call("mixed", `return {1, a = 2}`); err == nil {
		t.Fatal("expected error for mixed array/object table")
	}
}

//go:build !cgo

package builtin

import (
	"bytes"
	"context"
	"fmt"

	"github.com/mmcdole/lunar"
	"github.com/speed2exe/ag/models"
)

func executeLua(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var stdoutBuf, stderrBuf bytes.Buffer
	s, err := lua.New(lua.Options{
		Libraries: lua.FullLibraries(),
		Stdout:    &stdoutBuf,
		Stderr:    &stderrBuf,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create Lua state: %w", err)
	}
	defer s.Close()

	if err := s.SetContext(ctx); err != nil {
		return nil, fmt.Errorf("failed to attach context to Lua state: %w", err)
	}
	defer func() { _ = s.RemoveContext() }()

	results, err := s.DoString(input.Name, input.Script)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to execute Lua script: %w", err)
	}

	values := make([]any, len(results))
	for i, value := range results {
		values[i], err = luaValueToJSON(value, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("failed to capture Lua result: %w", err)
		}
	}

	return &models.LuaOutput{
		Stdout: stdoutBuf.String(),
		Stderr: stderrBuf.String(),
		Result: unwrapLuaResults(values),
	}, nil
}

func luaTableToJSON(table *lua.Table, ancestors []lua.Value, depth int) (any, error) {
	tableValue := table.Value()
	for _, ancestor := range ancestors {
		if same, applicable := tableValue.SameObject(ancestor); applicable && same {
			return nil, errLuaCyclicTable
		}
	}
	ancestors = append(ancestors, tableValue)

	tb := newLuaTableBuilder()
	previous := lua.Nil()
	for {
		key, value, ok, err := table.Next(previous)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		switch key.Kind() {
		case lua.StringKind:
			name, _ := key.AsString()
			converted, err := luaValueToJSON(value, ancestors, depth+1)
			if err != nil {
				return nil, err
			}
			tb.addString(name, converted)
		case lua.NumberKind:
			number, _ := key.AsNumber()
			if _, ok := luaTableIndex(number); !ok {
				return nil, errLuaInvalidKey
			}
			converted, err := luaValueToJSON(value, ancestors, depth+1)
			if err != nil {
				return nil, err
			}
			_ = tb.addNumber(number, converted)
		default:
			return nil, errLuaInvalidKey
		}
		previous = key
	}
	return tb.finalize()
}

func luaValueToJSON(value lua.Value, ancestors []lua.Value, depth int) (any, error) {
	if depth > luaMaxTableDepth {
		return nil, errLuaMaxDepth
	}
	switch value.Kind() {
	case lua.NilKind:
		return nil, nil
	case lua.BoolKind:
		result, _ := value.AsBool()
		return result, nil
	case lua.NumberKind:
		result, _ := value.AsNumber()
		return validateLuaNumber(result)
	case lua.StringKind:
		result, _ := value.AsString()
		return result, nil
	case lua.TableKind:
		table, _ := value.AsTable()
		return luaTableToJSON(table, ancestors, depth)
	default:
		return nil, fmt.Errorf("Lua return values cannot contain %s values", value.Kind())
	}
}

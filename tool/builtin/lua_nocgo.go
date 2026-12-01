//go:build !cgo

package builtin

import (
	"bytes"
	"fmt"
	"math"

	"github.com/mmcdole/lunar"
	"github.com/speed2exe/ag/models"
)

func executeLua(input *models.LuaInput) (*models.LuaOutput, error) {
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

	results, err := s.DoString(input.Name, input.Script)
	if err != nil {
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
			return nil, fmt.Errorf("Lua return values cannot contain cyclic tables")
		}
	}
	ancestors = append(ancestors, tableValue)

	object := make(map[string]any)
	array := make(map[int]any)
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
			object[name] = converted
		case lua.NumberKind:
			number, _ := key.AsNumber()
			idx, ok := luaTableIndex(number)
			if !ok {
				return nil, fmt.Errorf("Lua return value table keys must be strings or positive integer indices")
			}
			converted, err := luaValueToJSON(value, ancestors, depth+1)
			if err != nil {
				return nil, err
			}
			array[idx] = converted
		default:
			return nil, fmt.Errorf("Lua return value table keys must be strings or positive integer indices")
		}
		previous = key
	}
	return finalizeLuaTable(object, array)
}

func luaValueToJSON(value lua.Value, ancestors []lua.Value, depth int) (any, error) {
	if depth > luaMaxTableDepth {
		return nil, fmt.Errorf("Lua return values exceed maximum nesting depth")
	}
	switch value.Kind() {
	case lua.NilKind:
		return nil, nil
	case lua.BoolKind:
		result, _ := value.AsBool()
		return result, nil
	case lua.NumberKind:
		result, _ := value.AsNumber()
		if math.IsNaN(result) || math.IsInf(result, 0) {
			return nil, fmt.Errorf("Lua return values cannot contain non-finite numbers")
		}
		return result, nil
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

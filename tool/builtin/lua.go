package builtin

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// luaMaxTableDepth bounds recursive Lua-table-to-JSON conversion in both the
// CGo (lua_cgo.go) and pure-Go (lua_nocgo.go) implementations.
const luaMaxTableDepth = 64

var (
	errLuaMaxDepth    = errors.New("Lua return values exceed maximum nesting depth")
	errLuaNonFinite   = errors.New("Lua return values cannot contain non-finite numbers")
	errLuaCyclicTable = errors.New("Lua return values cannot contain cyclic tables")
	errLuaInvalidKey  = errors.New("Lua return value table keys must be strings or positive integer indices")
)

// Lua returns the built-in Lua script execution tool.
// Backed by C Lua via pkg-config when CGo is enabled (lua_cgo.go) and by
// github.com/mmcdole/lunar when CGO_ENABLED=0 (lua_nocgo.go).
func Lua() *tool.Tool {
	return tool.NewJSONTool(
		consts.LuaToolName,
		`Executes Lua scripts and returns stdout, stderr, and the script's return value; multiple returned values are returned as an array.`,
		func(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
			// Reject NUL bytes in both CGo and !cgo modes for parity; C.CString in lua_cgo.go requires NUL-free names.
			if strings.IndexByte(input.Name, 0) >= 0 {
				return nil, fmt.Errorf("Lua script name contains a NUL byte")
			}
			return executeLua(ctx, input)
		},
	)
}

func unwrapLuaResults(values []any) any {
	switch len(values) {
	case 0:
		return nil
	case 1:
		return values[0]
	default:
		return values
	}
}

func validateLuaNumber(number float64) (float64, error) {
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, errLuaNonFinite
	}
	return number, nil
}

func luaTableIndex(number float64) (int, bool) {
	if math.IsNaN(number) || math.IsInf(number, 0) || math.Trunc(number) != number ||
		number < 1 || number >= float64(int(^uint(0)>>1)) {
		return 0, false
	}
	return int(number), true
}

type luaTableBuilder struct {
	object map[string]any
	array  map[int]any
}

func newLuaTableBuilder() luaTableBuilder {
	return luaTableBuilder{
		object: make(map[string]any),
		array:  make(map[int]any),
	}
}

func (b *luaTableBuilder) addString(key string, val any) {
	b.object[key] = val
}

func (b *luaTableBuilder) addNumber(key float64, val any) error {
	idx, ok := luaTableIndex(key)
	if !ok {
		return errLuaInvalidKey
	}
	b.array[idx] = val
	return nil
}

func (b *luaTableBuilder) finalize() (any, error) {
	if len(b.object) > 0 && len(b.array) > 0 {
		return nil, fmt.Errorf("Lua return value tables cannot mix object and array keys")
	}
	if len(b.array) == 0 {
		return b.object, nil
	}
	values := make([]any, len(b.array))
	for i := range values {
		value, ok := b.array[i+1]
		if !ok {
			return nil, fmt.Errorf("Lua return value arrays must use contiguous integer keys starting at 1")
		}
		values[i] = value
	}
	return values, nil
}

//go:build cgo

package builtin

/*
#cgo pkg-config: lua
#include "lua_bridge.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"math"
	"unsafe"
)

const (
	// luaMaxTableDepth bounds recursive Lua-table-to-JSON conversion.
	luaMaxTableDepth = 64
	// luaMaxResultNodes bounds total values visited while converting a Lua result
	// (preventing exponential DAG blowup from shared subtables).
	luaMaxResultNodes = 100000
	// luaMaxStringBytes bounds any single Lua string converted to Go.
	luaMaxStringBytes = 10 * 1024 * 1024
	// luaMaxResultBytes bounds total string bytes copied from Lua into Go across
	// an entire return value (preventing shared-string amplification OOM).
	luaMaxResultBytes = 16 * 1024 * 1024
)

type luaResultBudget struct {
	nodes int
	bytes int
}

var (
	errLuaMaxDepth       = errors.New("Lua return values exceed maximum nesting depth")
	errLuaResultTooLarge = errors.New("Lua return values exceed maximum size")
	errLuaNonFinite      = errors.New("Lua return values cannot contain non-finite numbers")
	errLuaCyclicTable    = errors.New("Lua return values cannot contain cyclic tables")
	errLuaInvalidKey     = errors.New("Lua return value table keys must be strings or positive integer indices")
	errLuaMixedTable     = errors.New("Lua return value tables cannot mix object and array keys")
	errLuaNonContigArray = errors.New("Lua return value arrays must use contiguous integer keys starting at 1")
)

func luaPop(state *C.lua_State, count C.int) {
	C.lua_settop(state, -count-1)
}

func luaNumber(state *C.lua_State, index C.int) float64 {
	return float64(C.lua_tonumberx(state, index, nil))
}

func luaString(state *C.lua_State, index C.int, budget *luaResultBudget) (string, error) {
	var length C.size_t
	text := C.lua_tolstring(state, index, &length)
	if length > luaMaxStringBytes || int(length) > budget.bytes {
		return "", errLuaResultTooLarge
	}
	budget.bytes -= int(length)
	return C.GoStringN(text, C.int(length)), nil
}

func captureLuaResult(ctx context.Context, state *C.lua_State) (any, error) {
	resultCount := int(C.lua_gettop(state))
	if resultCount == 0 {
		return nil, nil
	}

	seen := make(map[unsafe.Pointer]bool)
	budget := luaResultBudget{nodes: luaMaxResultNodes, bytes: luaMaxResultBytes}
	values := make([]any, resultCount)
	for index := range values {
		val, err := readLuaJSONValue(ctx, state, C.int(index-resultCount), seen, 0, &budget)
		if err != nil {
			return nil, err
		}
		values[index] = val
	}
	if len(values) == 1 {
		return values[0], nil
	}
	return values, nil
}

func readLuaJSONValue(
	ctx context.Context,
	state *C.lua_State,
	index C.int,
	seen map[unsafe.Pointer]bool,
	depth int,
	budget *luaResultBudget,
) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if budget.nodes <= 0 {
		return nil, errLuaResultTooLarge
	}
	budget.nodes--
	if depth > luaMaxTableDepth {
		return nil, errLuaMaxDepth
	}
	switch C.lua_type(state, index) {
	case C.LUA_TNIL:
		return nil, nil
	case C.LUA_TBOOLEAN:
		return C.lua_toboolean(state, index) != 0, nil
	case C.LUA_TNUMBER:
		if C.lua_isinteger(state, index) != 0 {
			return int64(C.lua_tointegerx(state, index, nil)), nil
		}
		return validateLuaNumber(luaNumber(state, index))
	case C.LUA_TSTRING:
		return luaString(state, index, budget)
	case C.LUA_TTABLE:
		return readLuaTable(ctx, state, index, seen, depth, budget)
	default:
		return nil, fmt.Errorf("Lua return values cannot contain %s values", C.GoString(C.lua_typename(state, C.lua_type(state, index))))
	}
}

func readLuaTableKey(state *C.lua_State, budget *luaResultBudget) (strKey string, idxKey int, isIndex bool, err error) {
	switch C.lua_type(state, -2) {
	case C.LUA_TSTRING:
		s, err := luaString(state, -2, budget)
		if err != nil {
			return "", 0, false, err
		}
		return s, 0, false, nil
	case C.LUA_TNUMBER:
		if C.lua_isinteger(state, -2) != 0 {
			n := int64(C.lua_tointegerx(state, -2, nil))
			if n < 1 || n > int64(math.MaxInt) {
				return "", 0, false, errLuaInvalidKey
			}
			return "", int(n), true, nil
		}
		idx, ok := luaTableIndex(luaNumber(state, -2))
		if !ok {
			return "", 0, false, errLuaInvalidKey
		}
		return "", idx, true, nil
	default:
		return "", 0, false, errLuaInvalidKey
	}
}

func readLuaTable(
	ctx context.Context,
	state *C.lua_State,
	index C.int,
	seen map[unsafe.Pointer]bool,
	depth int,
	budget *luaResultBudget,
) (any, error) {
	absoluteIndex := C.lua_absindex(state, index)
	pointer := C.lua_topointer(state, absoluteIndex)
	if seen[pointer] {
		return nil, errLuaCyclicTable
	}
	seen[pointer] = true
	defer delete(seen, pointer)

	if C.lua_checkstack(state, 3) == 0 {
		return nil, errors.New("Lua stack overflow")
	}

	var (
		obj map[string]any
		arr map[int]any
	)
	C.lua_pushnil(state)
	for C.lua_next(state, absoluteIndex) != 0 {
		strKey, idxKey, isIndex, err := readLuaTableKey(state, budget)
		if err == nil && ((isIndex && obj != nil) || (!isIndex && arr != nil)) {
			err = errLuaMixedTable
		}
		var value any
		if err == nil {
			value, err = readLuaJSONValue(ctx, state, -1, seen, depth+1, budget)
		}
		if err != nil {
			luaPop(state, 2) // pop both value and key
			return nil, err
		}
		if isIndex {
			if arr == nil {
				arr = make(map[int]any)
			}
			arr[idxKey] = value
		} else {
			if obj == nil {
				obj = make(map[string]any)
			}
			obj[strKey] = value
		}
		luaPop(state, 1) // pop value; leave key for next lua_next
	}

	if len(arr) == 0 {
		if obj == nil {
			return map[string]any{}, nil
		}
		return obj, nil
	}
	values := make([]any, len(arr))
	for i := range values {
		value, ok := arr[i+1]
		if !ok {
			return nil, errLuaNonContigArray
		}
		values[i] = value
	}
	return values, nil
}

func validateLuaNumber(number float64) (float64, error) {
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, errLuaNonFinite
	}
	return number, nil
}

func luaTableIndex(number float64) (int, bool) {
	if math.IsNaN(number) || math.IsInf(number, 0) || math.Trunc(number) != number ||
		number < 1 || number >= float64(math.MaxInt) {
		return 0, false
	}
	return int(number), true
}

//go:build cgo

package builtin

/*
#cgo pkg-config: lua
#include <stdlib.h>
#include "lua_bridge.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"unsafe"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// Lua returns the built-in Lua script execution tool backed by C Lua via CGo.
func Lua() *tool.Tool {
	return tool.NewJSONTool(
		models.LuaToolName,
		`Executes Lua scripts and returns stdout, stderr, and the script's return value; multiple returned values are returned as an array.`,
		executeLua,
	)
}

func executeLua(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
	// C.CString requires NUL-free script names.
	if strings.IndexByte(input.Name, 0) >= 0 {
		return nil, errors.New("Lua script name contains a NUL byte")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var cancelFlag C.int
	var cancelPtr *C.int
	if ctx.Done() != nil {
		cancelPtr = &cancelFlag
		stop := context.AfterFunc(ctx, func() { C.ag_cancel_flag_set(cancelPtr) })
		defer stop()
	}

	name := C.CString(input.Name)
	defer C.free(unsafe.Pointer(name))
	script := C.CBytes([]byte(input.Script))
	defer C.free(script)

	var sess C.ag_lua_session
	defer C.ag_lua_close(&sess)

	if errMsg := C.ag_lua_run(&sess, name, (*C.char)(script), C.size_t(len(input.Script)), cancelPtr); errMsg != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("failed to execute Lua script: %s", C.GoString(errMsg))
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	result, err := captureLuaResult(ctx, sess.state)
	if err != nil {
		return nil, fmt.Errorf("failed to capture Lua result: %w", err)
	}

	readOutput := func(file *C.FILE) (string, error) {
		var (
			size      C.size_t
			truncated C.int
		)
		data := C.ag_lua_read_file(file, maxOutputBytes, &size, &truncated)
		if data == nil {
			return "", errors.New("failed to execute Lua script: failed to read Lua output buffers")
		}
		defer C.free(unsafe.Pointer(data))
		out := C.GoStringN(data, C.int(size))
		if truncated != 0 {
			out += outputTruncatedSuffix
		}
		return out, nil
	}

	stdout, err := readOutput(sess.streams[C.AG_STREAM_STDOUT])
	if err != nil {
		return nil, err
	}
	stderr, err := readOutput(sess.streams[C.AG_STREAM_STDERR])
	if err != nil {
		return nil, err
	}

	return &models.LuaOutput{
		Stdout: stdout,
		Stderr: stderr,
		Result: result,
	}, nil
}

const (
	// luaMaxTableDepth bounds recursive Lua-table-to-JSON conversion.
	luaMaxTableDepth = 64
	// luaMaxResultNodes bounds total values visited while converting a Lua result
	// (preventing exponential DAG blowup from shared subtables).
	luaMaxResultNodes = 100000
	// luaMaxResultBytes bounds total string bytes copied from Lua into Go across
	// an entire return value (preventing shared-string amplification OOM).
	luaMaxResultBytes = 16 * 1024 * 1024
)

type luaDecoder struct {
	ctx   context.Context
	state *C.lua_State
	seen  map[unsafe.Pointer]bool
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

func captureLuaResult(ctx context.Context, state *C.lua_State) (any, error) {
	resultCount := int(C.lua_gettop(state))
	if resultCount == 0 {
		return nil, nil
	}
	if resultCount > luaMaxResultNodes {
		return nil, errLuaResultTooLarge
	}

	d := luaDecoder{
		ctx:   ctx,
		state: state,
		nodes: luaMaxResultNodes,
		bytes: luaMaxResultBytes,
	}
	if resultCount == 1 {
		return d.readValue(-1, 0)
	}
	values := make([]any, resultCount)
	for index := range values {
		val, err := d.readValue(C.int(index-resultCount), 0)
		if err != nil {
			return nil, err
		}
		values[index] = val
	}
	return values, nil
}

func (d *luaDecoder) readString(index C.int) (string, error) {
	var length C.size_t
	text := C.lua_tolstring(d.state, index, &length)
	if length > C.size_t(d.bytes) {
		return "", errLuaResultTooLarge
	}
	d.bytes -= int(length)
	return C.GoStringN(text, C.int(length)), nil
}

func (d *luaDecoder) readValue(index C.int, depth int) (any, error) {
	if err := d.ctx.Err(); err != nil {
		return nil, err
	}
	if d.nodes <= 0 {
		return nil, errLuaResultTooLarge
	}
	d.nodes--
	if depth > luaMaxTableDepth {
		return nil, errLuaMaxDepth
	}
	switch typ := C.lua_type(d.state, index); typ {
	case C.LUA_TNIL:
		return nil, nil
	case C.LUA_TBOOLEAN:
		return C.lua_toboolean(d.state, index) != 0, nil
	case C.LUA_TNUMBER:
		if C.lua_isinteger(d.state, index) != 0 {
			return int64(C.lua_tointegerx(d.state, index, nil)), nil
		}
		number := float64(C.lua_tonumberx(d.state, index, nil))
		if math.IsNaN(number) || math.IsInf(number, 0) {
			return 0, errLuaNonFinite
		}
		return number, nil
	case C.LUA_TSTRING:
		return d.readString(index)
	case C.LUA_TTABLE:
		return d.readTable(index, depth)
	default:
		return nil, fmt.Errorf("Lua return values cannot contain %s values", C.GoString(C.lua_typename(d.state, typ)))
	}
}

func (d *luaDecoder) readTable(index C.int, depth int) (any, error) {
	absoluteIndex := C.lua_absindex(d.state, index)
	pointer := C.lua_topointer(d.state, absoluteIndex)
	if d.seen[pointer] {
		return nil, errLuaCyclicTable
	}
	if d.seen == nil {
		d.seen = make(map[unsafe.Pointer]bool)
	}
	d.seen[pointer] = true
	defer delete(d.seen, pointer)

	if C.lua_checkstack(d.state, 3) == 0 {
		return nil, errors.New("Lua stack overflow")
	}

	var (
		obj map[string]any
		arr map[int]any
	)
	top := C.lua_gettop(d.state)
	defer C.lua_settop(d.state, top)
	C.lua_pushnil(d.state)
	for C.lua_next(d.state, absoluteIndex) != 0 {
		switch C.lua_type(d.state, -2) {
		case C.LUA_TSTRING:
			if arr != nil {
				return nil, errLuaMixedTable
			}
			key, err := d.readString(-2)
			if err != nil {
				return nil, err
			}
			value, err := d.readValue(-1, depth+1)
			if err != nil {
				return nil, err
			}
			if obj == nil {
				obj = make(map[string]any)
			}
			obj[key] = value
		case C.LUA_TNUMBER:
			var isInt C.int
			n := int64(C.lua_tointegerx(d.state, -2, &isInt))
			if isInt == 0 || n < 1 || n > int64(math.MaxInt) {
				return nil, errLuaInvalidKey
			}
			if obj != nil {
				return nil, errLuaMixedTable
			}
			value, err := d.readValue(-1, depth+1)
			if err != nil {
				return nil, err
			}
			if arr == nil {
				arr = make(map[int]any)
			}
			arr[int(n)] = value
		default:
			return nil, errLuaInvalidKey
		}
		C.lua_settop(d.state, -2) // pop value; leave key for next lua_next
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

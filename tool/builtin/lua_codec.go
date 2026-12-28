//go:build cgo

package builtin

/*
#cgo pkg-config: lua
#include <lua.h>
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"unsafe"
)

const (
	// luaMaxTableDepth bounds recursive Lua-table-to-JSON conversion.
	luaMaxTableDepth = 64
	// luaMaxResultNodes bounds total values visited while converting Lua values
	// (preventing exponential DAG blowup from shared subtables).
	luaMaxResultNodes = 100000
	// luaMaxResultBytes bounds total string bytes transferred between Go and Lua
	// (preventing shared-string amplification OOM).
	luaMaxResultBytes = 16 * 1024 * 1024
)

var (
	errLuaInputTooLarge  = errors.New("Lua input exceeds maximum size")
	errLuaInputTooDeep   = errors.New("Lua input exceeds maximum nesting depth")
	errLuaResultTooLarge = errors.New("Lua return values exceed maximum size")
	errLuaResultTooDeep  = errors.New("Lua return values exceed maximum nesting depth")
	errLuaNonFinite      = errors.New("Lua return values cannot contain non-finite numbers")
	errLuaCyclicTable    = errors.New("Lua return values cannot contain cyclic tables")
	errLuaInvalidKey     = errors.New("Lua return value table keys must be strings or positive integer indices")
	errLuaMixedTable     = errors.New("Lua return value tables cannot mix object and array keys")
)

type luaBudget struct {
	ctx      context.Context
	nodes    int
	bytes    int
	tooLarge error
	tooDeep  error
}

func newLuaBudget(ctx context.Context, tooLarge, tooDeep error) luaBudget {
	return luaBudget{
		ctx:      ctx,
		nodes:    luaMaxResultNodes,
		bytes:    luaMaxResultBytes,
		tooLarge: tooLarge,
		tooDeep:  tooDeep,
	}
}

func (b *luaBudget) step(depth int) error {
	if (luaMaxResultNodes-b.nodes)&0xff == 0 {
		if err := b.ctx.Err(); err != nil {
			return err
		}
	}
	if b.nodes <= 0 {
		return b.tooLarge
	}
	b.nodes--
	if depth > luaMaxTableDepth {
		return b.tooDeep
	}
	return nil
}

func (b *luaBudget) takeBytes(n uint64) error {
	if n > uint64(b.bytes) {
		return b.tooLarge
	}
	b.bytes -= int(n)
	return nil
}

type luaEncoder struct {
	luaBudget
	state *C.lua_State
	dec   *jsontext.Decoder
}

func pushLuaJSONObject(ctx context.Context, state *C.lua_State, raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		C.lua_createtable(state, 0, 0)
		return nil
	}
	enc := luaEncoder{
		luaBudget: newLuaBudget(ctx, errLuaInputTooLarge, errLuaInputTooDeep),
		state:     state,
		dec:       jsontext.NewDecoder(bytes.NewReader(trimmed)),
	}
	if enc.dec.PeekKind() != '{' {
		if _, err := enc.dec.ReadToken(); err != nil {
			return err
		}
		return errors.New("tool input must be a JSON object")
	}
	if err := enc.pushValue(0); err != nil {
		return err
	}
	if _, err := enc.dec.ReadToken(); !errors.Is(err, io.EOF) {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return err
	}
	return nil
}

func (e *luaEncoder) pushString(s string) error {
	if err := e.takeBytes(uint64(len(s))); err != nil {
		return err
	}
	C.lua_pushlstring(e.state, cStringPtr(s), C.size_t(len(s)))
	return nil
}

func (e *luaEncoder) pushValue(depth int) error {
	if err := e.step(depth); err != nil {
		return err
	}
	tok, err := e.dec.ReadToken()
	if err != nil {
		return err
	}
	switch tok.Kind() {
	case 'n':
		C.lua_pushnil(e.state)
		return nil
	case 't':
		C.lua_pushboolean(e.state, 1)
		return nil
	case 'f':
		C.lua_pushboolean(e.state, 0)
		return nil
	case '"':
		return e.pushString(tok.String())
	case '0':
		if n, err := tok.Int(); err == nil {
			C.lua_pushinteger(e.state, C.lua_Integer(n))
			return nil
		}
		f, err := tok.Float()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return errors.New("Lua input contains non-finite number")
		}
		C.lua_pushnumber(e.state, C.lua_Number(f))
		return nil
	case '{':
		if C.lua_checkstack(e.state, 4) == 0 {
			return errors.New("Lua stack overflow")
		}
		C.lua_createtable(e.state, 0, 0)
		for e.dec.PeekKind() != '}' {
			keyTok, err := e.dec.ReadToken()
			if err != nil {
				return err
			}
			if err := e.pushString(keyTok.String()); err != nil {
				return err
			}
			if err := e.pushValue(depth + 1); err != nil {
				return err
			}
			C.lua_rawset(e.state, -3)
		}
		_, err := e.dec.ReadToken()
		return err
	case '[':
		if C.lua_checkstack(e.state, 3) == 0 {
			return errors.New("Lua stack overflow")
		}
		C.lua_createtable(e.state, 0, 0)
		for idx := C.lua_Integer(1); e.dec.PeekKind() != ']'; idx++ {
			if err := e.pushValue(depth + 1); err != nil {
				return err
			}
			C.lua_rawseti(e.state, -2, idx)
		}
		_, err := e.dec.ReadToken()
		return err
	default:
		return fmt.Errorf("unexpected JSON token %v", tok.Kind())
	}
}

type luaDecoder struct {
	luaBudget
	state *C.lua_State
	seen  map[unsafe.Pointer]bool
}

func newLuaDecoder(ctx context.Context, state *C.lua_State) luaDecoder {
	return luaDecoder{
		luaBudget: newLuaBudget(ctx, errLuaResultTooLarge, errLuaResultTooDeep),
		state:     state,
	}
}

func captureLuaResult(ctx context.Context, state *C.lua_State) (any, error) {
	resultCount := int(C.lua_gettop(state))
	if resultCount == 0 {
		return nil, nil
	}
	if resultCount > luaMaxResultNodes {
		return nil, errLuaResultTooLarge
	}

	d := newLuaDecoder(ctx, state)
	if resultCount == 1 {
		return d.readValue(1, 0)
	}
	values := make([]any, resultCount)
	for i := range values {
		val, err := d.readValue(C.int(i+1), 0)
		if err != nil {
			return nil, err
		}
		values[i] = val
	}
	return values, nil
}

func (d *luaDecoder) readString(index C.int) (string, error) {
	var length C.size_t
	text := C.lua_tolstring(d.state, index, &length)
	if err := d.takeBytes(uint64(length)); err != nil {
		return "", err
	}
	return C.GoStringN(text, C.int(length)), nil
}

func (d *luaDecoder) readValue(index C.int, depth int) (any, error) {
	if err := d.step(depth); err != nil {
		return nil, err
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
		var (
			strKey string
			intKey int
			isStr  bool
		)
		switch C.lua_type(d.state, -2) {
		case C.LUA_TSTRING:
			if arr != nil {
				return nil, errLuaMixedTable
			}
			var err error
			if strKey, err = d.readString(-2); err != nil {
				return nil, err
			}
			isStr = true
		case C.LUA_TNUMBER:
			var isInt C.int
			n := int64(C.lua_tointegerx(d.state, -2, &isInt))
			if isInt == 0 || n < 1 || n > int64(math.MaxInt) {
				return nil, errLuaInvalidKey
			}
			if obj != nil {
				return nil, errLuaMixedTable
			}
			intKey = int(n)
		default:
			return nil, errLuaInvalidKey
		}
		val, err := d.readValue(-1, depth+1)
		if err != nil {
			return nil, err
		}
		if isStr {
			if obj == nil {
				obj = make(map[string]any)
			}
			obj[strKey] = val
		} else {
			if arr == nil {
				arr = make(map[int]any)
			}
			arr[intKey] = val
		}
		C.lua_settop(d.state, -2) // pop value; leave key for next lua_next
	}

	if arr == nil {
		if obj == nil {
			return map[string]any{}, nil
		}
		return obj, nil
	}
	values := make([]any, len(arr))
	for i := range values {
		value, ok := arr[i+1]
		if !ok {
			return nil, errors.New("Lua return value arrays must use contiguous integer keys starting at 1")
		}
		values[i] = value
	}
	return values, nil
}

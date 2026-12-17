//go:build cgo

package builtin

/*
#cgo pkg-config: lua
#include <stdatomic.h>
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <lua.h>
#include <lauxlib.h>
#include <lualib.h>

#define AG_LUA_CANCEL_HOOK_COUNT 10000

enum {
	AG_STREAM_STDIN = 0,
	AG_STREAM_STDOUT = 1,
	AG_STREAM_STDERR = 2,
	AG_STREAM_COUNT = 3
};

typedef struct {
	lua_State *state;
	FILE *streams[AG_STREAM_COUNT];
	atomic_int cancel_flag;
	int warn_on;
	int warn_cont;
} ag_lua_session;

static void ag_lua_warn(void *ud, const char *msg, int tocont) {
	ag_lua_session *sess = (ag_lua_session *)ud;
	if (sess == NULL || sess->streams[AG_STREAM_STDERR] == NULL || msg == NULL) {
		return;
	}
	if (!sess->warn_cont && !tocont && msg[0] == '@') {
		if (strcmp(msg, "@off") == 0) {
			sess->warn_on = 0;
		} else if (strcmp(msg, "@on") == 0) {
			sess->warn_on = 1;
		}
		return;
	}
	if (!sess->warn_on) {
		return;
	}
	if (!sess->warn_cont) {
		fputs("Lua warning: ", sess->streams[AG_STREAM_STDERR]);
	}
	fputs(msg, sess->streams[AG_STREAM_STDERR]);
	if (tocont) {
		sess->warn_cont = 1;
	} else {
		fputc('\n', sess->streams[AG_STREAM_STDERR]);
		sess->warn_cont = 0;
	}
}

static ag_lua_session *ag_lua_new(void) {
	ag_lua_session *sess = calloc(1, sizeof(ag_lua_session));
	if (sess != NULL) {
		atomic_init(&sess->cancel_flag, 0);
	}
	return sess;
}

static void ag_lua_cancel(ag_lua_session *sess) {
	atomic_store_explicit(&sess->cancel_flag, 1, memory_order_release);
}

static void ag_cancel_hook(lua_State *state, lua_Debug *ar) {
	(void)ar;
	atomic_int *flag = *(atomic_int **)lua_getextraspace(state);
	if (flag != NULL && atomic_load_explicit(flag, memory_order_acquire) != 0) {
		// Re-arm at count=1 so cancellation fires immediately even if caught.
		lua_sethook(state, ag_cancel_hook, LUA_MASKCOUNT, 1);
		luaL_error(state, "Lua execution cancelled");
	}
}

static int ag_lua_install_hook(lua_State *state) {
	lua_State *co = lua_tothread(state, 1);
	if (co != NULL) {
		lua_sethook(co, ag_cancel_hook, LUA_MASKCOUNT, AG_LUA_CANCEL_HOOK_COUNT);
	}
	return 0;
}

static long ag_lua_file_len(FILE *file) {
	if (fflush(file) != 0 || fseek(file, 0, SEEK_END) != 0) {
		return -1;
	}
	long length = ftell(file);
	if (length < 0 || fseek(file, 0, SEEK_SET) != 0) {
		return -1;
	}
	return length;
}

static void ag_lua_close(ag_lua_session *sess) {
	if (sess == NULL) {
		return;
	}
	if (sess->state != NULL) {
		lua_close(sess->state);
	}
	for (int i = 0; i < AG_STREAM_COUNT; i++) {
		if (sess->streams[i] != NULL) {
			fclose(sess->streams[i]);
		}
	}
	free(sess);
}

static int ag_lua_tostring(lua_State *L) {
	luaL_tolstring(L, 1, NULL);
	return 1;
}

static const char *ag_lua_error_msg(lua_State *L) {
	if (lua_type(L, -1) != LUA_TSTRING) {
		lua_pushcfunction(L, ag_lua_tostring);
		lua_insert(L, -2);
		lua_pcall(L, 1, 1, 0);
	}
	const char *msg = lua_type(L, -1) == LUA_TSTRING ? lua_tostring(L, -1) : NULL;
	return msg != NULL ? msg : "unknown Lua error";
}

static const char *ag_lua_init(
	ag_lua_session *sess,
	const char *setup,
	size_t setup_size,
	const char *pkg_path,
	size_t pkg_path_len
) {
	static const char *const stream_names[AG_STREAM_COUNT] = {"stdin", "stdout", "stderr"};

	sess->state = luaL_newstate();
	if (sess->state == NULL) {
		return "failed to create Lua state";
	}

	*(atomic_int **)lua_getextraspace(sess->state) = &sess->cancel_flag;
	lua_setwarnf(sess->state, ag_lua_warn, sess);

	luaL_openlibs(sess->state);
	lua_getglobal(sess->state, "io");
	for (int i = 0; i < AG_STREAM_COUNT; i++) {
		sess->streams[i] = tmpfile();
		if (sess->streams[i] == NULL) {
			return "failed to create Lua IO buffers";
		}
		lua_getfield(sess->state, -1, stream_names[i]);
		luaL_Stream *stream = luaL_testudata(sess->state, -1, LUA_FILEHANDLE);
		if (stream == NULL) {
			return "failed to redirect Lua IO streams";
		}
		stream->f = sess->streams[i];
		lua_pop(sess->state, 1);
	}
	lua_pop(sess->state, 1);

	lua_sethook(sess->state, ag_cancel_hook, LUA_MASKCOUNT, AG_LUA_CANCEL_HOOK_COUNT);

	int status = luaL_loadbufferx(sess->state, setup, setup_size, "=sandbox", "t");
	if (status == LUA_OK) {
		lua_pushcfunction(sess->state, ag_lua_install_hook);
		lua_pushlstring(sess->state, pkg_path, pkg_path_len);
		status = lua_pcall(sess->state, 2, 0, 0);
	}
	if (status != LUA_OK) {
		return ag_lua_error_msg(sess->state);
	}
	return NULL;
}

static const char *ag_lua_load(
	lua_State *L,
	const char *name,
	const char *script,
	size_t script_size
) {
	if (luaL_loadbufferx(L, script, script_size, name, "t") != LUA_OK) {
		return ag_lua_error_msg(L);
	}
	return NULL;
}

static const char *ag_lua_pcall(lua_State *L, int nargs, int nresults) {
	if (lua_pcall(L, nargs, nresults, 0) != LUA_OK) {
		return ag_lua_error_msg(L);
	}
	return NULL;
}
*/
import "C"

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"unsafe"

	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// Lua returns the built-in Lua script execution tool backed by C Lua via CGo.
// Any non-empty extraPkgPaths are prepended to Lua's default package.path.
func Lua(extraPkgPaths ...string) *tool.Tool {
	pkgPath := strings.Join(slices.DeleteFunc(slices.Clone(extraPkgPaths), func(s string) bool {
		return s == ""
	}), ";")
	return tool.NewJSONTool(
		models.LuaToolName,
		`Executes Lua scripts and returns stdout, stderr, and the script's return value; multiple returned values are returned as an array.`,
		func(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
			return executeLua(ctx, pkgPath, input)
		},
	)
}

// luaSandboxScript strips process-destructive, shell-spawning, thread-unsafe,
// and native-loader APIs (including Lua 5.4 C library searchers 3 and 4),
// redirects print() to io.stdout, propagates cancellation hooks to coroutines,
// and restricts chunk loaders to text mode.
const luaSandboxScript = `
local install_hook, pkg_path = ...
local stdout, select, tostring, concat, error, assert, type = io.stdout, select, tostring, table.concat, error, assert, type
debug, package.loaded.debug, os.exit, os.setlocale, os.execute, io.popen, package.loadlib = nil
package.cpath = ''
package.searchers[3], package.searchers[4] = nil
if pkg_path ~= '' then
	package.path = package.path ~= '' and (pkg_path .. ';' .. package.path) or pkg_path
end

function print(...)
	local t = {...}
	for i = 1, select('#', ...) do t[i] = tostring(t[i]) end
	stdout:write(concat(t, '\t'), '\n')
end

local orig_create, resume = coroutine.create, coroutine.resume
local function safe_create(fn)
	local co = orig_create(fn)
	install_hook(co)
	return co
end
coroutine.create = safe_create
local function check_resume(ok, ...)
	if not ok then error((...), 2) end
	return ...
end
function coroutine.wrap(fn)
	local co = safe_create(fn)
	return function(...) return check_resume(resume(co, ...)) end
end

local orig_load = load
function load(chunk, chunkname, mode, ...)
	if mode ~= nil and mode ~= 't' then return nil, 'binary chunks are not allowed' end
	return orig_load(chunk, chunkname, 't', ...)
end
local orig_loadfile = loadfile
local function safe_loadfile(filename, mode, ...)
	if type(filename) ~= 'string' then return nil, 'filename must be a string' end
	if mode ~= nil and mode ~= 't' then return nil, 'binary chunks are not allowed' end
	return orig_loadfile(filename, 't', ...)
end
loadfile = safe_loadfile
function dofile(filename) return assert(safe_loadfile(filename))() end
local pkg, searchpath = package, package.searchpath
package.searchers[2] = function(name)
	local filename, err = searchpath(name, pkg.path)
	if not filename then return err end
	local fn, load_err = safe_loadfile(filename)
	if not fn then
		error("error loading module '" .. name .. "' from file '" .. filename .. "':\n\t" .. tostring(load_err), 2)
	end
	return fn, filename
end
`

const luaProbeModuleScript = `
local mod_name = ...
local require, type, error = require, type, error
if package.loaded[mod_name] ~= nil then
	error("module name conflicts with Lua standard library", 0)
end
local m = require(mod_name)
if type(m) ~= 'table' then
	error("module must return a table", 0)
end
if type(m.call) ~= 'function' then
	error("module field 'call' must be a function", 0)
end
local name, desc, schema = m.name, m.description, m.input_schema
if name ~= nil and type(name) ~= 'string' then
	error("module field 'name' must be a string", 0)
end
if desc ~= nil and type(desc) ~= 'string' then
	error("module field 'description' must be a string", 0)
end
if schema ~= nil and type(schema) ~= 'table' then
	error("module field 'input_schema' must be a table", 0)
end
return name, desc, schema
`

const luaCallModuleScript = `
local mod_name, args = ...
local require, type, error = require, type, error
local m = require(mod_name)
if type(m) ~= 'table' then
	error("module must return a table", 0)
end
local call = m.call
if type(call) ~= 'function' then
	error("module field 'call' must be a function", 0)
end
return call(args)
`

var emptyCChar C.char

// cStringPtr returns a non-nil C pointer to s's bytes (or an empty NUL byte
// when s is empty) so length-delimited C Lua APIs never receive NULL.
func cStringPtr(s string) *C.char {
	if len(s) == 0 {
		return &emptyCChar
	}
	return (*C.char)(unsafe.Pointer(unsafe.StringData(s)))
}

func withLuaSession[T any](ctx context.Context, pkgPath string, fn func(sess *C.ag_lua_session) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	sess := C.ag_lua_new()
	if sess == nil {
		return zero, errors.New("failed to allocate Lua session")
	}
	defer C.ag_lua_close(sess)
	if ctx.Done() != nil {
		done := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(done)
			C.ag_lua_cancel(sess)
		})
		defer func() {
			if !stop() {
				<-done
			}
		}()
	}
	errMsg := C.ag_lua_init(
		sess,
		cStringPtr(luaSandboxScript), C.size_t(len(luaSandboxScript)),
		cStringPtr(pkgPath), C.size_t(len(pkgPath)),
	)
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if errMsg != nil {
		return zero, fmt.Errorf("failed to initialize Lua VM: %s", C.GoString(errMsg))
	}
	return fn(sess)
}

func runLuaChunk(ctx context.Context, state *C.lua_State, name, script string, nargs, nresults C.int, pushArgs func() error) error {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	if errMsg := C.ag_lua_load(state, cName, cStringPtr(script), C.size_t(len(script))); errMsg != nil {
		return errors.New(C.GoString(errMsg))
	}
	if pushArgs != nil {
		if err := pushArgs(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
	}
	errMsg := C.ag_lua_pcall(state, nargs, nresults)
	if err := ctx.Err(); err != nil {
		return err
	}
	if errMsg != nil {
		return errors.New(C.GoString(errMsg))
	}
	return nil
}

func readLuaFile(file *C.FILE) (string, error) {
	const readErr = "failed to read Lua output buffers"
	n := int64(C.ag_lua_file_len(file))
	if n < 0 {
		return "", errors.New(readErr)
	}
	if n == 0 {
		return "", nil
	}
	buf := make([]byte, min(n, maxOutputBytes))
	if C.fread(unsafe.Pointer(unsafe.SliceData(buf)), 1, C.size_t(len(buf)), file) != C.size_t(len(buf)) {
		return "", errors.New(readErr)
	}
	if n > maxOutputBytes {
		return string(buf) + outputTruncatedSuffix, nil
	}
	return string(buf), nil
}

func captureLuaOutput(ctx context.Context, sess *C.ag_lua_session) (stdout, stderr string, result any, err error) {
	result, err = captureLuaResult(ctx, sess.state)
	if err != nil {
		if ctx.Err() != nil {
			return "", "", nil, ctx.Err()
		}
		return "", "", nil, fmt.Errorf("failed to capture Lua result: %w", err)
	}
	stdout, err = readLuaFile(sess.streams[C.AG_STREAM_STDOUT])
	if err != nil {
		return "", "", nil, err
	}
	stderr, err = readLuaFile(sess.streams[C.AG_STREAM_STDERR])
	if err != nil {
		return "", "", nil, err
	}
	return stdout, stderr, result, nil
}

func executeLua(ctx context.Context, pkgPath string, input *models.LuaInput) (*models.LuaOutput, error) {
	// C.CString requires NUL-free script names.
	if strings.IndexByte(input.Name, 0) >= 0 {
		return nil, errors.New("Lua script name contains a NUL byte")
	}
	return withLuaSession(ctx, pkgPath, func(sess *C.ag_lua_session) (*models.LuaOutput, error) {
		if err := runLuaChunk(ctx, sess.state, input.Name, input.Script, 0, C.LUA_MULTRET, nil); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("failed to execute Lua script: %w", err)
		}
		stdout, stderr, result, err := captureLuaOutput(ctx, sess)
		if err != nil {
			return nil, err
		}
		return &models.LuaOutput{
			Stdout: stdout,
			Stderr: stderr,
			Result: result,
		}, nil
	})
}

type luaModuleMeta struct {
	name        string
	description string
	inputSchema []byte
}

func probeLuaModule(ctx context.Context, pkgPath, modName string) (*luaModuleMeta, error) {
	return withLuaSession(ctx, pkgPath, func(sess *C.ag_lua_session) (*luaModuleMeta, error) {
		if err := runLuaChunk(ctx, sess.state, "=probe", luaProbeModuleScript, 1, 3, func() error {
			C.lua_pushlstring(sess.state, cStringPtr(modName), C.size_t(len(modName)))
			return nil
		}); err != nil {
			return nil, err
		}

		d := luaDecoder{
			ctx:   ctx,
			state: sess.state,
			nodes: luaMaxResultNodes,
			bytes: luaMaxResultBytes,
		}
		meta := &luaModuleMeta{
			name:        modName,
			inputSchema: []byte(`{"type":"object"}`),
		}
		if C.lua_type(sess.state, 1) == C.LUA_TSTRING {
			name, err := d.readString(1)
			if err != nil {
				return nil, fmt.Errorf("invalid 'name': %w", err)
			}
			meta.name = name
		}
		if C.lua_type(sess.state, 2) == C.LUA_TSTRING {
			desc, err := d.readString(2)
			if err != nil {
				return nil, fmt.Errorf("invalid 'description': %w", err)
			}
			meta.description = desc
		}
		if C.lua_type(sess.state, 3) == C.LUA_TTABLE {
			rawSchema, err := d.readTable(3, 0)
			if err != nil {
				return nil, fmt.Errorf("invalid 'input_schema': %w", err)
			}
			schemaObj, ok := rawSchema.(map[string]any)
			if !ok {
				return nil, errors.New("module field 'input_schema' must be a JSON Schema object")
			}
			if typ, exists := schemaObj["type"]; !exists {
				schemaObj["type"] = "object"
			} else if typ != "object" {
				return nil, fmt.Errorf("module field 'input_schema.type' must be \"object\", got %v", typ)
			}
			bs, err := json.Marshal(schemaObj, json.Deterministic(true))
			if err != nil {
				return nil, fmt.Errorf("failed to marshal 'input_schema': %w", err)
			}
			meta.inputSchema = bs
		}
		return meta, nil
	})
}

func executeLuaModuleFunc(ctx context.Context, pkgPath, modName string, args []byte) (*luaFuncOutput, error) {
	return withLuaSession(ctx, pkgPath, func(sess *C.ag_lua_session) (*luaFuncOutput, error) {
		if err := runLuaChunk(ctx, sess.state, "=call", luaCallModuleScript, 2, C.LUA_MULTRET, func() error {
			C.lua_pushlstring(sess.state, cStringPtr(modName), C.size_t(len(modName)))
			return pushLuaJSONObject(ctx, sess.state, args)
		}); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("failed to execute Lua function %s: %w", modName, err)
		}
		stdout, stderr, result, err := captureLuaOutput(ctx, sess)
		if err != nil {
			return nil, err
		}
		return &luaFuncOutput{
			Stdout: stdout,
			Stderr: stderr,
			Result: result,
		}, nil
	})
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

type luaEncoder struct {
	ctx   context.Context
	state *C.lua_State
	dec   *jsontext.Decoder
	nodes int
	bytes int
}

func pushLuaJSONObject(ctx context.Context, state *C.lua_State, raw []byte) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		C.lua_createtable(state, 0, 0)
		return nil
	}
	enc := luaEncoder{
		ctx:   ctx,
		state: state,
		dec:   jsontext.NewDecoder(bytes.NewReader(trimmed)),
		nodes: luaMaxResultNodes,
		bytes: luaMaxResultBytes,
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
	if len(s) > e.bytes {
		return errors.New("Lua input exceeds maximum size")
	}
	e.bytes -= len(s)
	C.lua_pushlstring(e.state, cStringPtr(s), C.size_t(len(s)))
	return nil
}

func (e *luaEncoder) pushValue(depth int) error {
	if (luaMaxResultNodes-e.nodes)&0xff == 0 {
		if err := e.ctx.Err(); err != nil {
			return err
		}
	}
	if e.nodes <= 0 {
		return errors.New("Lua input exceeds maximum size")
	}
	e.nodes--
	if depth > luaMaxTableDepth {
		return errors.New("Lua input exceeds maximum nesting depth")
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
	ctx   context.Context
	state *C.lua_State
	seen  map[unsafe.Pointer]bool
	nodes int
	bytes int
}

var (
	errLuaResultTooLarge = errors.New("Lua return values exceed maximum size")
	errLuaNonFinite      = errors.New("Lua return values cannot contain non-finite numbers")
	errLuaCyclicTable    = errors.New("Lua return values cannot contain cyclic tables")
	errLuaInvalidKey     = errors.New("Lua return value table keys must be strings or positive integer indices")
	errLuaMixedTable     = errors.New("Lua return value tables cannot mix object and array keys")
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
	if length > C.size_t(d.bytes) {
		return "", errLuaResultTooLarge
	}
	d.bytes -= int(length)
	return C.GoStringN(text, C.int(length)), nil
}

func (d *luaDecoder) readValue(index C.int, depth int) (any, error) {
	if (luaMaxResultNodes-d.nodes)&0xff == 0 {
		if err := d.ctx.Err(); err != nil {
			return nil, err
		}
	}
	if d.nodes <= 0 {
		return nil, errLuaResultTooLarge
	}
	d.nodes--
	if depth > luaMaxTableDepth {
		return nil, errors.New("Lua return values exceed maximum nesting depth")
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

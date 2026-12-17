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

static const char *ag_lua_run(
	ag_lua_session *sess,
	const char *setup,
	size_t setup_size,
	const char *name,
	const char *script,
	size_t script_size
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
		status = lua_pcall(sess->state, 1, 0, 0);
	}
	if (status == LUA_OK) {
		status = luaL_loadbufferx(sess->state, script, script_size, name, "t");
	}
	if (status == LUA_OK) {
		status = lua_pcall(sess->state, 0, LUA_MULTRET, 0);
	}
	if (status != LUA_OK) {
		if (lua_type(sess->state, -1) != LUA_TSTRING) {
			lua_pushcfunction(sess->state, ag_lua_tostring);
			lua_insert(sess->state, -2);
			lua_pcall(sess->state, 1, 1, 0);
		}
		const char *msg = lua_type(sess->state, -1) == LUA_TSTRING ? lua_tostring(sess->state, -1) : NULL;
		return msg != NULL ? msg : "unknown Lua error";
	}
	return NULL;
}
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

// luaSandboxScript strips process-destructive, shell-spawning, thread-unsafe,
// and native-loader APIs (including Lua 5.4 C library searchers 3 and 4),
// redirects print() to io.stdout, propagates cancellation hooks to coroutines,
// and restricts chunk loaders to text mode.
const luaSandboxScript = `
local install_hook = ...
local stdout, select, tostring, concat, error, assert, type = io.stdout, select, tostring, table.concat, error, assert, type
debug, package.loaded.debug, os.exit, os.setlocale, os.execute, io.popen, package.loadlib = nil
package.cpath = ''
package.searchers[3], package.searchers[4] = nil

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

func readLuaFile(file *C.FILE) (string, error) {
	const readErr = "failed to execute Lua script: failed to read Lua output buffers"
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

func executeLua(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
	// C.CString requires NUL-free script names.
	if strings.IndexByte(input.Name, 0) >= 0 {
		return nil, errors.New("Lua script name contains a NUL byte")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sess := C.ag_lua_new()
	if sess == nil {
		return nil, errors.New("failed to allocate Lua session")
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

	name := C.CString(input.Name)
	defer C.free(unsafe.Pointer(name))

	setupPtr := (*C.char)(unsafe.Pointer(unsafe.StringData(luaSandboxScript)))
	scriptPtr := (*C.char)(unsafe.Pointer(unsafe.StringData(input.Script)))
	errMsg := C.ag_lua_run(sess, setupPtr, C.size_t(len(luaSandboxScript)), name, scriptPtr, C.size_t(len(input.Script)))
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if errMsg != nil {
		return nil, fmt.Errorf("failed to execute Lua script: %s", C.GoString(errMsg))
	}

	result, err := captureLuaResult(ctx, sess.state)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to capture Lua result: %w", err)
	}
	stdout, err := readLuaFile(sess.streams[C.AG_STREAM_STDOUT])
	if err != nil {
		return nil, err
	}
	stderr, err := readLuaFile(sess.streams[C.AG_STREAM_STDERR])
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

//go:build cgo

package builtin

/*
#cgo pkg-config: lua

#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <lua.h>
#include <lauxlib.h>
#include <lualib.h>

#define AG_LUA_MAX_OUTPUT_BYTES (10 * 1024 * 1024)

typedef struct {
	atomic_int canceled;
} ag_cancel_flag;

static ag_cancel_flag *ag_cancel_flag_new(void) {
	ag_cancel_flag *flag = malloc(sizeof(ag_cancel_flag));
	if (flag != NULL) {
		atomic_init(&flag->canceled, 0);
	}
	return flag;
}

static void ag_cancel_flag_set(ag_cancel_flag *flag) {
	if (flag != NULL) {
		atomic_store_explicit(&flag->canceled, 1, memory_order_release);
	}
}

static int ag_cancel_flag_is_set(lua_State *state) {
	lua_getfield(state, LUA_REGISTRYINDEX, "ag_cancel_flag");
	ag_cancel_flag *flag = (ag_cancel_flag *)lua_touserdata(state, -1);
	lua_pop(state, 1);
	return flag != NULL && atomic_load_explicit(&flag->canceled, memory_order_acquire) != 0;
}

static void ag_cancel_hook(lua_State *state, lua_Debug *ar) {
	(void)ar;
	if (ag_cancel_flag_is_set(state)) {
		// Re-arm at count=1 so cancellation fires immediately even if caught.
		lua_sethook(state, ag_cancel_hook, LUA_MASKCOUNT, 1);
		luaL_error(state, "Lua execution cancelled");
	}
}

static int ag_lua_is_cancelled(lua_State *state) {
	lua_pushboolean(state, ag_cancel_flag_is_set(state));
	return 1;
}

static int ag_lua_install_hook(lua_State *state) {
	lua_State *co = lua_tothread(state, 1);
	if (co != NULL) {
		lua_sethook(co, ag_cancel_hook, LUA_MASKCOUNT, 10000);
	}
	return 0;
}

static void ag_open_safe_libs(lua_State *state) {
	static const luaL_Reg safe_libs[] = {
		{LUA_GNAME, luaopen_base},
		{LUA_LOADLIBNAME, luaopen_package},
		{LUA_COLIBNAME, luaopen_coroutine},
		{LUA_TABLIBNAME, luaopen_table},
		{LUA_IOLIBNAME, luaopen_io},
		{LUA_OSLIBNAME, luaopen_os},
		{LUA_STRLIBNAME, luaopen_string},
		{LUA_MATHLIBNAME, luaopen_math},
		{LUA_UTF8LIBNAME, luaopen_utf8},
		{NULL, NULL}
	};
	for (const luaL_Reg *lib = safe_libs; lib->func != NULL; lib++) {
		luaL_requiref(state, lib->name, lib->func, 1);
		lua_pop(state, 1);
	}
	// Strip process-destructive, shell-spawning, or thread-unsafe functions.
	lua_getglobal(state, "os");
	if (lua_istable(state, -1)) {
		lua_pushnil(state);
		lua_setfield(state, -2, "exit");
		lua_pushnil(state);
		lua_setfield(state, -2, "setlocale");
		lua_pushnil(state);
		lua_setfield(state, -2, "execute");
	}
	lua_pop(state, 1);
	lua_getglobal(state, "io");
	if (lua_istable(state, -1)) {
		lua_pushnil(state);
		lua_setfield(state, -2, "popen");
	}
	lua_pop(state, 1);
	lua_getglobal(state, "package");
	if (lua_istable(state, -1)) {
		lua_pushnil(state);
		lua_setfield(state, -2, "loadlib");
		lua_pushliteral(state, "");
		lua_setfield(state, -2, "cpath");
		lua_getfield(state, -1, "searchers");
		if (lua_istable(state, -1)) {
			// Remove Lua 5.4 C library searchers (searcher_C at 3, searcher_Croot at 4).
			lua_pushnil(state);
			lua_rawseti(state, -2, 3);
			lua_pushnil(state);
			lua_rawseti(state, -2, 4);
		}
		lua_pop(state, 1);
	}
	lua_pop(state, 1);
}

static char *ag_read_file(FILE *file, size_t *size) {
	*size = 0;
	if (fflush(file) != 0 || fseek(file, 0, SEEK_END) != 0) {
		return NULL;
	}

	long length = ftell(file);
	if (length < 0 || fseek(file, 0, SEEK_SET) != 0) {
		return NULL;
	}
	clearerr(file);

	const char *trunc_marker = "\n... (output truncated)";
	size_t trunc_len = 0;
	size_t read_len = (size_t)length;
	if (read_len > AG_LUA_MAX_OUTPUT_BYTES) {
		read_len = AG_LUA_MAX_OUTPUT_BYTES;
		trunc_len = strlen(trunc_marker);
	}

	char *buffer = malloc(read_len + trunc_len + 1);
	if (buffer == NULL) {
		return NULL;
	}

	size_t bytes_read = fread(buffer, 1, read_len, file);
	if (bytes_read != read_len || ferror(file)) {
		free(buffer);
		return NULL;
	}
	if (trunc_len > 0) {
		memcpy(buffer + bytes_read, trunc_marker, trunc_len);
		bytes_read += trunc_len;
	}
	buffer[bytes_read] = '\0';
	*size = bytes_read;
	return buffer;
}

static char *ag_lua_error_message(lua_State *state, const char *fallback) {
	const char *message = lua_tostring(state, -1);
	return strdup(message != NULL ? message : fallback);
}

static int ag_set_io_stream(lua_State *state, const char *name, FILE *file) {
	lua_getglobal(state, "io");
	lua_getfield(state, -1, name);
	luaL_Stream *stream = luaL_testudata(state, -1, LUA_FILEHANDLE);
	if (stream != NULL) {
		stream->f = file;
	}
	lua_pop(state, 2);
	return stream != NULL;
}

static int ag_configure_runtime(lua_State *state) {
	lua_pushcfunction(state, ag_lua_is_cancelled);
	lua_setfield(state, LUA_REGISTRYINDEX, "ag_is_cancelled");
	lua_pushcfunction(state, ag_lua_install_hook);
	lua_setfield(state, LUA_REGISTRYINDEX, "ag_install_hook");

	const char *setup =
		"local is_cancelled, install_hook = ... "
		"local stdout, select, tostring, error, type = io.stdout, select, tostring, error, type "
		"function print(...) "
		"  local n = select('#', ...) "
		"  for i = 1, n do "
		"    if i > 1 then stdout:write('\\t') end "
		"    stdout:write(tostring(select(i, ...))) "
		"  end "
		"  stdout:write('\\n') "
		"end "
		"if coroutine and coroutine.create then "
		"  local orig_create = coroutine.create "
		"  local resume = coroutine.resume "
		"  function coroutine.create(fn) "
		"    local co = orig_create(fn) "
		"    install_hook(co) "
		"    return co "
		"  end "
		"  function coroutine.wrap(fn) "
		"    local co = coroutine.create(fn) "
		"    local function check(ok, ...) "
		"      if not ok then error((...), 2) end "
		"      return ... "
		"    end "
		"    return function(...) "
		"      return check(resume(co, ...)) "
		"    end "
		"  end "
		"end "
		"local orig_pcall = pcall "
		"function pcall(fn, ...) "
		"  local function check(ok, ...) "
		"    if not ok and is_cancelled() then error('Lua execution cancelled') end "
		"    return ok, ... "
		"  end "
		"  return check(orig_pcall(fn, ...)) "
		"end "
		"local orig_xpcall = xpcall "
		"function xpcall(fn, msgh, ...) "
		"  local function check(ok, ...) "
		"    if not ok and is_cancelled() then error('Lua execution cancelled') end "
		"    return ok, ... "
		"  end "
		"  return check(orig_xpcall(fn, msgh, ...)) "
		"end "
		"local orig_load = load "
		"function load(chunk, chunkname, mode, ...) "
		"  if mode ~= nil and mode ~= 't' then "
		"    return nil, 'binary chunks are not allowed' "
		"  end "
		"  if select('#', ...) > 0 then "
		"    return orig_load(chunk, chunkname, 't', ...) "
		"  end "
		"  return orig_load(chunk, chunkname, 't') "
		"end "
		"local orig_loadfile = loadfile "
		"local function safe_loadfile(filename, mode, ...) "
		"  if type(filename) ~= 'string' then "
		"    return nil, 'filename must be a string' "
		"  end "
		"  if mode ~= nil and mode ~= 't' then "
		"    return nil, 'binary chunks are not allowed' "
		"  end "
		"  if select('#', ...) > 0 then "
		"    return orig_loadfile(filename, 't', ...) "
		"  end "
		"  return orig_loadfile(filename, 't') "
		"end "
		"loadfile = safe_loadfile "
		"function dofile(filename) "
		"  local fn, err = safe_loadfile(filename, 't') "
		"  if not fn then error(err, 2) end "
		"  return fn() "
		"end "
		"if package and package.searchers and package.searchpath then "
		"  local pkg = package "
		"  local searchpath = package.searchpath "
		"  package.searchers[2] = function(name) "
		"    if type(name) ~= 'string' then "
		"      error('module name must be a string', 2) "
		"    end "
		"    local path = pkg.path "
		"    if type(path) ~= 'string' then "
		"      error(\"'package.path' must be a string\", 2) "
		"    end "
		"    local filename, err = searchpath(name, path) "
		"    if not filename then "
		"      return err "
		"    end "
		"    local fn, load_err = safe_loadfile(filename, 't') "
		"    if not fn then "
		"      error(\"error loading module '\" .. name .. \"' from file '\" .. filename .. \"':\\n\\t\" .. tostring(load_err), 2) "
		"    end "
		"    return fn, filename "
		"  end "
		"end";

	int status = luaL_loadstring(state, setup);
	if (status != LUA_OK) {
		return status;
	}
	lua_getfield(state, LUA_REGISTRYINDEX, "ag_is_cancelled");
	lua_getfield(state, LUA_REGISTRYINDEX, "ag_install_hook");
	return lua_pcall(state, 2, 0, 0);
}

typedef struct {
	lua_State *state;
	FILE *stdin_file;
	FILE *stdout_file;
	FILE *stderr_file;
} ag_lua_session;

static void ag_lua_close(ag_lua_session *sess) {
	if (sess->state != NULL) {
		lua_close(sess->state);
		sess->state = NULL;
	}
	if (sess->stdin_file != NULL) {
		fclose(sess->stdin_file);
		sess->stdin_file = NULL;
	}
	if (sess->stdout_file != NULL) {
		fclose(sess->stdout_file);
		sess->stdout_file = NULL;
	}
	if (sess->stderr_file != NULL) {
		fclose(sess->stderr_file);
		sess->stderr_file = NULL;
	}
}

static int ag_lua_run(
	ag_lua_session *sess,
	const char *name,
	const char *script,
	size_t script_size,
	ag_cancel_flag *cancel_flag,
	char **error_message
) {
	*error_message = NULL;

	sess->state = luaL_newstate();
	if (sess->state == NULL) {
		*error_message = strdup("failed to create Lua state");
		return 1;
	}

	sess->stdin_file = tmpfile();
	sess->stdout_file = tmpfile();
	sess->stderr_file = tmpfile();
	if (sess->stdin_file == NULL || sess->stdout_file == NULL || sess->stderr_file == NULL) {
		*error_message = strdup("failed to create Lua IO buffers");
		return 1;
	}

	ag_open_safe_libs(sess->state);
	if (!ag_set_io_stream(sess->state, "stdin", sess->stdin_file) ||
		!ag_set_io_stream(sess->state, "stdout", sess->stdout_file) ||
		!ag_set_io_stream(sess->state, "stderr", sess->stderr_file)) {
		*error_message = strdup("failed to redirect Lua IO streams");
		return 1;
	}

	if (cancel_flag != NULL) {
		lua_pushlightuserdata(sess->state, cancel_flag);
		lua_setfield(sess->state, LUA_REGISTRYINDEX, "ag_cancel_flag");
	}

	if (ag_configure_runtime(sess->state) != LUA_OK) {
		*error_message = ag_lua_error_message(sess->state, "failed to configure Lua runtime");
		return 1;
	}

	if (cancel_flag != NULL) {
		lua_sethook(sess->state, ag_cancel_hook, LUA_MASKCOUNT, 10000);
	}

	int status = luaL_loadbufferx(sess->state, script, script_size, name, "t");
	if (status == LUA_OK) {
		status = lua_pcall(sess->state, 0, LUA_MULTRET, 0);
	}
	if (status != LUA_OK) {
		*error_message = ag_lua_error_message(sess->state, "unknown Lua error");
		return 1;
	}
	return 0;
}

static int ag_lua_read_outputs(
	ag_lua_session *sess,
	char **stdout_data,
	size_t *stdout_size,
	char **stderr_data,
	size_t *stderr_size,
	char **error_message
) {
	*stdout_data = ag_read_file(sess->stdout_file, stdout_size);
	*stderr_data = ag_read_file(sess->stderr_file, stderr_size);
	if (*stdout_data == NULL || *stderr_data == NULL) {
		free(*stdout_data);
		free(*stderr_data);
		*stdout_data = NULL;
		*stderr_data = NULL;
		*error_message = strdup("failed to read Lua output buffers");
		return 1;
	}
	*error_message = NULL;
	return 0;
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

// Lua returns the built-in Lua script execution tool backed by C Lua via CGo.
func Lua() *tool.Tool {
	return tool.NewJSONTool(
		models.LuaToolName,
		`Executes Lua scripts and returns stdout, stderr, and the script's return value; multiple returned values are returned as an array.`,
		func(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
			// C.CString requires NUL-free script names.
			if strings.IndexByte(input.Name, 0) >= 0 {
				return nil, errors.New("Lua script name contains a NUL byte")
			}
			return executeLua(ctx, input)
		},
	)
}

func setupLuaCancel(ctx context.Context) (*C.ag_cancel_flag, func(), error) {
	if ctx.Done() == nil {
		return nil, func() {}, nil
	}
	cancelFlag := C.ag_cancel_flag_new()
	if cancelFlag == nil {
		return nil, nil, errors.New("failed to allocate Lua cancellation flag")
	}
	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		C.ag_cancel_flag_set(cancelFlag)
		close(cancelDone)
	})
	cleanup := func() {
		if !stopCancel() {
			<-cancelDone
		}
		C.free(unsafe.Pointer(cancelFlag))
	}
	return cancelFlag, cleanup, nil
}

func executeLua(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cancelFlag, cleanupCancel, err := setupLuaCancel(ctx)
	if err != nil {
		return nil, err
	}
	defer cleanupCancel()

	name := C.CString(input.Name)
	defer C.free(unsafe.Pointer(name))
	script := C.CBytes([]byte(input.Script))
	defer C.free(script)

	var sess C.ag_lua_session
	defer C.ag_lua_close(&sess)

	luaError := func(message *C.char) error {
		defer C.free(unsafe.Pointer(message))
		if err := ctx.Err(); err != nil {
			return err
		}
		messageText := "unknown Lua error"
		if message != nil {
			messageText = C.GoString(message)
		}
		return fmt.Errorf("failed to execute Lua script: %s", messageText)
	}

	var message *C.char
	if C.ag_lua_run(&sess, name, (*C.char)(script), C.size_t(len(input.Script)), cancelFlag, &message) != 0 {
		return nil, luaError(message)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	result, err := captureLuaResult(ctx, sess.state)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("failed to capture Lua result: %w", err)
	}

	var stdout, stderr *C.char
	var stdoutSize, stderrSize C.size_t
	if C.ag_lua_read_outputs(&sess, &stdout, &stdoutSize, &stderr, &stderrSize, &message) != 0 {
		return nil, luaError(message)
	}
	defer C.free(unsafe.Pointer(stdout))
	defer C.free(unsafe.Pointer(stderr))

	return &models.LuaOutput{
		Stdout: C.GoStringN(stdout, C.int(stdoutSize)),
		Stderr: C.GoStringN(stderr, C.int(stderrSize)),
		Result: result,
	}, nil
}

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

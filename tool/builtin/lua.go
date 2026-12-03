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

static void ag_cancel_hook(lua_State *state, lua_Debug *ar) {
	(void)ar;
	lua_getfield(state, LUA_REGISTRYINDEX, "ag_cancel_flag");
	ag_cancel_flag *flag = (ag_cancel_flag *)lua_touserdata(state, -1);
	lua_pop(state, 1);
	if (flag != NULL && atomic_load_explicit(&flag->canceled, memory_order_acquire) != 0) {
		luaL_error(state, "Lua execution cancelled");
	}
}

static lua_Number ag_lua_tonumber(lua_State *state, int index) {
	return lua_tonumber(state, index);
}

static void ag_lua_pop(lua_State *state, int count) {
	lua_pop(state, count);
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

	char *buffer = malloc((size_t)length + 1);
	if (buffer == NULL) {
		return NULL;
	}

	size_t bytes_read = fread(buffer, 1, (size_t)length, file);
	if (bytes_read != (size_t)length || ferror(file)) {
		free(buffer);
		return NULL;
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

static int ag_redirect_print(lua_State *state) {
	return luaL_dostring(state,
		"do "
		"  local stdout, select = io.stdout, select "
		"  function print(...) "
		"    local n = select('#', ...) "
		"    for i = 1, n do "
		"      if i > 1 then stdout:write('\\t') end "
		"      stdout:write(tostring(select(i, ...))) "
		"    end "
		"    stdout:write('\\n') "
		"  end "
		"end"
	);
}

typedef struct {
	lua_State *state;
	FILE *stdout_file;
	FILE *stderr_file;
} ag_lua_session;

static void ag_lua_close(ag_lua_session *sess) {
	if (sess->state != NULL) {
		lua_close(sess->state);
		sess->state = NULL;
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

	sess->stdout_file = tmpfile();
	sess->stderr_file = tmpfile();
	if (sess->stdout_file == NULL || sess->stderr_file == NULL) {
		*error_message = strdup("failed to create Lua output buffers");
		return 1;
	}

	luaL_openlibs(sess->state);
	if (!ag_set_io_stream(sess->state, "stdout", sess->stdout_file) ||
		!ag_set_io_stream(sess->state, "stderr", sess->stderr_file)) {
		*error_message = strdup("failed to redirect Lua output");
		return 1;
	}
	if (ag_redirect_print(sess->state) != LUA_OK) {
		*error_message = ag_lua_error_message(sess->state, "failed to redirect Lua output");
		return 1;
	}

	if (cancel_flag != NULL) {
		lua_pushlightuserdata(sess->state, cancel_flag);
		lua_setfield(sess->state, LUA_REGISTRYINDEX, "ag_cancel_flag");
		lua_sethook(sess->state, ag_cancel_hook, LUA_MASKCOUNT, 10000);
	}

	int status = luaL_loadbufferx(sess->state, script, script_size, name, NULL);
	if (status == LUA_OK) {
		status = lua_pcall(sess->state, 0, LUA_MULTRET, 0);
	}
	if (status != LUA_OK) {
		*error_message = ag_lua_error_message(sess->state, "unknown Lua error");
		return 1;
	}
	return 0;
}

static int ag_lua_finish(
	ag_lua_session *sess,
	char **stdout_data,
	size_t *stdout_size,
	char **stderr_data,
	size_t *stderr_size,
	char **error_message
) {
	*stdout_data = NULL;
	*stdout_size = 0;
	*stderr_data = NULL;
	*stderr_size = 0;
	*error_message = NULL;

	int result = 0;
	*stdout_data = ag_read_file(sess->stdout_file, stdout_size);
	*stderr_data = ag_read_file(sess->stderr_file, stderr_size);
	if (*stdout_data == NULL || *stderr_data == NULL) {
		*error_message = strdup("failed to read Lua output buffers");
		result = 1;
	}

	if (sess->state != NULL) {
		lua_close(sess->state);
		sess->state = NULL;
	}
	if (sess->stdout_file != NULL) {
		FILE *f = sess->stdout_file;
		sess->stdout_file = NULL;
		if (fclose(f) != 0 && result == 0) {
			*error_message = strdup("failed to close Lua stdout buffer");
			result = 1;
		}
	}
	if (sess->stderr_file != NULL) {
		FILE *f = sess->stderr_file;
		sess->stderr_file = NULL;
		if (fclose(f) != 0 && result == 0) {
			*error_message = strdup("failed to close Lua stderr buffer");
			result = 1;
		}
	}
	if (result != 0) {
		free(*stdout_data);
		free(*stderr_data);
		*stdout_data = NULL;
		*stderr_data = NULL;
	}
	return result;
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

	"github.com/speed2exe/ag/consts"
	"github.com/speed2exe/ag/models"
	"github.com/speed2exe/ag/tool"
)

// luaMaxTableDepth bounds recursive Lua-table-to-JSON conversion.
const luaMaxTableDepth = 64

var (
	errLuaMaxDepth    = errors.New("Lua return values exceed maximum nesting depth")
	errLuaNonFinite   = errors.New("Lua return values cannot contain non-finite numbers")
	errLuaCyclicTable = errors.New("Lua return values cannot contain cyclic tables")
	errLuaInvalidKey  = errors.New("Lua return value table keys must be strings or positive integer indices")
)

// Lua returns the built-in Lua script execution tool backed by C Lua via CGo.
func Lua() *tool.Tool {
	return tool.NewJSONTool(
		consts.LuaToolName,
		`Executes Lua scripts and returns stdout, stderr, and the script's return value; multiple returned values are returned as an array.`,
		func(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
			// C.CString requires NUL-free script names.
			if strings.IndexByte(input.Name, 0) >= 0 {
				return nil, fmt.Errorf("Lua script name contains a NUL byte")
			}
			return executeLua(ctx, input)
		},
	)
}

func executeLua(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var cancelFlag *C.ag_cancel_flag
	if ctx.Done() != nil {
		cancelFlag = C.ag_cancel_flag_new()
		if cancelFlag == nil {
			return nil, errors.New("failed to allocate Lua cancellation flag")
		}
		cancelDone := make(chan struct{})
		stopCancel := context.AfterFunc(ctx, func() {
			C.ag_cancel_flag_set(cancelFlag)
			close(cancelDone)
		})
		defer func() {
			if !stopCancel() {
				<-cancelDone
			}
			C.free(unsafe.Pointer(cancelFlag))
		}()
	}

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

	result, err := captureLuaResult(sess.state)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("failed to capture Lua result: %w", err)
	}

	var stdout, stderr *C.char
	var stdoutSize, stderrSize C.size_t
	if C.ag_lua_finish(&sess, &stdout, &stdoutSize, &stderr, &stderrSize, &message) != 0 {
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

func captureLuaResult(state *C.lua_State) (any, error) {
	resultCount := int(C.lua_gettop(state))
	if resultCount == 0 {
		return nil, nil
	}

	values := make([]any, resultCount)
	for index := range values {
		val, err := readLuaJSONValue(state, C.int(index-resultCount), make(map[unsafe.Pointer]bool), 0)
		if err != nil {
			return nil, err
		}
		values[index] = val
	}
	return unwrapLuaResults(values), nil
}

func readLuaJSONValue(
	state *C.lua_State,
	index C.int,
	seen map[unsafe.Pointer]bool,
	depth int,
) (any, error) {
	if depth > luaMaxTableDepth {
		return nil, errLuaMaxDepth
	}
	switch C.lua_type(state, index) {
	case C.LUA_TNIL:
		return nil, nil
	case C.LUA_TBOOLEAN:
		return C.lua_toboolean(state, index) != 0, nil
	case C.LUA_TNUMBER:
		return validateLuaNumber(float64(C.ag_lua_tonumber(state, index)))
	case C.LUA_TSTRING:
		var length C.size_t
		text := C.lua_tolstring(state, index, &length)
		return C.GoStringN(text, C.int(length)), nil
	case C.LUA_TTABLE:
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
		tb := newLuaTableBuilder()
		C.lua_pushnil(state)
		for C.lua_next(state, absoluteIndex) != 0 {
			switch C.lua_type(state, -2) {
			case C.LUA_TSTRING:
				var length C.size_t
				key := C.lua_tolstring(state, -2, &length)
				value, err := readLuaJSONValue(state, -1, seen, depth+1)
				if err != nil {
					C.ag_lua_pop(state, 2)
					return nil, err
				}
				tb.addString(C.GoStringN(key, C.int(length)), value)
			case C.LUA_TNUMBER:
				keyNum := float64(C.ag_lua_tonumber(state, -2))
				idx, ok := luaTableIndex(keyNum)
				if !ok {
					C.ag_lua_pop(state, 2)
					return nil, errLuaInvalidKey
				}
				value, err := readLuaJSONValue(state, -1, seen, depth+1)
				if err != nil {
					C.ag_lua_pop(state, 2)
					return nil, err
				}
				tb.addIndex(idx, value)
			default:
				C.ag_lua_pop(state, 2)
				return nil, errLuaInvalidKey
			}
			C.ag_lua_pop(state, 1)
		}
		return tb.finalize()
	default:
		return nil, fmt.Errorf("Lua return values cannot contain %s values", C.GoString(C.lua_typename(state, C.lua_type(state, index))))
	}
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
		number < 1 || number >= float64(math.MaxInt) {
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

func (b *luaTableBuilder) addIndex(idx int, val any) {
	b.array[idx] = val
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

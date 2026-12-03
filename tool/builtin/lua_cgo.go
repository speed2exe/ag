//go:build cgo

package builtin

/*
#cgo pkg-config: lua

#include <stdatomic.h>
#include <stdio.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

#include <lua.h>
#include <lauxlib.h>
#include <lualib.h>

extern int ag_go_capture_lua_result(lua_State *state, uintptr_t handle, int result_count);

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

static void ag_cancel_flag_free(ag_cancel_flag *flag) {
	free(flag);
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

static int ag_lua_execute(
	const char *name,
	const char *script,
	size_t script_size,
	uintptr_t result_handle,
	ag_cancel_flag *cancel_flag,
	char **stdout_data,
	size_t *stdout_size,
	char **stderr_data,
	size_t *stderr_size,
	char **error_message
) {
	lua_State *state = NULL;
	FILE *stdout_file = NULL;
	FILE *stderr_file = NULL;
	int result = 1;
	int status;

	*stdout_data = NULL;
	*stdout_size = 0;
	*stderr_data = NULL;
	*stderr_size = 0;
	*error_message = NULL;

	state = luaL_newstate();
	if (state == NULL) {
		*error_message = strdup("failed to create Lua state");
		goto cleanup;
	}

	stdout_file = tmpfile();
	stderr_file = tmpfile();
	if (stdout_file == NULL || stderr_file == NULL) {
		*error_message = strdup("failed to create Lua output buffers");
		goto cleanup;
	}

	luaL_openlibs(state);
	if (!ag_set_io_stream(state, "stdout", stdout_file) ||
		!ag_set_io_stream(state, "stderr", stderr_file)) {
		*error_message = strdup("failed to redirect Lua output");
		goto cleanup;
	}
	if (ag_redirect_print(state) != LUA_OK) {
		*error_message = ag_lua_error_message(state, "failed to redirect Lua output");
		goto cleanup;
	}

	if (cancel_flag != NULL) {
		lua_pushlightuserdata(state, cancel_flag);
		lua_setfield(state, LUA_REGISTRYINDEX, "ag_cancel_flag");
		lua_sethook(state, ag_cancel_hook, LUA_MASKCOUNT, 10000);
	}

	status = luaL_loadbufferx(state, script, script_size, name, NULL);
	if (status == LUA_OK) {
		status = lua_pcall(state, 0, LUA_MULTRET, 0);
	}
	if (status != LUA_OK) {
		*error_message = ag_lua_error_message(state, "unknown Lua error");
		goto cleanup;
	}
	if (ag_go_capture_lua_result(state, result_handle, lua_gettop(state)) != 0) {
		*error_message = ag_lua_error_message(state, "failed to capture Lua result");
		goto cleanup;
	}

	*stdout_data = ag_read_file(stdout_file, stdout_size);
	*stderr_data = ag_read_file(stderr_file, stderr_size);
	if (*stdout_data == NULL || *stderr_data == NULL) {
		*error_message = strdup("failed to read Lua output buffers");
		goto cleanup;
	}

	result = 0;

cleanup:
	if (state != NULL) {
		lua_close(state);
	}
	if (stdout_file != NULL && fclose(stdout_file) != 0 && result == 0) {
		*error_message = strdup("failed to close Lua stdout buffer");
		result = 1;
	}
	if (stderr_file != NULL && fclose(stderr_file) != 0 && result == 0) {
		*error_message = strdup("failed to close Lua stderr buffer");
		result = 1;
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
	"runtime/cgo"
	"unsafe"

	"github.com/speed2exe/ag/models"
)

func executeLua(ctx context.Context, input *models.LuaInput) (*models.LuaOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	cancelFlag := C.ag_cancel_flag_new()
	if cancelFlag == nil {
		return nil, errors.New("failed to allocate Lua cancellation flag")
	}
	var (
		cancelDone chan struct{}
		stopCancel func() bool
	)
	if ctx.Done() != nil {
		cancelDone = make(chan struct{})
		stopCancel = context.AfterFunc(ctx, func() {
			C.ag_cancel_flag_set(cancelFlag)
			close(cancelDone)
		})
	}
	defer func() {
		if stopCancel != nil && !stopCancel() {
			<-cancelDone
		}
		C.ag_cancel_flag_free(cancelFlag)
	}()

	var result any
	handle := cgo.NewHandle(&result)
	defer handle.Delete()

	name := C.CString(input.Name)
	defer C.free(unsafe.Pointer(name))
	script := C.CBytes([]byte(input.Script))
	defer C.free(script)

	var stdout, stderr, message *C.char
	var stdoutSize, stderrSize C.size_t
	if C.ag_lua_execute(name,
		(*C.char)(script), C.size_t(len(input.Script)),
		C.uintptr_t(handle),
		cancelFlag,
		&stdout, &stdoutSize,
		&stderr, &stderrSize,
		&message,
	) != 0 {
		defer C.free(unsafe.Pointer(message))
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		messageText := "unknown Lua error"
		if message != nil {
			messageText = C.GoString(message)
		}
		return nil, fmt.Errorf("failed to execute Lua script: %s", messageText)
	}
	defer C.free(unsafe.Pointer(stdout))
	defer C.free(unsafe.Pointer(stderr))

	return &models.LuaOutput{
		Stdout: C.GoStringN(stdout, C.int(stdoutSize)),
		Stderr: C.GoStringN(stderr, C.int(stderrSize)),
		Result: result,
	}, nil
}

func captureLuaResult(state *C.lua_State, handle uintptr, resultCount int) C.int {
	resultPtr, ok := cgo.Handle(handle).Value().(*any)
	if !ok {
		pushLuaError(state, "invalid Lua result callback")
		return -1
	}
	if resultCount == 0 {
		return 0
	}

	values := make([]any, resultCount)
	for index := range values {
		val, err := readLuaJSONValue(state, C.int(index-resultCount), make(map[unsafe.Pointer]bool), 0)
		if err != nil {
			pushLuaError(state, fmt.Sprintf("failed to capture Lua result: %v", err))
			return -1
		}
		values[index] = val
	}
	*resultPtr = unwrapLuaResults(values)
	return 0
}

func pushLuaError(state *C.lua_State, message string) {
	if C.lua_checkstack(state, 1) == 0 {
		return
	}
	text := C.CBytes([]byte(message))
	defer C.free(text)
	C.lua_pushlstring(state, (*C.char)(text), C.size_t(len(message)))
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
				if _, ok := luaTableIndex(keyNum); !ok {
					C.ag_lua_pop(state, 2)
					return nil, errLuaInvalidKey
				}
				value, err := readLuaJSONValue(state, -1, seen, depth+1)
				if err != nil {
					C.ag_lua_pop(state, 2)
					return nil, err
				}
				_ = tb.addNumber(keyNum, value)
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

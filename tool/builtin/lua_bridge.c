#include "lua_bridge.h"

#include <lauxlib.h>
#include <lualib.h>
#include <stdlib.h>

#define AG_LUA_CANCEL_HOOK_COUNT 10000

void ag_lua_cancel(ag_lua_session *sess) {
	__atomic_store_n(&sess->cancel_flag, 1, __ATOMIC_RELEASE);
}

static void ag_cancel_hook(lua_State *state, lua_Debug *ar) {
	(void)ar;
	int *flag = *(int **)lua_getextraspace(state);
	if (flag != NULL && __atomic_load_n(flag, __ATOMIC_ACQUIRE) != 0) {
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
}

int ag_lua_read_file(FILE *file, size_t max_bytes, char **out, size_t *size, int *truncated) {
	*out = NULL;
	*size = 0;
	*truncated = 0;
	if (fflush(file) != 0 || fseek(file, 0, SEEK_END) != 0) {
		return -1;
	}
	long length = ftell(file);
	if (length < 0 || fseek(file, 0, SEEK_SET) != 0) {
		return -1;
	}
	if (length == 0) {
		return 0;
	}

	size_t read_len = (size_t)length;
	if (read_len > max_bytes) {
		read_len = max_bytes;
		*truncated = 1;
	}
	char *buffer = malloc(read_len);
	if (buffer == NULL) {
		return -1;
	}
	if (fread(buffer, 1, read_len, file) != read_len || ferror(file)) {
		free(buffer);
		return -1;
	}
	*out = buffer;
	*size = read_len;
	return 0;
}

void ag_lua_close(ag_lua_session *sess) {
	if (sess->state != NULL) {
		lua_close(sess->state);
		sess->state = NULL;
	}
	for (int i = 0; i < AG_STREAM_COUNT; i++) {
		if (sess->streams[i] != NULL) {
			fclose(sess->streams[i]);
			sess->streams[i] = NULL;
		}
	}
}

const char *ag_lua_run(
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

	const char *err = NULL;
	*(int **)lua_getextraspace(sess->state) = &sess->cancel_flag;

	ag_open_safe_libs(sess->state);
	lua_getglobal(sess->state, "io");
	for (int i = 0; i < AG_STREAM_COUNT; i++) {
		sess->streams[i] = tmpfile();
		if (sess->streams[i] == NULL) {
			err = "failed to create Lua IO buffers";
			goto done;
		}
		lua_getfield(sess->state, -1, stream_names[i]);
		luaL_Stream *stream = luaL_testudata(sess->state, -1, LUA_FILEHANDLE);
		if (stream == NULL) {
			err = "failed to redirect Lua IO streams";
			goto done;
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
		const char *msg = lua_tostring(sess->state, -1);
		err = msg != NULL ? msg : "unknown Lua error";
	}

done:
	*(int **)lua_getextraspace(sess->state) = NULL;
	return err;
}

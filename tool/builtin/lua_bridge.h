#ifndef AG_LUA_BRIDGE_H
#define AG_LUA_BRIDGE_H

#include <stddef.h>
#include <stdio.h>

#include <lua.h>

enum {
	AG_STREAM_STDIN = 0,
	AG_STREAM_STDOUT = 1,
	AG_STREAM_STDERR = 2,
	AG_STREAM_COUNT = 3
};

typedef struct {
	lua_State *state;
	FILE *streams[AG_STREAM_COUNT];
	int cancel_flag;
} ag_lua_session;

void ag_lua_cancel(ag_lua_session *sess);
void ag_lua_close(ag_lua_session *sess);
const char *ag_lua_run(
	ag_lua_session *sess,
	const char *setup,
	size_t setup_size,
	const char *name,
	const char *script,
	size_t script_size
);
int ag_lua_read_file(FILE *file, size_t max_bytes, char **out, size_t *size, int *truncated);

#endif // AG_LUA_BRIDGE_H

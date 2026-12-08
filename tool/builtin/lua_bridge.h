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

typedef struct ag_cancel_flag ag_cancel_flag;

typedef struct {
	lua_State *state;
	FILE *streams[AG_STREAM_COUNT];
} ag_lua_session;

ag_cancel_flag *ag_cancel_flag_new(void);
void ag_cancel_flag_set(ag_cancel_flag *flag);

void ag_lua_close(ag_lua_session *sess);
int ag_lua_run(
	ag_lua_session *sess,
	const char *name,
	const char *script,
	size_t script_size,
	ag_cancel_flag *cancel_flag,
	char **error_message
);
char *ag_lua_read_file(FILE *file, size_t max_bytes, size_t *size, int *truncated);

#endif // AG_LUA_BRIDGE_H

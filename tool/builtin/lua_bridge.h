#ifndef AG_LUA_BRIDGE_H
#define AG_LUA_BRIDGE_H

#include <stddef.h>
#include <stdio.h>

#include <lua.h>
#include <lauxlib.h>
#include <lualib.h>

typedef struct ag_cancel_flag ag_cancel_flag;

typedef struct {
	lua_State *state;
	FILE *stdin_file;
	FILE *stdout_file;
	FILE *stderr_file;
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
int ag_lua_read_outputs(
	ag_lua_session *sess,
	char **stdout_data,
	size_t *stdout_size,
	char **stderr_data,
	size_t *stderr_size,
	char **error_message
);

#endif // AG_LUA_BRIDGE_H

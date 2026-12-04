//go:build cgo

package builtin

/*
#cgo pkg-config: lua
#include <stdlib.h>
#include "lua_bridge.h"
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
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

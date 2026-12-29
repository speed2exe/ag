//go:build cgo

package builtin

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/speed2exe/ag/tool"
)

const luaFuncInitTimeout = 10 * time.Second

type luaFuncOutput struct {
	Stdout string `json:"stdout,omitempty"`
	Stderr string `json:"stderr,omitempty"`
	Result any    `json:"result,omitzero"`
}

// LuaFuncs holds Lua function tools loaded from a configured directory.
type LuaFuncs struct {
	dir   string
	tools []*tool.Tool
}

// Tools returns the loaded Lua function tools.
func (l *LuaFuncs) Tools() []*tool.Tool {
	if l == nil {
		return nil
	}
	return slices.Clone(l.tools)
}

// PackagePath returns the Lua package.path entries for the configured directory,
// or empty if no valid directory is configured.
func (l *LuaFuncs) PackagePath() string {
	if l == nil || l.dir == "" {
		return ""
	}
	return filepath.Join(l.dir, "?.lua") + ";" + filepath.Join(l.dir, "?", "init.lua")
}

const luaFuncTemplate = `return {
  name = "my_tool", -- optional; defaults to module name, must match [a-zA-Z0-9_-]{1,64}
  description = "Short description of what the tool does.", -- optional
  input_schema = { -- optional JSON Schema object (type defaults to "object")
    type = "object",
    properties = {
      text = { type = "string", description = "Input text" },
    },
    required = { "text" },
  },
  call = function(args)
    return { echo = args.text }
  end,
}`

// BuildInstructions returns a system prompt fragment informing the agent of the
// configured Lua functions directory and how to create callable Lua function tools.
func (l *LuaFuncs) BuildInstructions() string {
	if l == nil || l.dir == "" {
		return ""
	}
	return fmt.Sprintf(
		"Lua function tools are loaded at startup from %s (*.lua or <name>/init.lua; entries starting with '.' or '_' are skipped and can be required as helpers via package.path). Changes take effect after restart.\n"+
			"Each call runs in a fresh sandboxed Lua VM (no debug/os.execute/io.popen/C loaders); args is decoded from the JSON input object, returned value(s) become JSON \"result\", and print/warn go to \"stdout\"/\"stderr\".\n"+
			"To create a callable Lua function tool, save a module returning a table like:\n```lua\n%s\n```",
		l.dir, luaFuncTemplate,
	)
}

// LoadLuaFuncs discovers Lua function modules in dir (*.lua or <name>/init.lua,
// skipping entries starting with '.' or '_'), probes each via Lua require to
// validate and extract its single-tool descriptor ({name?, description?,
// input_schema?, call}), and returns stateless *tool.Tool wrappers.
//
// Each tool invocation runs in a fresh sandboxed Lua VM with dir prepended to
// package.path so modules may require shared helper files (e.g. _helpers.lua).
func LoadLuaFuncs(ctx context.Context, log func(string), dir string) *LuaFuncs {
	dir = strings.TrimSpace(dir)
	if dir == "" || ctx.Err() != nil {
		return &LuaFuncs{}
	}
	if log == nil {
		log = func(string) {}
	}

	absDir, err := resolveLuaFuncDir(dir)
	if err != nil {
		log(fmt.Sprintf("warning: %v\n", err))
		return &LuaFuncs{}
	}
	out := &LuaFuncs{dir: absDir}
	pkgPath := out.PackagePath()

	seenTools := make(map[string]string)
	for _, mod := range probeLuaModules(ctx, pkgPath, discoverLuaModules(log, absDir)) {
		if mod.err != nil {
			log(fmt.Sprintf("warning: failed to load lua function %s from %s: %v\n", mod.name, absDir, mod.err))
			continue
		}
		toolName := mod.meta.name
		if !isValidToolName(toolName) {
			log(fmt.Sprintf("warning: skipping lua function %s from %s: invalid tool name %q (must match [a-zA-Z0-9_-]{1,64})\n", mod.name, absDir, toolName))
			continue
		}
		if prevMod, exists := seenTools[toolName]; exists {
			log(fmt.Sprintf("warning: skipping lua function %s from %s: duplicate tool name %q (already registered by %s)\n", mod.name, absDir, toolName, prevMod))
			continue
		}
		seenTools[toolName] = mod.name
		out.tools = append(out.tools, newLuaFuncTool(pkgPath, mod.name, mod.meta))
	}
	if len(out.tools) > 0 {
		log(fmt.Sprintf("loaded %d lua functions from %s\n", len(out.tools), absDir))
	}
	return out
}

// resolveLuaFuncDir returns dir as an absolute path usable in package.path. A
// missing directory is allowed.
func resolveLuaFuncDir(dir string) (string, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve lua func dir %s: %w", dir, err)
	}
	if strings.ContainsAny(absDir, ";?\x00") {
		return "", fmt.Errorf("lua func dir %s contains unsupported path characters (';', '?', or NUL)", dir)
	}
	if info, err := os.Stat(absDir); err == nil && !info.IsDir() {
		return "", fmt.Errorf("lua func dir %s is not a directory", absDir)
	}
	return absDir, nil
}

type probedLuaModule struct {
	name string
	meta *luaModuleMeta
	err  error
}

// probeLuaModules loads the named modules concurrently, returning one result
// per name in the same order.
func probeLuaModules(ctx context.Context, pkgPath string, names []string) []probedLuaModule {
	probed := make([]probedLuaModule, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			probeCtx, cancel := context.WithTimeout(ctx, luaFuncInitTimeout)
			defer cancel()
			meta, err := probeLuaModule(probeCtx, pkgPath, name)
			probed[i] = probedLuaModule{name: name, meta: meta, err: err}
		})
	}
	wg.Wait()
	return probed
}

func newLuaFuncTool(pkgPath, modName string, meta *luaModuleMeta) *tool.Tool {
	return &tool.Tool{
		Name:        meta.name,
		Description: meta.description,
		InputSchema: meta.inputSchema,
		Call: func(ctx context.Context, args []byte) ([]byte, error) {
			out, err := executeLuaModuleFunc(ctx, pkgPath, modName, args)
			if err != nil {
				return nil, err
			}
			bs, err := json.Marshal(luaFuncOutput(*out), json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
			if err != nil {
				return nil, fmt.Errorf("failed to marshal Lua tool output: %w", err)
			}
			return bs, nil
		},
	}
}

func discoverLuaModules(log func(string), absDir string) []string {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		log(fmt.Sprintf("warning: failed to read lua func dir %s: %v\n", absDir, err))
		return nil
	}

	seen := make(map[string]string)
	var modNames []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			continue
		}
		fullPath := filepath.Join(absDir, name)
		info, err := os.Stat(fullPath)
		if err != nil {
			log(fmt.Sprintf("warning: skipping %s in %s: %v\n", name, absDir, err))
			continue
		}

		var modName string
		switch {
		case info.Mode().IsRegular() && strings.HasSuffix(name, ".lua"):
			modName = strings.TrimSuffix(name, ".lua")
		case info.IsDir():
			initInfo, err := os.Stat(filepath.Join(fullPath, "init.lua"))
			if err != nil || !initInfo.Mode().IsRegular() {
				continue
			}
			modName = name
		default:
			continue
		}

		if strings.ContainsAny(modName, "./\\\x00") {
			log(fmt.Sprintf("warning: skipping %s in %s: unsupported Lua module name %q\n", name, absDir, modName))
			continue
		}
		if prev, dup := seen[modName]; dup {
			log(fmt.Sprintf("warning: duplicate Lua module %q (%s and %s in %s); %s.lua takes precedence\n", modName, prev, name, absDir, modName))
			continue
		}
		seen[modName] = name
		modNames = append(modNames, modName)
	}
	slices.Sort(modNames)
	return modNames
}

func isValidToolName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

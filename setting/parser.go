package setting

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

var (
	errHelp     = errors.New("help requested")
	helpFlagDef = flagDef{
		name:   "help",
		short:  "h",
		desc:   "Show this help message.",
		isBool: true,
	}
)

func parseCliArgs(argv []string, defs []flagDef) (map[string][]string, error) {
	longByShort := map[string]string{helpFlagDef.short: helpFlagDef.name}
	defByLong := map[string]flagDef{helpFlagDef.name: helpFlagDef}
	for _, def := range defs {
		if _, exists := defByLong[def.name]; exists {
			panic(fmt.Sprintf("duplicate option: --%s", def.name))
		}
		defByLong[def.name] = def
		if def.short != "" {
			if _, exists := longByShort[def.short]; exists {
				panic(fmt.Sprintf("duplicate short option: -%s", def.short))
			}
			longByShort[def.short] = def.name
		}
	}

	args := map[string][]string{}
	for i := 0; i < len(argv); {
		first := argv[i]
		if !strings.HasPrefix(first, "-") {
			return nil, fmt.Errorf("unexpected positional argument: %s", first)
		}
		if len(first) == 1 {
			return nil, fmt.Errorf("invalid option format: %s (use -x or --xyz)", first)
		}

		rawKey, isLong := strings.CutPrefix(first[1:], "-")
		key, inlineVal, hasInline := strings.Cut(rawKey, "=")
		var def flagDef
		if !isLong {
			longName, ok := longByShort[key]
			if !ok {
				return nil, fmt.Errorf("unknown short option: -%s", key)
			}
			key = longName
			def = defByLong[key]
		} else {
			var ok bool
			def, ok = defByLong[key]
			if !ok {
				return nil, fmt.Errorf("unknown option: --%s", key)
			}
		}

		var raw string
		i++
		if hasInline {
			raw = inlineVal
		} else if i < len(argv) && (!def.isBool || !strings.HasPrefix(argv[i], "-")) {
			raw = argv[i]
			i++
		} else if def.isBool {
			raw = "true"
		} else {
			return nil, fmt.Errorf("expected value for --%s but got none", key)
		}
		if key == helpFlagDef.name {
			showHelp, err := strconv.ParseBool(raw)
			if err != nil {
				return nil, fmt.Errorf("invalid value for --help: %w", err)
			}
			if !showHelp {
				continue
			}
			return nil, errHelp
		}
		args[key] = append(args[key], raw)
	}
	return args, nil
}

func printHelp(out io.Writer, progName string, defs []flagDef, m mode) {
	fmt.Fprintf(out, "Usage: %s [options]\n\n", progName)
	switch m {
	case modeA2AServer:
		fmt.Fprintln(out, "Description:\n  Run ag as an A2A (Agent2Agent) protocol server.\n\nOptions:")
	default:
		fmt.Fprintln(out, "Input:\n  Read the user message from stdin.\n\nOptions:")
	}
	all := append([]flagDef{helpFlagDef}, defs...)
	for _, f := range all {
		label := "--" + f.name
		if f.short != "" {
			label = fmt.Sprintf("-%s, %s", f.short, label)
		}
		if !f.isBool {
			label += " <" + f.name + ">"
		}
		fmt.Fprintf(out, "  %s\n      %s\n", label, f.desc)
		if f.defDisplay != "" {
			fmt.Fprintf(out, "      default: %s\n", f.defDisplay)
		} else if f.required {
			fmt.Fprintf(out, "      required: yes (or set %s)\n", f.envName())
		}
		fmt.Fprintln(out)
	}
}

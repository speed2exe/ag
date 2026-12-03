package setting

import (
	"errors"
	"fmt"
	"io"
	"strings"
)

var errHelp = errors.New("help requested")

func parseCliArgs(argv []string, defs []flagDef) (map[string][]*string, error) {
	longByShort := map[string]string{"h": "help"}
	defByLong := map[string]flagDef{
		"help": {name: "help", short: "h", isBool: true},
	}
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

	args := map[string][]*string{}
	for i := 0; i < len(argv); {
		first := argv[i]
		if len(first) == 0 || first[0] != '-' {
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

		if key == "help" {
			return nil, errHelp
		}

		var val *string
		i++
		if hasInline {
			val = &inlineVal
		} else if !def.isBool {
			if i < len(argv) {
				val = &argv[i]
				i++
			}
		} else if i < len(argv) && (len(argv[i]) == 0 || argv[i][0] != '-') {
			val = &argv[i]
			i++
		}
		args[key] = append(args[key], val)
	}
	return args, nil
}

func printHelp(out io.Writer, progName string, defs []flagDef, mode Mode) {
	fmt.Fprintf(out, "Usage: %s [options]\n\n", progName)
	switch mode {
	case ModeA2AServer:
		fmt.Fprintln(out, "Description:\n  Run ag as an A2A (Agent2Agent) protocol server.\n\nOptions:")
	default:
		fmt.Fprintln(out, "Input:\n  Read the user message from stdin.\n\nOptions:")
	}
	all := append([]flagDef{{
		name:   "help",
		short:  "h",
		desc:   "Show this help message.",
		isBool: true,
	}}, defs...)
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
			envHelp := ""
			if f.env != "" {
				envHelp = fmt.Sprintf(" (or set %s)", f.env)
			}
			fmt.Fprintf(out, "      required: yes%s\n", envHelp)
		}
		fmt.Fprintln(out)
	}
}

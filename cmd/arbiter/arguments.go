package main

import (
	"fmt"
	"slices"
	"strings"
)

const schemaFlags = "--proto --message --go --type"

type cliOptions map[string][]string

func (options cliOptions) value(name string) string {
	values := options[name]
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

func (options cliOptions) enabled(name string) bool {
	return options.value(name) == "true"
}

// parseArguments accepts flags on either side of positional arguments.
func parseArguments(args []string, maxPositionals int, valueFlags, boolFlags string) ([]string, cliOptions, error) {
	valueNames, boolNames := strings.Fields(valueFlags), strings.Fields(boolFlags)
	options := make(cliOptions)
	var positionals []string
	afterFlags := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !afterFlags && arg == "--" {
			afterFlags = true
			continue
		}
		if afterFlags || arg == "-" || !strings.HasPrefix(arg, "-") {
			if maxPositionals >= 0 && len(positionals) >= maxPositionals {
				return nil, nil, usageError(fmt.Sprintf("unexpected argument %q", arg))
			}
			positionals = append(positionals, arg)
			continue
		}
		name, value, inline := strings.Cut(arg, "=")
		switch {
		case slices.Contains(boolNames, name):
			switch {
			case !inline:
				value = "true"
			case value != "true" && value != "false":
				return nil, nil, usageError(fmt.Sprintf("%s expects true or false", name))
			}
		case slices.Contains(valueNames, name):
			if !inline {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") || slices.Contains(valueNames, args[i+1]) {
					return nil, nil, usageError(fmt.Sprintf("%s requires a value", name))
				}
				i++
				value = args[i]
			}
		default:
			return nil, nil, usageError(fmt.Sprintf("unknown flag %q", name))
		}
		options[name] = append(options[name], value)
	}
	return positionals, options, nil
}

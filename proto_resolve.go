//go:build !wasm

package arbiter

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"m31labs.dev/arbiter/gostruct"
	"m31labs.dev/arbiter/ir"
	"m31labs.dev/arbiter/protoschema"
)

// resolveInputRef resolves an `input from proto|go "<path>" ...` declaration
// into a closed input schema, merged onto the program. A relative path is
// resolved against baseDir (the .arb file's directory). Both foreign-schema
// sources are parsed in-process with gotreesitter — no external toolchain.
func resolveInputRef(program *ir.Program, baseDir string) error {
	ref := program.InputRef
	if ref == nil {
		return nil
	}
	if ref.Message == "" {
		return fmt.Errorf("input from %s: a name is required", ref.Kind)
	}

	path, err := resolveContainedPath(baseDir, ref.Path, ref.Kind)
	if err != nil {
		return err
	}

	var (
		schema *ir.InputSchema
	)
	switch ref.Kind {
	case "go":
		schema, err = gostruct.FromStructFile(path, ref.Message)
	case "proto":
		if strings.HasSuffix(ref.Path, ".proto") {
			schema, err = protoschema.FromProtoFile(path, ref.Message)
		} else {
			// Compiled FileDescriptorSet (protoc/buf --descriptor_set_out).
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				return fmt.Errorf("input from proto: %w", readErr)
			}
			schema, err = protoschema.FromFileDescriptorSet(data, ref.Message)
		}
	default:
		return fmt.Errorf("input from %s: unsupported source kind", ref.Kind)
	}
	if err != nil {
		return fmt.Errorf("input from %s %q: %w", ref.Kind, ref.Path, err)
	}
	return mergeInjectedInputSchema(program, schema)
}

func resolveContainedPath(baseDir, relPath, kind string) (string, error) {
	if strings.TrimSpace(baseDir) == "" {
		return "", fmt.Errorf("input from %s requires compiling from a file with a base directory", kind)
	}
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("input from %s %q: absolute paths are not allowed", kind, relPath)
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return "", fmt.Errorf("input from %s %q: resolve base dir: %w", kind, relPath, err)
	}
	absBase = filepath.Clean(absBase)
	absPath := filepath.Clean(filepath.Join(absBase, relPath))
	if err := checkWithinRoot(absBase, absPath); err != nil {
		return "", fmt.Errorf("input from %s %q: %w", kind, relPath, err)
	}
	if realBase, err := filepath.EvalSymlinks(absBase); err == nil {
		if realPath, err := filepath.EvalSymlinks(absPath); err == nil {
			if err := checkWithinRoot(realBase, realPath); err != nil {
				return "", fmt.Errorf("input from %s %q: %w", kind, relPath, err)
			}
		} else if realParent, err := filepath.EvalSymlinks(filepath.Dir(absPath)); err == nil {
			if err := checkWithinRoot(realBase, realParent); err != nil {
				return "", fmt.Errorf("input from %s %q: %w", kind, relPath, err)
			}
		}
	}
	return absPath, nil
}

//go:build wasm

package arbiter

import (
	"fmt"

	"m31labs.dev/arbiter/ir"
)

func resolveInputRef(program *ir.Program, _ string) error {
	if program == nil || program.InputRef == nil {
		return nil
	}
	return fmt.Errorf("input from %s is not supported in wasm", program.InputRef.Kind)
}

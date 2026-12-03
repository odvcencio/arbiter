package gameai_test

import (
	"os/exec"
	"strings"
	"testing"
)

// runtimePackages must build without the .arb parser, the IR, the compiler or
// gotreesitter, because a browser client links them into its js/wasm binary.
var runtimePackages = []string{
	"m31labs.dev/arbiter/gameai",
	"m31labs.dev/arbiter/vm",
	"m31labs.dev/arbiter/bundle/wire",
	"m31labs.dev/arbiter/bytecode",
	"m31labs.dev/arbiter/gameai/internal/wasmprobe",
}

func forbiddenRuntimeDep(dep string) bool {
	if dep == "m31labs.dev/arbiter" {
		return true
	}
	for _, pkg := range []string{
		"m31labs.dev/arbiter/ir",
		"m31labs.dev/arbiter/compiler",
		"m31labs.dev/arbiter/decompile",
		"m31labs.dev/arbiter/gostruct",
		"m31labs.dev/arbiter/protoschema",
		"m31labs.dev/arbiter/grammar",
		"github.com/odvcencio/gotreesitter",
	} {
		if dep == pkg || strings.HasPrefix(dep, pkg+"/") {
			return true
		}
	}
	return false
}

// TestRuntimeDoesNotLinkParser fails if a change makes the runtime packages
// import the parser again, on the host target or on js/wasm.
func TestRuntimeDoesNotLinkParser(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not available")
	}
	for _, target := range [][]string{nil, {"GOOS=js", "GOARCH=wasm"}} {
		for _, pkg := range runtimePackages {
			cmd := exec.Command(goBin, "list", "-deps", pkg)
			if target != nil {
				cmd.Env = append(cmd.Environ(), target...)
			}
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("go list -deps %s %v: %v", pkg, target, err)
			}
			for _, dep := range strings.Fields(string(out)) {
				if forbiddenRuntimeDep(dep) {
					t.Errorf("%s %v imports %s", pkg, target, dep)
				}
			}
		}
	}
}

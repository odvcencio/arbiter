//go:build wasm

package arbiter

import "fmt"

func parseManifest(path string) (*Manifest, error) {
	return nil, fmt.Errorf("read manifest %s: arbiter.toml is not supported in wasm", path)
}

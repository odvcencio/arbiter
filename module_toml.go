//go:build !wasm

package arbiter

import (
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

// parseManifest reads and parses a TOML file into a Manifest.
func parseManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read manifest %s: %w", path, err)
	}
	var m Manifest
	if err := toml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse manifest %s: %w", path, err)
	}
	return &m, nil
}

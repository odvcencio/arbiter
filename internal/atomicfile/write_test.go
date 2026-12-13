package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReplacesAtomicallyAndPreservesMode(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "nested", "state.json")

	if err := Write(target, []byte("first"), 0o600); err != nil {
		t.Fatalf("first Write: %v", err)
	}
	if err := Write(target, []byte("second"), 0o644); err != nil {
		t.Fatalf("second Write: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "second" {
		t.Fatalf("content = %q, want second", string(got))
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600 preserved", info.Mode().Perm())
	}
}

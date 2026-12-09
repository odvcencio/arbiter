package arbiter

import (
	gotreesitter "github.com/odvcencio/gotreesitter"

	"m31labs.dev/arbiter/grammar"
)

//go:generate go run ./cmd/arbiter-grammar

// GetLanguage returns the compiled Arbiter tree-sitter language. Safe for
// concurrent use (internally cached).
func GetLanguage() (*gotreesitter.Language, error) { return grammar.Language() }

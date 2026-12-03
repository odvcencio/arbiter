package bundle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"m31labs.dev/arbiter"
	"m31labs.dev/arbiter/bundle/wire"
	"m31labs.dev/arbiter/govern"
)

// RulesArtifactExtension is the filename suffix for compiled governed rules.
const RulesArtifactExtension = ".arbrules"

const rulesArtifactVersion = 1

type rulesArtifact struct {
	Version  int               `json:"version"`
	Rules    []byte            `json:"rules"`
	Segments []artifactSegment `json:"segments,omitempty"`
}

type artifactSegment struct {
	Name  string `json:"name"`
	Rules []byte `json:"rules"`
}

// MarshalRulesArtifact encodes named rules and their compiled segment conditions.
func MarshalRulesArtifact(program *arbiter.Program) ([]byte, error) {
	if program == nil {
		return nil, fmt.Errorf("nil rules artifact program")
	}
	rules, err := wire.Marshal(program.Ruleset)
	if err != nil {
		return nil, err
	}
	artifact := rulesArtifact{Version: rulesArtifactVersion, Rules: rules}
	segments := program.Segments.All()
	slices.SortFunc(segments, func(a, b *govern.CompiledSegment) int {
		return strings.Compare(a.Name, b.Name)
	})
	for _, segment := range segments {
		compiled, err := wire.Marshal(segment.Ruleset)
		if err != nil {
			return nil, fmt.Errorf("encode segment %q: %w", segment.Name, err)
		}
		artifact.Segments = append(artifact.Segments, artifactSegment{Name: segment.Name, Rules: compiled})
	}
	return json.Marshal(artifact)
}

// UnmarshalRulesArtifact loads a governed stateless program without recompiling source.
func UnmarshalRulesArtifact(data []byte) (*arbiter.Program, error) {
	var artifact rulesArtifact
	if err := json.Unmarshal(data, &artifact); err != nil {
		return nil, err
	}
	if artifact.Version != rulesArtifactVersion {
		return nil, fmt.Errorf("unsupported rules artifact version %d", artifact.Version)
	}
	rules, err := wire.Unmarshal(artifact.Rules)
	if err != nil {
		return nil, err
	}
	segments := govern.NewSegmentSet()
	for _, segment := range artifact.Segments {
		if _, exists := segments.Get(segment.Name); exists || segment.Name == "" {
			return nil, fmt.Errorf("invalid rules artifact segment %q", segment.Name)
		}
		compiled, err := wire.Unmarshal(segment.Rules)
		if err != nil {
			return nil, fmt.Errorf("decode segment %q: %w", segment.Name, err)
		}
		segments.Add(&govern.CompiledSegment{Name: segment.Name, Ruleset: compiled})
	}
	// Missing segment dependencies would otherwise evaluate as a false gate.
	names := rules.Constants.Strings()
	for _, rule := range rules.Rules {
		if rule.HasSegment {
			if int(rule.SegmentNameIdx) >= len(names) {
				return nil, fmt.Errorf("invalid rules artifact segment reference")
			}
			if _, ok := segments.Get(names[rule.SegmentNameIdx]); !ok {
				return nil, fmt.Errorf("rules artifact is missing segment %q", names[rule.SegmentNameIdx])
			}
		}
	}
	return &arbiter.Program{Ruleset: rules, Segments: segments}, nil
}

// RulesArtifactDigest identifies the compiled rule and segment bytes.
func RulesArtifactDigest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

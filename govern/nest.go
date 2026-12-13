package govern

import (
	"maps"
	"sort"
	"strings"
)

// NestDottedKeys converts a flat map with dotted keys into nested maps.
// Callers' existing nested maps are copy-on-written rather than mutated.
func NestDottedKeys(flat map[string]any) map[string]any {
	if len(flat) == 0 {
		return map[string]any{}
	}
	hasDotted := false
	for k := range flat {
		if strings.IndexByte(k, '.') >= 0 {
			hasDotted = true
			break
		}
	}
	if !hasDotted {
		return flat
	}

	result := make(map[string]any, len(flat))
	dotted := make([]string, 0, len(flat))
	for k, v := range flat {
		if strings.IndexByte(k, '.') < 0 {
			result[k] = v
		} else {
			dotted = append(dotted, k)
		}
	}
	sort.Slice(dotted, func(i, j int) bool {
		leftDepth := strings.Count(dotted[i], ".")
		rightDepth := strings.Count(dotted[j], ".")
		if leftDepth != rightDepth {
			return leftDepth < rightDepth
		}
		return dotted[i] < dotted[j]
	})

	// Track maps allocated by NestDottedKeys so aliased maps from flat are
	// shallow-copied once before writing dotted child keys into them.
	owned := make(map[string]struct{})
	for _, k := range dotted {
		v := flat[k]
		current := result
		pathPrefix := ""
		rem := k
		for {
			dot := strings.IndexByte(rem, '.')
			if dot < 0 {
				current[rem] = v
				break
			}
			part := rem[:dot]
			rem = rem[dot+1:]
			if pathPrefix == "" {
				pathPrefix = part
			} else {
				pathPrefix += "." + part
			}
			next, ok := current[part].(map[string]any)
			if !ok {
				next = make(map[string]any)
				current[part] = next
				owned[pathPrefix] = struct{}{}
			} else if _, isOwned := owned[pathPrefix]; !isOwned {
				cloned := make(map[string]any, len(next)+1)
				maps.Copy(cloned, next)
				current[part] = cloned
				next = cloned
				owned[pathPrefix] = struct{}{}
			}
			current = next
		}
	}
	return result
}

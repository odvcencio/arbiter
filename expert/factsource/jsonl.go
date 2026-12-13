package factsource

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

func init() {
	Register(".jsonl", LoaderFunc(loadJSONL))
	RegisterSaver(".jsonl", SaverFunc(saveJSONL))
}

// loadJSONL reads a JSON Lines file — one JSON object per line.
// Same schema as JSON: each line must have "type" and "key".
// Lines starting with # or // are skipped. Empty lines are skipped.
func loadJSONL(path string) ([]Fact, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("jsonl: %w", err)
	}
	defer f.Close()

	var facts []Fact
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 10*1024*1024)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}

		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			return nil, fmt.Errorf("jsonl line %d: %w", lineNum, err)
		}

		typ, _ := obj["type"].(string)
		key, _ := obj["key"].(string)
		if typ == "" || key == "" {
			continue
		}

		fields := make(map[string]any, len(obj)-1)
		fields["key"] = key
		for k, v := range obj {
			if k == "type" {
				continue
			}
			fields[k] = v
		}

		facts = append(facts, Fact{Type: typ, Key: key, Fields: fields})
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("jsonl scan %s: %w", path, err)
	}

	return facts, nil
}

func saveJSONL(path string, facts []Fact) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("jsonl: %w", err)
	}
	defer f.Close()

	enc := json.NewEncoder(f)
	for _, obj := range factsToObjects(facts) {
		if err := enc.Encode(obj); err != nil {
			return fmt.Errorf("jsonl encode: %w", err)
		}
	}
	return nil
}

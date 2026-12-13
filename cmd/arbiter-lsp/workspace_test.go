package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func applyTextEdits(t *testing.T, content string, edits []map[string]any) string {
	t.Helper()
	type spanEdit struct {
		start int
		end   int
		text  string
	}
	idx := buildTextIndex(content)
	applied := make([]spanEdit, 0, len(edits))
	for _, ed := range edits {
		rng := ed["range"].(map[string]any)
		st := rng["start"].(map[string]any)
		en := rng["end"].(map[string]any)
		sLine := toInt(st["line"])
		sChar := toInt(st["character"])
		eLine := toInt(en["line"])
		eChar := toInt(en["character"])
		newText, _ := ed["newText"].(string)
		applied = append(applied, spanEdit{
			start: idx.offset(sLine, sChar),
			end:   idx.offset(eLine, eChar),
			text:  newText,
		})
	}
	// Apply from back to front so offsets remain valid.
	sort.Slice(applied, func(i, j int) bool {
		if applied[i].start != applied[j].start {
			return applied[i].start > applied[j].start
		}
		return applied[i].end > applied[j].end
	})
	out := content
	for _, ed := range applied {
		out = out[:ed.start] + ed.text + out[ed.end:]
	}
	return out
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case uint32:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

func TestCrossModuleDefinitionReferencesAndRename(t *testing.T) {
	dir := t.TempDir()
	fraudDir := filepath.Join(dir, "fraud")
	if err := os.MkdirAll(fraudDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scoringPath := filepath.Join(fraudDir, "scoring.arb")
	mainPath := filepath.Join(dir, "main.arb")
	aliasedPath := filepath.Join(dir, "aliased.arb")
	unrelatedPath := filepath.Join(dir, "unrelated.arb")

	scoringContent := `rule FraudCheck {
	when { true }
	then Allow {}
}

rule Helper {
	requires FraudCheck
	when { FraudCheck }
	then Allow {}
}
`
	mainContent := `import "fraud/scoring"

rule MainRule {
	requires scoring.FraudCheck
	when { scoring.FraudCheck }
	then Allow {}
}
`
	aliasedContent := `import "fraud/scoring" as fs

rule AliasedRule {
	requires fs.FraudCheck
	when { fs.FraudCheck }
	then Allow {}
}
`
	unrelatedContent := `rule FraudCheck {
	when { true }
	then Allow {}
}
`

	for p, c := range map[string]string{
		scoringPath:   scoringContent,
		mainPath:      mainContent,
		aliasedPath:   aliasedContent,
		unrelatedPath: unrelatedContent,
	} {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}

	rootURI := fileURI(dir)
	scoringURI := fileURI(scoringPath)
	mainURI := fileURI(mainPath)
	aliasedURI := fileURI(aliasedPath)
	unrelatedURI := fileURI(unrelatedPath)

	s := &server{files: make(map[string]*fileState)}
	// Initialize with workspaceFolders fallback to test rootURI tracking.
	initResp := s.handle(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "initialize",
		Params:  mustJSON(map[string]any{"workspaceFolders": []map[string]any{{"uri": rootURI}}}),
	})
	caps := initResp[0].Result.(map[string]any)["capabilities"].(map[string]any)
	if caps["workspaceSymbolProvider"] != true {
		t.Fatalf("expected workspaceSymbolProvider=true, got %v", caps["workspaceSymbolProvider"])
	}
	if caps["inlayHintProvider"] != true {
		t.Fatalf("expected inlayHintProvider=true, got %v", caps["inlayHintProvider"])
	}

	// Open main.arb and aliased.arb in server.
	s.handle(rpcMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didOpen",
		Params: mustJSON(map[string]any{
			"textDocument": map[string]any{"uri": mainURI, "text": mainContent, "version": 1},
		}),
	})
	s.handle(rpcMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/didOpen",
		Params: mustJSON(map[string]any{
			"textDocument": map[string]any{"uri": aliasedURI, "text": aliasedContent, "version": 1},
		}),
	})

	// 1. Definition on unaliased scoring.FraudCheck.
	line, char := positionForSubstring(t, mainContent, "scoring.FraudCheck")
	defResp := s.handle(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("2"),
		Method:  "textDocument/definition",
		Params: mustJSON(map[string]any{
			"textDocument": map[string]any{"uri": mainURI},
			"position":     map[string]any{"line": line, "character": char + len("scoring.") + 2},
		}),
	})
	defLoc, ok := defResp[0].Result.(map[string]any)
	if !ok || defLoc == nil {
		t.Fatalf("expected definition location, got %#v", defResp[0].Result)
	}
	if defLoc["uri"] != scoringURI {
		t.Fatalf("definition uri = %v, want %v", defLoc["uri"], scoringURI)
	}
	defStart := defLoc["range"].(map[string]any)["start"].(map[string]any)
	if toInt(defStart["line"]) != 0 || toInt(defStart["character"]) != len("rule ") {
		t.Fatalf("definition start = %+v, want line 0 col %d", defStart, len("rule "))
	}

	// 2. Definition on aliased fs.FraudCheck.
	aLine, aChar := positionForSubstring(t, aliasedContent, "fs.FraudCheck")
	aliasedDefResp := s.handle(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("3"),
		Method:  "textDocument/definition",
		Params: mustJSON(map[string]any{
			"textDocument": map[string]any{"uri": aliasedURI},
			"position":     map[string]any{"line": aLine, "character": aChar + len("fs.") + 1},
		}),
	})
	aliasedLoc, ok := aliasedDefResp[0].Result.(map[string]any)
	if !ok || aliasedLoc == nil || aliasedLoc["uri"] != scoringURI {
		t.Fatalf("expected aliased definition in %s, got %#v", scoringURI, aliasedDefResp[0].Result)
	}

	// 3. Cross-module references from fs.FraudCheck.
	refsResp := s.handle(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("4"),
		Method:  "textDocument/references",
		Params: mustJSON(map[string]any{
			"textDocument": map[string]any{"uri": aliasedURI},
			"position":     map[string]any{"line": aLine, "character": aChar + len("fs.") + 1},
		}),
	})
	refs, ok := refsResp[0].Result.([]map[string]any)
	if !ok {
		t.Fatalf("expected []map[string]any references, got %T", refsResp[0].Result)
	}
	refCounts := map[string]int{}
	for _, ref := range refs {
		refCounts[ref["uri"].(string)]++
	}
	if refCounts[scoringURI] != 3 {
		t.Fatalf("expected 3 refs in scoring.arb (decl + requires + when), got %d (%+v)", refCounts[scoringURI], refs)
	}
	if refCounts[mainURI] != 2 {
		t.Fatalf("expected 2 refs in main.arb, got %d", refCounts[mainURI])
	}
	if refCounts[aliasedURI] != 2 {
		t.Fatalf("expected 2 refs in aliased.arb, got %d", refCounts[aliasedURI])
	}
	if refCounts[unrelatedURI] != 0 {
		t.Fatalf("unrelated.arb does not import scoring and must have 0 refs, got %d", refCounts[unrelatedURI])
	}

	// 4. Cross-module rename from scoring.FraudCheck -> FraudScreening.
	renResp := s.handle(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("5"),
		Method:  "textDocument/rename",
		Params: mustJSON(map[string]any{
			"textDocument": map[string]any{"uri": mainURI},
			"position":     map[string]any{"line": line, "character": char + len("scoring.") + 1},
			"newName":      "FraudScreening",
		}),
	})
	wsEdit, ok := renResp[0].Result.(map[string]any)
	if !ok || wsEdit == nil {
		t.Fatalf("expected WorkspaceEdit, got %#v", renResp[0].Result)
	}
	changes := wsEdit["changes"].(map[string][]map[string]any)
	if _, exists := changes[unrelatedURI]; exists {
		t.Fatalf("unrelated.arb should not be modified by rename")
	}

	updatedScoring := applyTextEdits(t, scoringContent, changes[scoringURI])
	updatedMain := applyTextEdits(t, mainContent, changes[mainURI])
	updatedAliased := applyTextEdits(t, aliasedContent, changes[aliasedURI])

	if strings.Contains(updatedScoring, "FraudCheck") || strings.Count(updatedScoring, "FraudScreening") != 3 {
		t.Fatalf("unexpected renamed scoring.arb:\n%s", updatedScoring)
	}
	if !strings.Contains(updatedMain, "requires scoring.FraudScreening") || !strings.Contains(updatedMain, "when { scoring.FraudScreening }") {
		t.Fatalf("unexpected renamed main.arb:\n%s", updatedMain)
	}
	if !strings.Contains(updatedAliased, "requires fs.FraudScreening") || !strings.Contains(updatedAliased, "when { fs.FraudScreening }") {
		t.Fatalf("unexpected renamed aliased.arb:\n%s", updatedAliased)
	}

	// 5. Rename starting from the defining file (scoring.arb) must also update importing files.
	defSideRenResp := s.handle(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("6"),
		Method:  "textDocument/rename",
		Params: mustJSON(map[string]any{
			"textDocument": map[string]any{"uri": scoringURI},
			"position":     map[string]any{"line": 0, "character": len("rule ") + 1},
			"newName":      "FraudVerified",
		}),
	})
	defSideChanges := defSideRenResp[0].Result.(map[string]any)["changes"].(map[string][]map[string]any)
	if len(defSideChanges[scoringURI]) != 3 || len(defSideChanges[mainURI]) != 2 || len(defSideChanges[aliasedURI]) != 2 {
		t.Fatalf("expected edits across scoring, main, and aliased from defining file rename, got %+v", defSideChanges)
	}

	// 6. workspace/symbol via JSON-RPC.
	wsSymResp := s.handle(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("7"),
		Method:  "workspace/symbol",
		Params:  mustJSON(map[string]any{"query": "Fraud"}),
	})
	wsSyms := wsSymResp[0].Result.([]map[string]any)
	if len(wsSyms) < 2 {
		t.Fatalf("expected at least 2 workspace/symbol matches for 'Fraud', got %+v", wsSyms)
	}
}

func TestWorkspaceSymbolsAcrossFilesAndOverlays(t *testing.T) {
	dir := t.TempDir()
	// Ignored directory must be skipped.
	ignoredDir := filepath.Join(dir, "node_modules")
	if err := os.MkdirAll(ignoredDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ignoredDir, "ignored.arb"), []byte(`rule IgnoredRule { when { true } then Allow {} }`), 0o644); err != nil {
		t.Fatal(err)
	}

	diskOnlyPath := filepath.Join(dir, "defs.arb")
	diskOnlyContent := `const RiskCap = 100
segment HighRisk { amount > 50 }
fact Alert { reason: string }
outcome Decision { code: string }
strategy Route returns Decision {
	when { true } then Decision { code: "ok" }
}
flag EnableCheck default false {
	when { true } then true
}
template IsLarge(x) = x > 100
table tiers {
	name: string | limit: number
	"gold" | 1000
}
worker Notifier {
	input Alert
	output Decision
	audit
}
arbiter Watcher {
	poll 10s
}
expert rule Escalate {
	when {
		any f in facts.Alert {
			f.reason != ""
		}
	}
	then assert Alert { reason: "esc" }
}
`
	if err := os.WriteFile(diskOnlyPath, []byte(diskOnlyContent), 0o644); err != nil {
		t.Fatal(err)
	}

	overlayPath := filepath.Join(dir, "rules.arb")
	if err := os.WriteFile(overlayPath, []byte(`rule StaleDiskRule { when { true } then Allow {} }`), 0o644); err != nil {
		t.Fatal(err)
	}

	files := map[string]*fileState{
		fileURI(overlayPath): {
			uri:     fileURI(overlayPath),
			content: `rule LiveOverlayRule { when { true } then Allow {} }`,
		},
		"untitled:scratch.arb": {
			uri:     "untitled:scratch.arb",
			content: `const ScratchLimit = 42`,
		},
	}

	all := computeWorkspaceSymbols("", fileURI(dir), files)
	names := make(map[string]string, len(all))
	for _, sym := range all {
		names[sym["name"].(string)] = sym["location"].(map[string]any)["uri"].(string)
	}

	wantNames := []string{
		"RiskCap", "HighRisk", "Alert", "Decision", "Route",
		"EnableCheck", "IsLarge", "tiers", "Notifier", "Watcher", "Escalate",
		"LiveOverlayRule", "ScratchLimit",
	}
	for _, w := range wantNames {
		if _, ok := names[w]; !ok {
			t.Fatalf("missing expected workspace symbol %q in %+v", w, names)
		}
	}
	if _, ok := names["StaleDiskRule"]; ok {
		t.Fatalf("stale disk symbol should be shadowed by live overlay")
	}
	if _, ok := names["IgnoredRule"]; ok {
		t.Fatalf("node_modules symbol should be skipped")
	}

	// Query filtering (case-insensitive substring) and deterministic sort.
	filtered := computeWorkspaceSymbols("risk", fileURI(dir), files)
	if len(filtered) != 2 {
		t.Fatalf("expected 2 matches for 'risk' (HighRisk, RiskCap), got %+v", filtered)
	}
	if filtered[0]["name"] != "HighRisk" || filtered[1]["name"] != "RiskCap" {
		t.Fatalf("expected deterministic alphabetical order [HighRisk, RiskCap], got %+v", filtered)
	}
}

func TestInlayHintsConstsAndInputFromGo(t *testing.T) {
	dir := t.TempDir()
	goPath := filepath.Join(dir, "order.go")
	goContent := `package acme

type Order struct {
	ID    string  ` + "`arb:\"id\"`" + `
	Total float64 ` + "`arb:\"total\"`" + `
	VIP   bool    ` + "`arb:\"vip\"`" + `
}
`
	if err := os.WriteFile(goPath, []byte(goContent), 0o644); err != nil {
		t.Fatal(err)
	}

	arbPath := filepath.Join(dir, "order.arb")
	arbContent := `input from go "order.go" type "Order"

const THRESHOLD = 100
const DOUBLE_THRESHOLD = THRESHOLD * 2
const BAD_CONST = UNKNOWN + 1

rule BigOrder {
	when {
		total >= DOUBLE_THRESHOLD and id != "" and vip == true
	}
	then Flag { why: "big" }
}
`
	if err := os.WriteFile(arbPath, []byte(arbContent), 0o644); err != nil {
		t.Fatal(err)
	}

	arbURI := fileURI(arbPath)
	files := map[string]*fileState{
		arbURI: {uri: arbURI, content: arbContent},
	}

	fullRange := lspRange{
		Start: lspPosition{Line: 0, Character: 0},
		End:   lspPosition{Line: 20, Character: 0},
	}
	hints := computeInlayHints(arbURI, arbContent, files, fullRange)

	labels := make([]string, 0, len(hints))
	for _, h := range hints {
		labels = append(labels, h["label"].(string))
	}
	joined := strings.Join(labels, " | ")

	for _, want := range []string{"= 100", "= 200", ": number", ": string", ": boolean"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected inlay hint %q in %q (hints=%+v)", want, joined, hints)
		}
	}
	if strings.Contains(joined, "BAD_CONST") || strings.Contains(joined, "UNKNOWN") {
		t.Fatalf("unresolved constant should not emit hint, got %+v", hints)
	}

	// Verify range filtering: only line 8 (the `when` condition body).
	line8Hints := computeInlayHints(arbURI, arbContent, files, lspRange{
		Start: lspPosition{Line: 8, Character: 0},
		End:   lspPosition{Line: 8, Character: 100},
	})
	for _, h := range line8Hints {
		pos := h["position"].(map[string]any)
		if pos["line"].(int) != 8 {
			t.Fatalf("expected hint on line 8 only, got %+v", h)
		}
	}
	if len(line8Hints) != 4 {
		t.Fatalf("expected 4 hints on line 8 (total, DOUBLE_THRESHOLD, id, vip), got %d: %+v", len(line8Hints), line8Hints)
	}

	// Verify position is at the end of the token and paddingLeft is true.
	if line8Hints[0]["label"] != ": number" || line8Hints[0]["paddingLeft"] != true {
		t.Fatalf("unexpected first hint on line 8: %+v", line8Hints[0])
	}
	expectedCol := strings.Index(strings.Split(arbContent, "\n")[8], "total") + len("total")
	if line8Hints[0]["position"].(map[string]any)["character"] != expectedCol {
		t.Fatalf("hint character = %v, want %d (end of 'total')", line8Hints[0]["position"].(map[string]any)["character"], expectedCol)
	}

	// Verify textDocument/inlayHint over JSON-RPC with `input from proto` and `input.field`.
	protoPath := filepath.Join(dir, "acct.proto")
	if err := os.WriteFile(protoPath, []byte("syntax = \"proto3\";\npackage acme;\nmessage Account { string tier = 1; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	protoArbPath := filepath.Join(dir, "acct.arb")
	protoArbContent := `input from proto "acct.proto" message "acme.Account"
rule TierCheck {
	when { input.tier == "vip" }
	then Allow {}
}
`
	if err := os.WriteFile(protoArbPath, []byte(protoArbContent), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &server{files: map[string]*fileState{
		fileURI(protoArbPath): {uri: fileURI(protoArbPath), content: protoArbContent},
	}}
	inlayResp := s.handle(rpcMessage{
		JSONRPC: "2.0",
		ID:      json.RawMessage("11"),
		Method:  "textDocument/inlayHint",
		Params: mustJSON(map[string]any{
			"textDocument": map[string]any{"uri": fileURI(protoArbPath)},
			"range": map[string]any{
				"start": map[string]any{"line": 0, "character": 0},
				"end":   map[string]any{"line": 10, "character": 0},
			},
		}),
	})
	protoHints := inlayResp[0].Result.([]map[string]any)
	if len(protoHints) != 1 || protoHints[0]["label"] != ": string" {
		t.Fatalf("expected 1 ': string' hint for input.tier, got %+v", protoHints)
	}
}

func TestCodeActionsDeadCodeQuickFixes(t *testing.T) {
	t.Run("remove unreachable strategy candidate", func(t *testing.T) {
		content := `strategy Decision returns Outcome {
    when { true } then Allow {}
    when { amount > 100 } then Deny {}
}
`
		line, char := positionForSubstring(t, content, "when { amount > 100 }")
		params := codeActionParams{}
		params.TextDocument.URI = "untitled:strat.arb"
		params.Range.Start.Line = line
		params.Range.Start.Character = char
		params.Range.End = params.Range.Start
		params.Context.Diagnostics = []struct {
			Message string `json:"message"`
		}{
			{Message: "strategy Decision candidate Deny is unreachable: an earlier candidate always matches"},
		}

		actions := computeCodeActions(params.TextDocument.URI, content, map[string]*fileState{
			params.TextDocument.URI: {uri: params.TextDocument.URI, content: content},
		}, params)

		var fix map[string]any
		for _, a := range actions {
			if a["kind"] == "quickfix" && strings.Contains(a["title"].(string), "unreachable") {
				fix = a
				break
			}
		}
		if fix == nil {
			t.Fatalf("expected unreachable candidate quickfix, got %+v", actions)
		}
		edits := fix["edit"].(map[string]any)["changes"].(map[string]any)[params.TextDocument.URI].([]map[string]any)
		updated := applyTextEdits(t, content, edits)
		want := `strategy Decision returns Outcome {
    when { true } then Allow {}
}
`
		if updated != want {
			t.Fatalf("updated strategy:\n%q\nwant:\n%q", updated, want)
		}
	})

	t.Run("remove always-false rule", func(t *testing.T) {
		content := `rule LiveRule {
    when { amount > 10 }
    then Allow {}
}

rule DeadRule {
    when { false }
    then Deny {}
}
`
		line, char := positionForSubstring(t, content, "rule DeadRule")
		s := &server{files: map[string]*fileState{
			"untitled:rules.arb": {uri: "untitled:rules.arb", content: content},
		}}

		resp := s.handle(rpcMessage{
			JSONRPC: "2.0",
			ID:      json.RawMessage("10"),
			Method:  "textDocument/codeAction",
			Params: mustJSON(map[string]any{
				"textDocument": map[string]any{"uri": "untitled:rules.arb"},
				"range": map[string]any{
					"start": map[string]any{"line": line, "character": char},
					"end":   map[string]any{"line": line, "character": char + 4},
				},
				"context": map[string]any{
					"diagnostics": []map[string]any{
						{
							"message": "rule DeadRule can never match: its condition is always false",
							"range": map[string]any{
								"start": map[string]any{"line": line, "character": char},
								"end":   map[string]any{"line": line, "character": char + 1},
							},
						},
					},
				},
			}),
		})

		actions, ok := resp[0].Result.([]map[string]any)
		if !ok || len(actions) == 0 {
			t.Fatalf("expected quickfix action, got %#v", resp[0].Result)
		}
		var fix map[string]any
		for _, a := range actions {
			if a["kind"] == "quickfix" && strings.Contains(a["title"].(string), "DeadRule") {
				fix = a
				break
			}
		}
		if fix == nil {
			t.Fatalf("expected DeadRule quickfix, got %+v", actions)
		}
		edits := fix["edit"].(map[string]any)["changes"].(map[string]any)["untitled:rules.arb"].([]map[string]any)
		updated := applyTextEdits(t, content, edits)
		if strings.Contains(updated, "DeadRule") || !strings.Contains(updated, "LiveRule") {
			t.Fatalf("expected DeadRule removed and LiveRule kept, got:\n%s", updated)
		}
	})
}

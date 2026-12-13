package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/ir"
	"m31labs.dev/arbiter/units"
	gotreesitter "github.com/odvcencio/gotreesitter"
)

type codeActionParams struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Range struct {
		Start struct {
			Line      int `json:"line"`
			Character int `json:"character"`
		} `json:"start"`
		End struct {
			Line      int `json:"line"`
			Character int `json:"character"`
		} `json:"end"`
	} `json:"range"`
	Context struct {
		Diagnostics []struct {
			Message string `json:"message"`
		} `json:"diagnostics"`
	} `json:"context"`
}

type textIndex struct {
	lineStarts []int
}

type analysisDoc struct {
	uri         string
	path        string
	content     string
	index       textIndex
	projectRoot string
	overlay     map[string]string
	resolver    overlayModuleResolver
	imports     []importSite
	parsed      *arbiter.ParsedSource
	program     *ir.Program
	moduleCache map[string]*ir.Program
}

func (s *server) handleCodeAction(msg rpcMessage) rpcMessage {
	var params codeActionParams
	json.Unmarshal(msg.Params, &params)

	var rawDiag struct {
		Context struct {
			Diagnostics []struct {
				Range *lspRange `json:"range"`
			} `json:"diagnostics"`
		} `json:"context"`
	}
	_ = json.Unmarshal(msg.Params, &rawDiag)
	diagRanges := make([]*lspRange, len(rawDiag.Context.Diagnostics))
	for i, d := range rawDiag.Context.Diagnostics {
		diagRanges[i] = d.Range
	}

	s.mu.Lock()
	files := make(map[string]*fileState, len(s.files))
	for key, value := range s.files {
		copyState := *value
		files[key] = &copyState
	}
	current := files[params.TextDocument.URI]
	s.mu.Unlock()

	if current == nil {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: []any{}}
	}

	actions := computeCodeActionsWithRanges(params.TextDocument.URI, current.content, files, params, diagRanges)
	return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: actions}
}

func computeCodeActions(uri, content string, files map[string]*fileState, params codeActionParams) []map[string]any {
	return computeCodeActionsWithRanges(uri, content, files, params, nil)
}

func computeCodeActionsWithRanges(uri, content string, files map[string]*fileState, params codeActionParams, diagRanges []*lspRange) []map[string]any {
	doc := analyzeDocument(uri, content, files)
	if doc == nil {
		return nil
	}

	line := params.Range.Start.Line
	char := params.Range.Start.Character
	var actions []map[string]any

	for i, diag := range params.Context.Diagnostics {
		diagLine, diagChar := line, char
		if i < len(diagRanges) && diagRanges[i] != nil {
			diagLine = diagRanges[i].Start.Line
			diagChar = diagRanges[i].Start.Character
		}
		if action := missingOutcomeFieldAction(doc, diagLine, diagChar, diag.Message); action != nil {
			actions = append(actions, action)
		}
		if action := lookupElseAction(doc, diagLine, diagChar, diag.Message); action != nil {
			actions = append(actions, action)
		}
		if action := deadCodeQuickFixAction(doc, diagLine, diagChar, diag.Message); action != nil {
			actions = append(actions, action)
		}
	}

	if action := addRequiresAction(doc, line, char); action != nil {
		actions = append(actions, action)
	}
	actions = append(actions, importQuickFixActions(doc, line, char)...)
	return dedupeActions(actions)
}

func analyzeDocument(uri, content string, files map[string]*fileState) *analysisDoc {
	doc := &analysisDoc{
		uri:         uri,
		content:     content,
		index:       buildTextIndex(content),
		overlay:     snapshotOverlays(files),
		moduleCache: make(map[string]*ir.Program),
	}
	if path, ok := uriToPath(uri); ok {
		doc.path = path
		doc.projectRoot = projectRoot(path)
		doc.resolver = overlayModuleResolver{root: doc.projectRoot, overlays: doc.overlay}
		doc.imports = extractImportSites(path, content, doc.resolver)
	}
	parsed, err := arbiter.ParseSource([]byte(content))
	if err != nil {
		return doc
	}
	doc.parsed = parsed
	program, err := ir.Lower(parsed.Root, parsed.Source, parsed.Lang)
	if err != nil {
		return doc
	}
	doc.program = program
	return doc
}

func missingOutcomeFieldAction(doc *analysisDoc, line, char int, message string) map[string]any {
	fieldName, ok := missingFieldName(message)
	if !ok || doc.program == nil || doc.parsed == nil {
		return nil
	}
	thenBlock := smallestNodeContaining(doc.parsed.Root, doc.parsed.Lang, doc.index.offset(line, char), "then_block")
	if thenBlock == nil {
		return nil
	}
	actionNameNode := thenBlock.ChildByFieldName("action_name", doc.parsed.Lang)
	if actionNameNode == nil {
		return nil
	}
	actionName := sourceText(actionNameNode, []byte(doc.content))
	schema, ok := doc.program.OutcomeSchemaByName(actionName)
	if !ok || schema == nil {
		return nil
	}
	var field *ir.SchemaField
	for i := range schema.Fields {
		if schema.Fields[i].Name == fieldName {
			field = &schema.Fields[i]
			break
		}
	}
	if field == nil {
		return nil
	}
	closeLine, closeChar := doc.index.byteToPosition(int(thenBlock.EndByte()) - 1)
	blockIndent := lineIndent(doc.content, closeLine)
	newText := blockIndent + indentUnit(doc.content) + field.Name + ": " + zeroValueText(field.Type) + ",\n"
	return workspaceEditAction(
		fmt.Sprintf("Add missing field %q", field.Name),
		"quickfix",
		doc.uri,
		closeLine,
		closeChar,
		newText,
	)
}

func lookupElseAction(doc *analysisDoc, line, char int, message string) map[string]any {
	if !strings.Contains(message, "lookup without else may return null") || doc.program == nil || doc.parsed == nil {
		return nil
	}
	lookup := smallestNodeContaining(doc.parsed.Root, doc.parsed.Lang, doc.index.offset(line, char), "lookup_expr")
	if lookup == nil {
		return nil
	}
	if lookup.ChildByFieldName("else", doc.parsed.Lang) != nil {
		return nil
	}
	tableNode := lookup.ChildByFieldName("table", doc.parsed.Lang)
	if tableNode == nil {
		return nil
	}
	tableName := sourceText(tableNode, []byte(doc.content))
	table, ok := doc.program.TableByName(tableName)
	if !ok || table == nil || len(table.Columns) == 0 {
		return nil
	}
	parts := make([]string, 0, len(table.Columns))
	for _, col := range table.Columns {
		parts = append(parts, fmt.Sprintf("%s: %s", col.Name, zeroValueText(col.Type)))
	}
	insertLine, insertChar := doc.index.byteToPosition(int(lookup.EndByte()))
	return workspaceEditAction(
		"Add else clause to lookup",
		"quickfix",
		doc.uri,
		insertLine,
		insertChar,
		" else { "+strings.Join(parts, ", ")+" }",
	)
}

func addRequiresAction(doc *analysisDoc, line, char int) map[string]any {
	qualified, ok := qualifiedNameAtPosition(doc.content, line, char)
	if !ok || !doc.importedRuleOrFlag(qualified) || doc.parsed == nil {
		return nil
	}
	offset := doc.index.offset(line, char)
	decl := smallestNodeContaining(doc.parsed.Root, doc.parsed.Lang, offset, "rule_declaration", "expert_rule_declaration")
	if decl == nil {
		return nil
	}
	whenNode := decl.ChildByFieldName("condition", doc.parsed.Lang)
	if whenNode == nil || offset < int(whenNode.StartByte()) || offset > int(whenNode.EndByte()) {
		return nil
	}
	if declarationHasRequires(decl, doc.parsed.Lang, []byte(doc.content), qualified) {
		return nil
	}
	insertLine, insertChar := doc.index.byteToPosition(int(whenNode.StartByte()))
	indent := lineIndent(doc.content, insertLine)
	return workspaceEditAction(
		fmt.Sprintf("Add requires %s", qualified),
		"refactor.rewrite",
		doc.uri,
		insertLine,
		insertChar,
		indent+"requires "+qualified+"\n",
	)
}

func importQuickFixActions(doc *analysisDoc, line, char int) []map[string]any {
	qualified, ok := qualifiedNameAtPosition(doc.content, line, char)
	if !ok || doc.path == "" {
		return nil
	}
	parts := strings.SplitN(qualified, ".", 2)
	if len(parts) != 2 {
		return nil
	}
	qualifier := parts[0]
	target := parts[1]
	for _, site := range doc.imports {
		if site.Alias == qualifier {
			return nil
		}
	}
	candidates := doc.findImportCandidates(qualifier, target)
	if len(candidates) == 0 {
		return nil
	}
	insertLine := 0
	if len(doc.imports) > 0 {
		last := doc.imports[0]
		for _, site := range doc.imports[1:] {
			if site.Line > last.Line {
				last = site
			}
		}
		insertLine = last.Line + 1
	}
	var actions []map[string]any
	for _, candidate := range candidates {
		actions = append(actions, workspaceEditAction(
			fmt.Sprintf("Import %q", candidate),
			"quickfix",
			doc.uri,
			insertLine,
			0,
			fmt.Sprintf("import %q\n", candidate),
		))
	}
	return actions
}

func (d *analysisDoc) importedRuleOrFlag(qualified string) bool {
	if d.path == "" {
		return false
	}
	parts := strings.SplitN(qualified, ".", 2)
	if len(parts) != 2 {
		return false
	}
	qualifier, target := parts[0], parts[1]
	for _, site := range d.imports {
		if site.Alias != qualifier || site.ResolvedPath == "" || site.ResolveErr != nil {
			continue
		}
		module := d.loadModule(site.ResolvedPath)
		if module == nil {
			return false
		}
		if _, ok := module.RuleByName(target); ok {
			return true
		}
		if _, ok := module.FlagByName(target); ok {
			return true
		}
		return false
	}
	return false
}

func (d *analysisDoc) findImportCandidates(qualifier, target string) []string {
	root := d.projectRoot
	if root == "" {
		root = filepath.Dir(d.path)
	}
	var candidates []string
	seen := make(map[string]struct{})
	filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry == nil || entry.IsDir() {
			return nil
		}
		if filepath.Base(path) != qualifier+".arb" {
			return nil
		}
		module := d.loadModule(path)
		if module == nil {
			return nil
		}
		if !moduleDeclaresImportCandidate(module, target) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		importPath := filepath.ToSlash(strings.TrimSuffix(rel, ".arb"))
		if _, ok := seen[importPath]; ok {
			return nil
		}
		seen[importPath] = struct{}{}
		candidates = append(candidates, importPath)
		return nil
	})
	sort.Strings(candidates)
	return candidates
}

// moduleDeclaresImportCandidate reports whether a module declares the
// target name as a rule, flag, template, or table — the declaration
// kinds an import quick fix can reasonably offer to import (for example
// `risk.HighRisk(...)` template calls and `lookup risk.limits`).
func moduleDeclaresImportCandidate(module *ir.Program, target string) bool {
	if module == nil {
		return false
	}
	if _, ok := module.RuleByName(target); ok {
		return true
	}
	if _, ok := module.FlagByName(target); ok {
		return true
	}
	if _, ok := module.TableByName(target); ok {
		return true
	}
	for _, tpl := range module.Templates {
		if tpl.Name == target {
			return true
		}
	}
	return false
}

func (d *analysisDoc) loadModule(path string) *ir.Program {
	path = filepath.Clean(path)
	if module, ok := d.moduleCache[path]; ok {
		return module
	}
	content, ok := d.overlay[path]
	if !ok {
		bytes, err := os.ReadFile(path)
		if err != nil {
			d.moduleCache[path] = nil
			return nil
		}
		content = string(bytes)
	}
	parsed, err := arbiter.ParseSource([]byte(content))
	if err != nil {
		d.moduleCache[path] = nil
		return nil
	}
	module, err := ir.Lower(parsed.Root, parsed.Source, parsed.Lang)
	if err != nil {
		d.moduleCache[path] = nil
		return nil
	}
	d.moduleCache[path] = module
	return module
}

func declarationHasRequires(node *gotreesitter.Node, lang *gotreesitter.Language, source []byte, qualified string) bool {
	for i := 0; i < int(node.NamedChildCount()); i++ {
		child := node.NamedChild(i)
		if child.Type(lang) != "rule_requires" {
			continue
		}
		nameNode := child.ChildByFieldName("name", lang)
		if nameNode == nil {
			continue
		}
		if sourceText(nameNode, source) == qualified {
			return true
		}
	}
	return false
}

func smallestNodeContaining(root *gotreesitter.Node, lang *gotreesitter.Language, offset int, types ...string) *gotreesitter.Node {
	if root == nil || offset < 0 {
		return nil
	}
	typeSet := make(map[string]struct{}, len(types))
	for _, typ := range types {
		typeSet[typ] = struct{}{}
	}
	var best *gotreesitter.Node
	var visit func(*gotreesitter.Node)
	visit = func(node *gotreesitter.Node) {
		if node == nil {
			return
		}
		start := int(node.StartByte())
		end := int(node.EndByte())
		if offset < start || offset > end {
			return
		}
		if _, ok := typeSet[node.Type(lang)]; ok {
			if best == nil || (end-start) < int(best.EndByte()-best.StartByte()) {
				best = node
			}
		}
		for i := 0; i < int(node.NamedChildCount()); i++ {
			visit(node.NamedChild(i))
		}
	}
	visit(root)
	return best
}

func missingFieldName(message string) (string, bool) {
	const marker = `missing required field "`
	idx := strings.Index(message, marker)
	if idx < 0 {
		return "", false
	}
	rest := message[idx+len(marker):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		return "", false
	}
	return rest[:end], true
}

func qualifiedNameAtPosition(content string, line, char int) (string, bool) {
	lines := strings.Split(content, "\n")
	if line < 0 || line >= len(lines) {
		return "", false
	}
	text := lines[line]
	if len(text) == 0 {
		return "", false
	}
	if char >= len(text) {
		char = len(text) - 1
	}
	if char < 0 {
		return "", false
	}
	start, end := char, char
	for start > 0 && isQualifiedChar(text[start-1]) {
		start--
	}
	for end < len(text) && isQualifiedChar(text[end]) {
		end++
	}
	word := text[start:end]
	if strings.Count(word, ".") != 1 {
		return "", false
	}
	parts := strings.SplitN(word, ".", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	if !isIdentifier(parts[0]) || !isIdentifier(parts[1]) {
		return "", false
	}
	return word, true
}

func isQualifiedChar(ch byte) bool {
	return isIdentChar(ch) || ch == '.'
}

func isIdentifier(text string) bool {
	if text == "" {
		return false
	}
	for i := range len(text) {
		if !isIdentChar(text[i]) {
			return false
		}
	}
	return true
}

func workspaceEditAction(title, kind, uri string, line, char int, newText string) map[string]any {
	return map[string]any{
		"title": title,
		"kind":  kind,
		"edit": map[string]any{
			"changes": map[string]any{
				uri: []map[string]any{{
					"range": map[string]any{
						"start": map[string]any{"line": line, "character": char},
						"end":   map[string]any{"line": line, "character": char},
					},
					"newText": newText,
				}},
			},
		},
	}
}

func workspaceDeleteAction(title, kind, uri string, startLine, startChar, endLine, endChar int) map[string]any {
	return map[string]any{
		"title": title,
		"kind":  kind,
		"edit": map[string]any{
			"changes": map[string]any{
				uri: []map[string]any{{
					"range": map[string]any{
						"start": map[string]any{"line": startLine, "character": startChar},
						"end":   map[string]any{"line": endLine, "character": endChar},
					},
					"newText": "",
				}},
			},
		},
	}
}

func deadCodeQuickFixAction(doc *analysisDoc, line, char int, message string) map[string]any {
	isUnreachable := strings.Contains(message, "is unreachable")
	isNeverMatch := strings.Contains(message, "can never match")
	if (!isUnreachable && !isNeverMatch) || doc.parsed == nil || doc.parsed.Root == nil {
		return nil
	}

	offset := doc.index.offset(line, char)
	var node *gotreesitter.Node
	var title string

	switch {
	case isUnreachable || strings.Contains(message, "candidate"):
		node = smallestNodeContaining(doc.parsed.Root, doc.parsed.Lang, offset, "strategy_when_candidate", "strategy_else_candidate", "strategy_candidate")
		if node == nil {
			node = findStrategyCandidateNodeFromMessage(doc.parsed.Root, doc.parsed.Lang, []byte(doc.content), message)
		}
		if node == nil {
			return nil
		}
		label := candidateActionLabel(node, doc.parsed.Lang, []byte(doc.content))
		if isUnreachable {
			if label != "" {
				title = fmt.Sprintf("Remove unreachable candidate %s", label)
			} else {
				title = "Remove unreachable candidate"
			}
		} else {
			if label != "" {
				title = fmt.Sprintf("Remove always-false candidate %s", label)
			} else {
				title = "Remove always-false candidate"
			}
		}
	case strings.HasPrefix(message, "flag "):
		node = smallestNodeContaining(doc.parsed.Root, doc.parsed.Lang, offset, "flag_rule")
		if node == nil {
			node = findFlagRuleNodeFromMessage(doc.parsed.Root, doc.parsed.Lang, []byte(doc.content), message)
		}
		if node == nil {
			return nil
		}
		title = "Remove always-false flag rule"
	default:
		node = smallestNodeContaining(doc.parsed.Root, doc.parsed.Lang, offset, "rule_declaration")
		if node == nil {
			node = findRuleNodeFromMessage(doc.parsed.Root, doc.parsed.Lang, []byte(doc.content), message)
		}
		if node == nil {
			return nil
		}
		nameNode := node.ChildByFieldName("name", doc.parsed.Lang)
		if nameNode != nil {
			title = fmt.Sprintf("Remove always-false rule %s", sourceText(nameNode, []byte(doc.content)))
		} else {
			title = "Remove always-false rule"
		}
	}

	startByte, endByte := cleanNodeRemovalRange(doc.content, int(node.StartByte()), int(node.EndByte()))
	startLine, startChar := doc.index.byteToPosition(startByte)
	endLine, endChar := doc.index.byteToPosition(endByte)
	return workspaceDeleteAction(title, "quickfix", doc.uri, startLine, startChar, endLine, endChar)
}

func candidateActionLabel(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	if node == nil {
		return ""
	}
	if node.Type(lang) == "strategy_candidate" && node.NamedChildCount() > 0 {
		node = node.NamedChild(0)
	}
	if actionNode := node.ChildByFieldName("action_name", lang); actionNode != nil {
		return sourceText(actionNode, src)
	}
	return ""
}

func findRuleNodeFromMessage(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, message string) *gotreesitter.Node {
	fields := strings.Fields(message)
	if len(fields) < 2 || fields[0] != "rule" {
		return nil
	}
	ruleName := fields[1]
	for i := 0; i < int(root.NamedChildCount()); i++ {
		child := root.NamedChild(i)
		if child.Type(lang) != "rule_declaration" {
			continue
		}
		if nameNode := child.ChildByFieldName("name", lang); nameNode != nil && sourceText(nameNode, src) == ruleName {
			return child
		}
	}
	return nil
}

func findStrategyCandidateNodeFromMessage(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, message string) *gotreesitter.Node {
	// Format: "strategy <S> candidate <C> is unreachable..." or "... can never match..."
	fields := strings.Fields(message)
	if len(fields) < 4 || fields[0] != "strategy" || fields[2] != "candidate" {
		return nil
	}
	stratName, candLabel := fields[1], fields[3]
	var matched *gotreesitter.Node
	for i := 0; i < int(root.NamedChildCount()); i++ {
		child := root.NamedChild(i)
		if child.Type(lang) != "strategy_declaration" {
			continue
		}
		nameNode := child.ChildByFieldName("name", lang)
		if nameNode == nil || sourceText(nameNode, src) != stratName {
			continue
		}
		for j := 0; j < int(child.NamedChildCount()); j++ {
			c := child.NamedChild(j)
			if c.Type(lang) == "strategy_candidate" && candidateActionLabel(c, lang, src) == candLabel {
				matched = c
			}
		}
	}
	return matched
}

func findFlagRuleNodeFromMessage(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, message string) *gotreesitter.Node {
	// Format: "flag <F> rule <N> can never match..."
	fields := strings.Fields(message)
	if len(fields) < 4 || fields[0] != "flag" || fields[2] != "rule" {
		return nil
	}
	flagName := fields[1]
	var ruleIdx int
	if _, err := fmt.Sscanf(fields[3], "%d", &ruleIdx); err != nil || ruleIdx < 0 {
		return nil
	}
	for i := 0; i < int(root.NamedChildCount()); i++ {
		child := root.NamedChild(i)
		if child.Type(lang) != "flag_declaration" {
			continue
		}
		nameNode := child.ChildByFieldName("name", lang)
		if nameNode == nil || sourceText(nameNode, src) != flagName {
			continue
		}
		idx := 0
		for j := 0; j < int(child.NamedChildCount()); j++ {
			c := child.NamedChild(j)
			if c.Type(lang) != "flag_rule" {
				continue
			}
			if idx == ruleIdx {
				return c
			}
			idx++
		}
	}
	return nil
}

func cleanNodeRemovalRange(content string, startByte, endByte int) (int, int) {
	if startByte < 0 {
		startByte = 0
	}
	if endByte > len(content) {
		endByte = len(content)
	}
	if endByte < startByte {
		endByte = startByte
	}

	lineStart := startByte
	for lineStart > 0 && content[lineStart-1] != '\n' {
		lineStart--
	}
	leadingOnlyWS := true
	for i := lineStart; i < startByte; i++ {
		if content[i] != ' ' && content[i] != '\t' {
			leadingOnlyWS = false
			break
		}
	}

	if leadingOnlyWS {
		trailEnd := endByte
		for trailEnd < len(content) && (content[trailEnd] == ' ' || content[trailEnd] == '\t') {
			trailEnd++
		}
		if trailEnd < len(content) && content[trailEnd] == '\r' && trailEnd+1 < len(content) && content[trailEnd+1] == '\n' {
			startByte = lineStart
			endByte = trailEnd + 2
		} else if trailEnd < len(content) && content[trailEnd] == '\n' {
			startByte = lineStart
			endByte = trailEnd + 1
		} else if trailEnd == len(content) {
			startByte = lineStart
			endByte = trailEnd
			if startByte > 0 && content[startByte-1] == '\n' {
				startByte--
				if startByte > 0 && content[startByte-1] == '\r' {
					startByte--
				}
			}
		}
		if startByte == 0 && endByte < len(content) {
			if content[endByte] == '\r' && endByte+1 < len(content) && content[endByte+1] == '\n' {
				endByte += 2
			} else if content[endByte] == '\n' {
				endByte++
			}
		}
	}

	return startByte, endByte
}

func buildTextIndex(content string) textIndex {
	starts := []int{0}
	for i, ch := range content {
		if ch == '\n' {
			starts = append(starts, i+1)
		}
	}
	return textIndex{lineStarts: starts}
}

func (t textIndex) offset(line, char int) int {
	if len(t.lineStarts) == 0 {
		return 0
	}
	if line < 0 {
		return 0
	}
	if line >= len(t.lineStarts) {
		return len(t.lineStarts) - 1
	}
	return t.lineStarts[line] + max(0, char)
}

func (t textIndex) byteToPosition(offset int) (int, int) {
	if offset < 0 {
		return 0, 0
	}
	line := sort.Search(len(t.lineStarts), func(i int) bool { return t.lineStarts[i] > offset }) - 1
	if line < 0 {
		line = 0
	}
	return line, offset - t.lineStarts[line]
}

func lineIndent(content string, line int) string {
	lines := strings.Split(content, "\n")
	if line < 0 || line >= len(lines) {
		return ""
	}
	text := lines[line]
	i := 0
	for i < len(text) && (text[i] == ' ' || text[i] == '\t') {
		i++
	}
	return text[:i]
}

func indentUnit(content string) string {
	if strings.Contains(content, "\t") {
		return "\t"
	}
	return "    "
}

func zeroValueText(fieldType ir.FieldType) string {
	switch fieldType.Base {
	case "string":
		return `""`
	case "bool", "boolean":
		return "false"
	case "number", "decimal":
		if fieldType.Dimension == "" {
			return "0"
		}
		if fieldType.Dimension == "percentage" {
			return "0 pct"
		}
		if units.KnownDimension(fieldType.Dimension) {
			symbols := units.SymbolsForDimension(fieldType.Dimension)
			if len(symbols) > 0 {
				return "0 " + symbols[0]
			}
		}
		return "0 " + fieldType.Dimension
	case "timestamp":
		return "1970-01-01T00:00:00Z"
	default:
		return "null"
	}
}

func dedupeActions(actions []map[string]any) []map[string]any {
	if len(actions) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(actions))
	seen := make(map[string]struct{}, len(actions))
	for _, action := range actions {
		title, _ := action["title"].(string)
		if title == "" {
			continue
		}
		if _, ok := seen[title]; ok {
			continue
		}
		seen[title] = struct{}{}
		out = append(out, action)
	}
	return out
}

func sourceText(node *gotreesitter.Node, source []byte) string {
	return string(source[node.StartByte():node.EndByte()])
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}

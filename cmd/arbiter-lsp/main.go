// Command arbiter-lsp implements a Language Server Protocol server for Arbiter
// .arb files. It provides diagnostics, go-to-definition, hover, and completions.
//
// Usage:
//
//	arbiter-lsp (runs on stdin/stdout, launched by the editor)
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"m31labs.dev/arbiter/explore"
	"m31labs.dev/arbiter/format"
	"m31labs.dev/arbiter/internal/buildinfo"
	"m31labs.dev/arbiter/ir"
)

func main() {
	log.SetOutput(os.Stderr)
	log.SetPrefix("[arbiter-lsp] ")

	s := &server{
		files: make(map[string]*fileState),
	}
	s.run(os.Stdin, os.Stdout)
}

type server struct {
	mu    sync.Mutex
	files map[string]*fileState
}

type fileState struct {
	uri     string
	content string
	version int
}

// --- JSON-RPC 2.0 ---

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (s *server) run(in io.Reader, out io.Writer) {
	reader := bufio.NewReader(in)
	writer := bufio.NewWriter(out)

	for {
		msg, err := readMessage(reader)
		if err != nil {
			if err == io.EOF {
				return
			}
			log.Printf("read error: %v", err)
			return
		}

		responses := s.handle(msg)
		for _, resp := range responses {
			if err := writeMessage(writer, resp); err != nil {
				log.Printf("write error: %v", err)
				return
			}
		}
		writer.Flush()
	}
}

func (s *server) handle(msg rpcMessage) []rpcMessage {
	switch msg.Method {
	case "initialize":
		return []rpcMessage{s.handleInitialize(msg)}
	case "initialized":
		return nil
	case "shutdown":
		return []rpcMessage{{JSONRPC: "2.0", ID: msg.ID, Result: nil}}
	case "exit":
		os.Exit(0)
		return nil
	case "textDocument/didOpen":
		return s.handleDidOpen(msg)
	case "textDocument/didChange":
		return s.handleDidChange(msg)
	case "textDocument/didSave":
		return s.handleDidSave(msg)
	case "textDocument/didClose":
		return s.handleDidClose(msg)
	case "textDocument/completion":
		return []rpcMessage{s.handleCompletion(msg)}
	case "textDocument/hover":
		return []rpcMessage{s.handleHover(msg)}
	case "textDocument/definition":
		return []rpcMessage{s.handleDefinition(msg)}
	case "textDocument/references":
		return []rpcMessage{s.handleReferences(msg)}
	case "textDocument/rename":
		return []rpcMessage{s.handleRename(msg)}
	case "textDocument/documentSymbol":
		return []rpcMessage{s.handleDocumentSymbol(msg)}
	case "textDocument/formatting":
		return []rpcMessage{s.handleFormatting(msg)}
	case "textDocument/codeAction":
		return []rpcMessage{s.handleCodeAction(msg)}
	case "textDocument/semanticTokens/full":
		return []rpcMessage{s.handleSemanticTokens(msg)}
	default:
		if msg.ID != nil {
			return []rpcMessage{{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Error:   &rpcError{Code: -32601, Message: "method not found: " + msg.Method},
			}}
		}
		return nil
	}
}

// --- Initialize ---

func (s *server) handleInitialize(msg rpcMessage) rpcMessage {
	return rpcMessage{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Result: map[string]any{
			"capabilities": map[string]any{
				"textDocumentSync": map[string]any{
					"openClose": true,
					"change":    1, // Full sync
					"save":      map[string]any{"includeText": true},
				},
				"completionProvider":         map[string]any{"triggerCharacters": []string{".", " "}},
				"hoverProvider":              true,
				"definitionProvider":         true,
				"referencesProvider":         true,
				"renameProvider":             true,
				"documentSymbolProvider":     true,
				"documentFormattingProvider": true,
				"codeActionProvider":         true,
				"semanticTokensProvider": map[string]any{
					"legend": map[string]any{
						"tokenTypes":     semanticTokenTypes,
						"tokenModifiers": semanticTokenModifiers,
					},
					"full": true,
				},
				"diagnosticProvider": map[string]any{"interFileDependencies": true, "workspaceDiagnostics": false},
			},
			"serverInfo": map[string]any{
				"name":    "arbiter-lsp",
				"version": buildinfo.Version,
			},
		},
	}
}

// --- Document Sync ---

type didOpenParams struct {
	TextDocument struct {
		URI     string `json:"uri"`
		Text    string `json:"text"`
		Version int    `json:"version"`
	} `json:"textDocument"`
}

type didChangeParams struct {
	TextDocument struct {
		URI     string `json:"uri"`
		Version int    `json:"version"`
	} `json:"textDocument"`
	ContentChanges []struct {
		Text string `json:"text"`
	} `json:"contentChanges"`
}

type didSaveParams struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Text string `json:"text"`
}

func (s *server) handleDidOpen(msg rpcMessage) []rpcMessage {
	var params didOpenParams
	json.Unmarshal(msg.Params, &params)
	s.mu.Lock()
	s.files[params.TextDocument.URI] = &fileState{
		uri:     params.TextDocument.URI,
		content: params.TextDocument.Text,
		version: params.TextDocument.Version,
	}
	s.mu.Unlock()
	return s.publishDiagnostics(params.TextDocument.URI)
}

func (s *server) handleDidChange(msg rpcMessage) []rpcMessage {
	var params didChangeParams
	json.Unmarshal(msg.Params, &params)
	s.mu.Lock()
	if f, ok := s.files[params.TextDocument.URI]; ok {
		if len(params.ContentChanges) > 0 {
			f.content = params.ContentChanges[len(params.ContentChanges)-1].Text
		}
		f.version = params.TextDocument.Version
	}
	s.mu.Unlock()
	return s.publishDiagnostics(params.TextDocument.URI)
}

func (s *server) handleDidSave(msg rpcMessage) []rpcMessage {
	var params didSaveParams
	json.Unmarshal(msg.Params, &params)
	if params.Text != "" {
		s.mu.Lock()
		if f, ok := s.files[params.TextDocument.URI]; ok {
			f.content = params.Text
		}
		s.mu.Unlock()
	}
	return s.publishDiagnostics(params.TextDocument.URI)
}

func (s *server) handleDidClose(msg rpcMessage) []rpcMessage {
	var params struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	json.Unmarshal(msg.Params, &params)
	s.mu.Lock()
	delete(s.files, params.TextDocument.URI)
	s.mu.Unlock()
	return s.publishDiagnostics(params.TextDocument.URI)
}

// --- Diagnostics ---

func (s *server) publishDiagnostics(uri string) []rpcMessage {
	s.mu.Lock()
	files := make(map[string]*fileState, len(s.files))
	for key, value := range s.files {
		copyState := *value
		files[key] = &copyState
	}
	s.mu.Unlock()

	workspace := compileWorkspaceDiagnostics(files)
	var notifications []rpcMessage
	for key, diags := range workspace {
		notifications = append(notifications, s.diagnosticNotification(key, diags))
	}
	if _, ok := files[uri]; !ok && uri != "" {
		notifications = append(notifications, s.diagnosticNotification(uri, nil))
	}
	return notifications
}

func (s *server) diagnosticNotification(uri string, diags []map[string]any) rpcMessage {
	if diags == nil {
		diags = []map[string]any{}
	}
	return rpcMessage{
		JSONRPC: "2.0",
		Method:  "textDocument/publishDiagnostics",
		Params:  mustJSON(map[string]any{"uri": uri, "diagnostics": diags}),
	}
}

// --- Completion ---

type textDocumentPositionParams struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Position struct {
		Line      int `json:"line"`
		Character int `json:"character"`
	} `json:"position"`
}

func (s *server) handleCompletion(msg rpcMessage) rpcMessage {
	var params textDocumentPositionParams
	json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	f, ok := s.files[params.TextDocument.URI]
	if !ok {
		s.mu.Unlock()
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: []any{}}
	}
	content := f.content
	s.mu.Unlock()

	items := computeCompletions(content, params.Position.Line, params.Position.Character)
	return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: items}
}

func computeCompletions(source string, line, col int) []map[string]any {
	summary := getSummary([]byte(source))
	tables := mergedTables(source, summary)

	// Contextual completions come from the raw text around the cursor so
	// they also work in partial buffers that do not compile yet.
	items := contextualCompletions(source, line, col, tables)

	if summary == nil {
		for _, tpl := range parseTemplateDecls(source) {
			items = append(items, templateCompletionItem(tpl))
		}
		for _, tbl := range tables {
			items = append(items, tableCompletionItem(tbl))
		}
		items = append(items, keywordCompletions()...)
		return dedupeCompletionItems(items)
	}

	// Offer fact types.
	for _, f := range summary.FactSchemas {
		items = append(items, map[string]any{
			"label":  f.Name,
			"kind":   22, // Struct
			"detail": "fact",
		})
	}
	// Offer outcome types.
	for _, o := range summary.OutcomeSchemas {
		items = append(items, map[string]any{
			"label":  o.Name,
			"kind":   22,
			"detail": "outcome",
		})
	}
	// Offer segment names from rules that reference them.
	seenSegments := make(map[string]bool)
	for _, r := range summary.Rules {
		if r.Segment != "" && !seenSegments[r.Segment] {
			seenSegments[r.Segment] = true
			items = append(items, map[string]any{
				"label":  r.Segment,
				"kind":   15, // Enum
				"detail": "segment",
			})
		}
	}
	// Offer strategy names.
	for _, strat := range summary.Strategies {
		items = append(items, map[string]any{
			"label":  strat.Name,
			"kind":   3, // Function
			"detail": "strategy returns " + strat.Returns,
		})
	}
	// Offer rule names (for requires/excludes).
	for _, r := range summary.Rules {
		items = append(items, map[string]any{
			"label":  r.Name,
			"kind":   12, // Value
			"detail": "rule → " + r.Action,
		})
	}
	for _, r := range summary.ExpertRules {
		items = append(items, map[string]any{
			"label":  r.Name,
			"kind":   12,
			"detail": "expert rule → " + r.Kind + " " + r.Target,
		})
	}

	// Offer template names (parameterized expression macros).
	for _, tpl := range parseTemplateDecls(source) {
		items = append(items, templateCompletionItem(tpl))
	}
	// Offer table names (for lookup expressions).
	for _, tbl := range tables {
		items = append(items, tableCompletionItem(tbl))
	}

	items = append(items, keywordCompletions()...)
	return dedupeCompletionItems(items)
}

// templateDecl is a template declaration parsed from raw source text.
// Text parsing (rather than the compiled summary, which has no template
// list) keeps hover, symbols, definition, and completions working for
// templates in buffers that fail to compile elsewhere.
type templateDecl struct {
	Name       string
	Params     []string
	Body       string
	Line       int
	KeywordCol int
	NameCol    int
	EndCol     int
}

var templateDeclRe = regexp.MustCompile(`^\s*template\s+([A-Za-z_][A-Za-z0-9_]*)\s*\(([^)]*)\)\s*=\s*(.*)$`)

func parseTemplateDecls(source string) []templateDecl {
	var out []templateDecl
	for i, line := range strings.Split(source, "\n") {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			continue
		}
		m := templateDeclRe.FindStringSubmatchIndex(line)
		if m == nil {
			continue
		}
		var params []string
		for _, p := range strings.Split(line[m[4]:m[5]], ",") {
			if p = strings.TrimSpace(p); p != "" {
				params = append(params, p)
			}
		}
		bodyCode, _ := splitLineComment(line[m[6]:m[7]])
		out = append(out, templateDecl{
			Name:       line[m[2]:m[3]],
			Params:     params,
			Body:       strings.TrimSpace(bodyCode),
			Line:       i,
			KeywordCol: strings.Index(line, "template"),
			NameCol:    m[2],
			EndCol:     len(strings.TrimRight(line, " \t")),
		})
	}
	return out
}

// parsedTable is a table declaration parsed from raw source text, or
// enriched from the compiled summary when one is available.
type parsedTable struct {
	Name       string
	Columns    []parsedTableColumn
	Rows       int
	Line       int
	KeywordCol int
}

type parsedTableColumn struct {
	Name string
	Type string
}

var tableDeclRe = regexp.MustCompile(`^\s*table\s+([A-Za-z_][A-Za-z0-9_]*)`)

func parseTableDecls(source string) []parsedTable {
	lines := strings.Split(source, "\n")
	var out []parsedTable
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			continue
		}
		m := tableDeclRe.FindStringSubmatchIndex(line)
		if m == nil {
			continue
		}
		tbl := parsedTable{
			Name:       line[m[2]:m[3]],
			Line:       i,
			KeywordCol: strings.Index(line, "table"),
		}
		depth := braceDeltaOutsideStrings(line)
		headerSeen := false
		for j := i + 1; j < len(lines) && depth > 0; j++ {
			nextDepth := depth + braceDeltaOutsideStrings(lines[j])
			if nextDepth <= 0 {
				break
			}
			codePart, _ := splitLineComment(strings.TrimLeft(lines[j], " \t"))
			if content := strings.TrimSpace(codePart); content != "" {
				if !headerSeen {
					headerSeen = true
					tbl.Columns = parseTableHeader(content)
				} else {
					tbl.Rows++
				}
			}
			depth = nextDepth
		}
		out = append(out, tbl)
	}
	return out
}

func parseTableHeader(content string) []parsedTableColumn {
	var cols []parsedTableColumn
	for _, segment := range splitUnquotedPipesText(content) {
		segment = strings.TrimSpace(segment)
		if segment == "" {
			continue
		}
		name, typ, _ := strings.Cut(segment, ":")
		cols = append(cols, parsedTableColumn{Name: strings.TrimSpace(name), Type: strings.TrimSpace(typ)})
	}
	return cols
}

// mergedTables returns text-parsed tables enriched with summary column
// types and row counts when a compiled summary is available.
func mergedTables(source string, summary *explore.Summary) []parsedTable {
	tables := parseTableDecls(source)
	if summary == nil {
		return tables
	}
	index := make(map[string]int, len(tables))
	for i, tbl := range tables {
		index[tbl.Name] = i
	}
	for _, decl := range summary.DataDeclarations {
		if decl.Kind != "table" {
			continue
		}
		cols := make([]parsedTableColumn, 0, len(decl.Fields))
		for _, f := range decl.Fields {
			cols = append(cols, parsedTableColumn{Name: f.Name, Type: f.Type})
		}
		if idx, ok := index[decl.Name]; ok {
			tables[idx].Columns = cols
			tables[idx].Rows = decl.Rows
		} else {
			index[decl.Name] = len(tables)
			tables = append(tables, parsedTable{Name: decl.Name, Columns: cols, Rows: decl.Rows})
		}
	}
	return tables
}

// splitLineComment splits a line at the first '#' outside a string
// literal, returning the code and comment parts (comment includes '#').
func splitLineComment(line string) (string, string) {
	inString := false
	var strChar byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if !inString && c == '#' {
			return line[:i], line[i:]
		}
		if !inString && (c == '"' || c == '\'') {
			inString = true
			strChar = c
			continue
		}
		if inString && c == strChar {
			escaped := false
			j := i - 1
			for j >= 0 && line[j] == '\\' {
				escaped = !escaped
				j--
			}
			if !escaped {
				inString = false
			}
		}
	}
	return line, ""
}

func splitUnquotedPipesText(s string) []string {
	var parts []string
	start := 0
	inString := false
	var strChar byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !inString && (c == '"' || c == '\'') {
			inString = true
			strChar = c
			continue
		}
		if inString {
			if c == strChar {
				escaped := false
				j := i - 1
				for j >= 0 && s[j] == '\\' {
					escaped = !escaped
					j--
				}
				if !escaped {
					inString = false
				}
			}
			continue
		}
		if c == '|' {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

func braceDeltaOutsideStrings(line string) int {
	code, _ := splitLineComment(line)
	depth := 0
	inString := false
	var strChar byte
	for i := 0; i < len(code); i++ {
		c := code[i]
		if !inString && (c == '"' || c == '\'') {
			inString = true
			strChar = c
			continue
		}
		if inString {
			if c == strChar {
				escaped := false
				j := i - 1
				for j >= 0 && code[j] == '\\' {
					escaped = !escaped
					j--
				}
				if !escaped {
					inString = false
				}
			}
			continue
		}
		if c == '{' {
			depth++
		} else if c == '}' {
			depth--
		}
	}
	return depth
}

// findTextDefinitionSpan locates a template or table declaration in raw
// source text. It backs go-to-definition when the compiled symbol list
// has no entry (templates are absent from it) or fails to build.
func findTextDefinitionSpan(content, name string) *ir.Span {
	lines := strings.Split(content, "\n")
	for _, tpl := range parseTemplateDecls(content) {
		if tpl.Name == name {
			return &ir.Span{
				StartRow: uint32(tpl.Line), StartCol: uint32(tpl.KeywordCol),
				EndRow: uint32(tpl.Line), EndCol: uint32(tpl.EndCol),
			}
		}
	}
	for _, tbl := range parseTableDecls(content) {
		if tbl.Name == name && tbl.Line >= 0 && tbl.Line < len(lines) {
			return &ir.Span{
				StartRow: uint32(tbl.Line), StartCol: uint32(tbl.KeywordCol),
				EndRow: uint32(tbl.Line), EndCol: uint32(len(strings.TrimRight(lines[tbl.Line], " \t"))),
			}
		}
	}
	return nil
}

// snippetCompletion builds a completion item whose insert text is an LSP
// snippet (insertTextFormat 2), so clause scaffolds land with editable
// placeholders instead of bare keywords.
func snippetCompletion(label, detail, insertText string) map[string]any {
	return map[string]any{
		"label":            label,
		"kind":             14, // Keyword
		"detail":           detail,
		"insertText":       insertText,
		"insertTextFormat": 2, // Snippet
	}
}

func dedupeCompletionItems(items []map[string]any) []map[string]any {
	seen := make(map[string]bool, len(items))
	out := items[:0]
	for _, item := range items {
		label, _ := item["label"].(string)
		if label != "" {
			if seen[label] {
				continue
			}
			seen[label] = true
		}
		out = append(out, item)
	}
	return out
}

func templateCompletionItem(tpl templateDecl) map[string]any {
	return map[string]any{
		"label": tpl.Name,
		"kind":  3, // Function
		"detail": fmt.Sprintf("template %s(%s) = %s", tpl.Name, strings.Join(tpl.Params, ", "), tpl.Body),
	}
}

func tableCompletionItem(tbl parsedTable) map[string]any {
	return map[string]any{
		"label":  tbl.Name,
		"kind":   22, // Struct-like data declaration
		"detail": tableDetail(tbl),
	}
}

func tableDetail(tbl parsedTable) string {
	parts := make([]string, 0, len(tbl.Columns))
	for _, col := range tbl.Columns {
		parts = append(parts, fmt.Sprintf("%s: %s", col.Name, col.Type))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("table (%s)", rowCountLabel(tbl.Rows))
	}
	return fmt.Sprintf("table: %s (%s)", strings.Join(parts, ", "), rowCountLabel(tbl.Rows))
}

func rowCountLabel(n int) string {
	if n == 1 {
		return "1 row"
	}
	return fmt.Sprintf("%d rows", n)
}

var (
	inputAloneRe           = regexp.MustCompile(`^input$`)
	inputFromAloneRe       = regexp.MustCompile(`^input\s+from$`)
	inputFromKindDoneRe    = regexp.MustCompile(`^input\s+from\s+(proto|go)$`)
	lookupClauseRe         = regexp.MustCompile(`\blookup(?:\s+([A-Za-z_][A-Za-z0-9_]*))?`)
	lookupWhereRe          = regexp.MustCompile(`\bwhere\b`)
	lookupOrderByRe        = regexp.MustCompile(`\border\s+by\b`)
	lookupElseWordRe       = regexp.MustCompile(`\belse\b`)
	whenThenWordRe         = regexp.MustCompile(`\b(when|then)\b`)
)

const (
	inputProtoDetail = `input from proto "<path.proto>" message "<pkg.Message>"`
	inputGoDetail    = `input from go "<path.go>" type "<StructName>"`
)

func inputFromProtoCompletions() []map[string]any {
	return []map[string]any{
		snippetCompletion("proto", inputProtoDetail, `proto "${1:order.proto}" message "${2:acme.Order}"`),
		snippetCompletion("input from proto", inputProtoDetail, `input from proto "${1:order.proto}" message "${2:acme.Order}"`),
	}
}

func inputFromGoCompletions() []map[string]any {
	return []map[string]any{
		snippetCompletion("go", inputGoDetail, `go "${1:order.go}" type "${2:Order}"`),
		snippetCompletion("input from go", inputGoDetail, `input from go "${1:order.go}" type "${2:Order}"`),
	}
}

// contextualCompletions returns completions suggested by the text before
// the cursor on the current line: `input from proto|go` bindings at the
// top level, active-window clauses directly inside a governed
// declaration, and lookup clauses after a `lookup <table>` head.
func contextualCompletions(source string, line, col int, tables []parsedTable) []map[string]any {
	lines := strings.Split(source, "\n")
	if line < 0 || line >= len(lines) {
		return nil
	}
	lineText := lines[line]
	if col < 0 {
		col = 0
	}
	if col > len(lineText) {
		col = len(lineText)
	}
	prefix := strings.TrimRight(lineText[:col], " \t")
	trimmed := strings.TrimLeft(prefix, " \t")

	var items []map[string]any

	// `input from proto|go ...` binding heads.
	switch {
	case inputFromAloneRe.MatchString(trimmed) || inputFromKindDoneRe.MatchString(trimmed):
		items = append(items, inputFromProtoCompletions()...)
		items = append(items, inputFromGoCompletions()...)
	case inputAloneRe.MatchString(trimmed):
		items = append(items, snippetCompletion("from", `input from proto|go "<path>" "<message|type>"`, "from "))
		items = append(items, inputFromProtoCompletions()...)
		items = append(items, inputFromGoCompletions()...)
	}

	// Lookup clause scaffolds: where / order by / else, plus the looked-up
	// table's column names once a where or order-by clause is started.
	if locs := lookupClauseRe.FindAllStringSubmatchIndex(prefix, -1); len(locs) > 0 {
		last := locs[len(locs)-1]
		suffix := prefix[last[0]:]
		var tableName string
		if last[2] >= 0 {
			tableName = prefix[last[2]:last[3]]
		}
		if tableName == "" {
			for _, tbl := range tables {
				items = append(items, tableCompletionItem(tbl))
			}
		} else {
			items = append(items, lookupClauseCompletions(suffix, tableName, tables)...)
		}
	}

	// Active-window clauses directly inside a rule/flag/expert/strategy
	// body (or on its header line), before any when/then on this line.
	if kind, direct := enclosingDeclKind(lines, line, prefix); direct && isGovernedDeclKind(kind) && !whenThenWordRe.MatchString(prefix) {
		items = append(items, activeWindowCompletions()...)
	}

	// Top-level scaffolds on an empty line.
	if trimmed == "" && depthBeforeLine(lines, line) == 0 {
		items = append(items, inputFromProtoCompletions()...)
		items = append(items, inputFromGoCompletions()...)
		items = append(items, snippetCompletion("template", "template <Name>(<params>) = <expr>", "template ${1:Name}(${2:param}) = ${3:expr}"))
	}

	return items
}

func lookupClauseCompletions(suffix, tableName string, tables []parsedTable) []map[string]any {
	var cols []parsedTableColumn
	for _, tbl := range tables {
		if tbl.Name == tableName {
			cols = tbl.Columns
			break
		}
	}
	elseInsert := "else { ${1:column}: ${2:value} }"
	if len(cols) > 0 {
		elseInsert = fmt.Sprintf("else { %s: ${1:value} }", cols[0].Name)
	}
	items := []map[string]any{
		snippetCompletion("where", "lookup ... where <expr>", "where ${1:condition}"),
		snippetCompletion("order by", "lookup ... order by <column> asc|desc", "order by ${1:column} ${2|asc,desc|}"),
		snippetCompletion("else", "lookup ... else { <column>: <value>, ... }", elseInsert),
		snippetCompletion("lookup where order by else", "lookup <table> where <expr> order by <column> asc|desc else { <column>: <value> }", "lookup ${1:table} where ${2:condition} order by ${3:column} ${4|asc,desc|} else { ${5:column}: ${6:value} }"),
	}
	addColumns := func() {
		for _, col := range cols {
			items = append(items, map[string]any{
				"label":  col.Name,
				"kind":   6, // Variable
				"detail": fmt.Sprintf("table %s column: %s", tableName, col.Type),
			})
		}
	}
	if lookupWhereRe.MatchString(suffix) || lookupOrderByRe.MatchString(suffix) || lookupElseWordRe.MatchString(suffix) {
		addColumns()
	}
	if lookupOrderByRe.MatchString(suffix) {
		items = append(items,
			map[string]any{"label": "asc", "kind": 14, "detail": "order by <column> asc"},
			map[string]any{"label": "desc", "kind": 14, "detail": "order by <column> desc"},
		)
	}
	return items
}

func activeWindowCompletions() []map[string]any {
	return []map[string]any{
		snippetCompletion("active_from", "active_from <timestamp> (inclusive)", "active_from ${1:2026-01-01T00:00:00Z}"),
		snippetCompletion("active_until", "active_until <timestamp> (exclusive)", "active_until ${1:2027-01-01T00:00:00Z}"),
	}
}

func isGovernedDeclKind(kind string) bool {
	switch kind {
	case "rule", "expert", "flag", "strategy":
		return true
	}
	return false
}

// declHeadKind returns the first word token of a declaration line.
func declHeadKind(line string) string {
	code, _ := splitLineComment(strings.TrimLeft(line, " \t"))
	fields := strings.Fields(code)
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

func depthBeforeLine(lines []string, line int) int {
	depth := 0
	for i := 0; i < line && i < len(lines); i++ {
		depth += braceDeltaOutsideStrings(lines[i])
		if depth < 0 {
			depth = 0
		}
	}
	return depth
}

// enclosingDeclKind reports the top-level declaration kind enclosing the
// cursor line and whether the cursor sits directly in that declaration's
// body (depth 1) rather than inside a nested when/then block.
func enclosingDeclKind(lines []string, line int, prefix string) (string, bool) {
	depth := 0
	kind := ""
	kindDepth := 0
	for i := 0; i < line && i < len(lines); i++ {
		delta := braceDeltaOutsideStrings(lines[i])
		if depth == 0 && delta > 0 {
			kind = declHeadKind(lines[i])
			kindDepth = depth + delta
		}
		depth += delta
		if depth <= 0 {
			depth = 0
			kind = ""
			kindDepth = 0
		}
	}
	if depth == 0 {
		if head := declHeadKind(prefix); head != "" {
			return head, true
		}
		return "", false
	}
	return kind, kindDepth != 0 && depth == kindDepth
}

func keywordCompletions() []map[string]any {
	keywords := []string{
		"rule", "expert", "strategy", "flag", "segment", "const", "template",
		"fact", "outcome", "feature", "worker", "arbiter", "input", "table",
		"import", "as", "include", "from", "proto", "go", "message", "type", "tag", "tags",
		"when", "then", "otherwise", "else", "let", "lookup", "where", "order", "by", "asc", "desc",
		"assert", "emit", "retract", "modify", "set", "returns", "variant", "defaults", "split",
		"requires", "excludes", "kill_switch", "active_from", "active_until",
		"rollout", "percent", "namespace", "priority", "per_fact", "no_loop", "stable",
		"activation_group", "for", "within", "stable_for", "cooldown", "debounce", "cycles",
		"any", "all", "none", "in", "between", "contains", "retains", "subset_of", "superset_of",
		"vague_contains", "starts_with", "ends_with", "matches", "is", "and", "or", "not",
		"on", "off", "true", "false", "null", "now", "abs", "min", "max", "round", "floor", "ceil",
		"sum", "count", "avg", "secret",
	}
	var items []map[string]any
	for _, kw := range keywords {
		items = append(items, map[string]any{
			"label": kw,
			"kind":  14, // Keyword
		})
	}
	return items
}

// --- Hover ---

func (s *server) handleHover(msg rpcMessage) rpcMessage {
	var params textDocumentPositionParams
	json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	f, ok := s.files[params.TextDocument.URI]
	if !ok {
		s.mu.Unlock()
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}
	content := f.content
	s.mu.Unlock()

	word := wordAtPosition(content, params.Position.Line, params.Position.Character)
	if word == "" {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}

	hover := computeHover([]byte(content), word)
	if hover == "" {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}

	return rpcMessage{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Result: map[string]any{
			"contents": map[string]any{
				"kind":  "markdown",
				"value": hover,
			},
		},
	}
}

func computeHover(source []byte, word string) string {
	// Templates are parsed from text: the compiled summary has no
	// template list, and text hover also works in partial buffers.
	for _, tpl := range parseTemplateDecls(string(source)) {
		if tpl.Name == word {
			return fmt.Sprintf("**template** `%s(%s)` = `%s`", tpl.Name, strings.Join(tpl.Params, ", "), tpl.Body)
		}
	}

	summary := getSummary(source)

	// Tables: show column names/types and the row count.
	for _, tbl := range mergedTables(string(source), summary) {
		if tbl.Name == word {
			return tableHover(tbl)
		}
	}

	if summary == nil {
		return ""
	}

	// Check facts.
	for _, f := range summary.FactSchemas {
		if f.Name == word {
			var fields []string
			for _, field := range f.Fields {
				fields = append(fields, fmt.Sprintf("  %s: %s", field.Name, field.Type))
			}
			return fmt.Sprintf("**fact** `%s`\n```\n%s\n```", f.Name, strings.Join(fields, "\n"))
		}
	}
	// Check outcomes.
	for _, o := range summary.OutcomeSchemas {
		if o.Name == word {
			var fields []string
			for _, field := range o.Fields {
				fields = append(fields, fmt.Sprintf("  %s: %s", field.Name, field.Type))
			}
			return fmt.Sprintf("**outcome** `%s`\n```\n%s\n```", o.Name, strings.Join(fields, "\n"))
		}
	}
	// Check rules.
	for _, r := range summary.Rules {
		if r.Name == word {
			return fmt.Sprintf("**rule** `%s` (priority %d%s) → `%s`", r.Name, r.Priority, hoverKillSwitch(r.KillSwitch), r.Action)
		}
	}
	// Check expert rules.
	for _, r := range summary.ExpertRules {
		if r.Name == word {
			return fmt.Sprintf("**expert rule** `%s` (priority %d%s) → %s `%s`", r.Name, r.Priority, hoverKillSwitch(r.KillSwitch), r.Kind, r.Target)
		}
	}
	// Check strategies.
	for _, strat := range summary.Strategies {
		if strat.Name == word {
			return fmt.Sprintf("**strategy** `%s` returns `%s`", strat.Name, strat.Returns)
		}
	}
	return ""
}

func tableHover(tbl parsedTable) string {
	var fields []string
	for _, col := range tbl.Columns {
		fields = append(fields, fmt.Sprintf("  %s: %s", col.Name, col.Type))
	}
	if len(fields) == 0 {
		return fmt.Sprintf("**table** `%s` (%s)", tbl.Name, rowCountLabel(tbl.Rows))
	}
	return fmt.Sprintf("**table** `%s` (%s)\n```\n%s\n```", tbl.Name, rowCountLabel(tbl.Rows), strings.Join(fields, "\n"))
}

func hoverKillSwitch(state ir.KillSwitchState) string {
	if !state.IsSet() {
		return ""
	}
	return ", kill_switch " + string(state)
}

// --- Definition ---

func (s *server) handleDefinition(msg rpcMessage) rpcMessage {
	var params textDocumentPositionParams
	json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	f, ok := s.files[params.TextDocument.URI]
	if !ok {
		s.mu.Unlock()
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}
	content := f.content
	s.mu.Unlock()

	word := wordAtPosition(content, params.Position.Line, params.Position.Character)
	if word == "" {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}

	span := findDefinition([]byte(content), word)
	if span == nil {
		span = findTextDefinitionSpan(content, word)
	}
	if span == nil {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}

	return rpcMessage{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Result: map[string]any{
			"uri": params.TextDocument.URI,
			"range": map[string]any{
				"start": map[string]any{"line": span.StartRow, "character": span.StartCol},
				"end":   map[string]any{"line": span.EndRow, "character": span.EndCol},
			},
		},
	}
}

// --- References ---

func (s *server) handleReferences(msg rpcMessage) rpcMessage {
	var params textDocumentPositionParams
	json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	f, ok := s.files[params.TextDocument.URI]
	if !ok {
		s.mu.Unlock()
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: []any{}}
	}
	content := f.content
	s.mu.Unlock()

	word := wordAtPosition(content, params.Position.Line, params.Position.Character)
	if word == "" {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: []any{}}
	}

	refs := findReferences([]byte(content), word)
	locations := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		locations = append(locations, map[string]any{
			"uri": params.TextDocument.URI,
			"range": map[string]any{
				"start": map[string]any{"line": ref.StartRow, "character": ref.StartCol},
				"end":   map[string]any{"line": ref.EndRow, "character": ref.EndCol},
			},
		})
	}
	return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: locations}
}

// --- Rename ---

func (s *server) handleRename(msg rpcMessage) rpcMessage {
	var params struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Position struct {
			Line      int `json:"line"`
			Character int `json:"character"`
		} `json:"position"`
		NewName string `json:"newName"`
	}
	json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	f, ok := s.files[params.TextDocument.URI]
	if !ok {
		s.mu.Unlock()
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}
	content := f.content
	s.mu.Unlock()

	word := wordAtPosition(content, params.Position.Line, params.Position.Character)
	if word == "" {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}

	// Find all occurrences of the word in the source for text-based rename.
	lines := strings.Split(content, "\n")
	var edits []map[string]any
	for lineIdx, line := range lines {
		start := 0
		for {
			idx := strings.Index(line[start:], word)
			if idx < 0 {
				break
			}
			pos := start + idx
			// Check word boundaries.
			if pos > 0 && isIdentChar(line[pos-1]) {
				start = pos + len(word)
				continue
			}
			end := pos + len(word)
			if end < len(line) && isIdentChar(line[end]) {
				start = end
				continue
			}
			edits = append(edits, map[string]any{
				"range": map[string]any{
					"start": map[string]any{"line": lineIdx, "character": pos},
					"end":   map[string]any{"line": lineIdx, "character": end},
				},
				"newText": params.NewName,
			})
			start = end
		}
	}

	if len(edits) == 0 {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: nil}
	}

	return rpcMessage{
		JSONRPC: "2.0",
		ID:      msg.ID,
		Result: map[string]any{
			"changes": map[string]any{
				params.TextDocument.URI: edits,
			},
		},
	}
}

// --- Document Symbols ---

func (s *server) handleDocumentSymbol(msg rpcMessage) rpcMessage {
	var params struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	f, ok := s.files[params.TextDocument.URI]
	if !ok {
		s.mu.Unlock()
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: []any{}}
	}
	content := f.content
	s.mu.Unlock()

	syms := getSymbols([]byte(content))
	result := make([]map[string]any, 0, len(syms))
	for _, sym := range syms {
		kind := symbolKind(sym.kind)
		result = append(result, map[string]any{
			"name": sym.name,
			"kind": kind,
			"range": map[string]any{
				"start": map[string]any{"line": sym.span.StartRow, "character": sym.span.StartCol},
				"end":   map[string]any{"line": sym.span.EndRow, "character": sym.span.EndCol},
			},
			"selectionRange": map[string]any{
				"start": map[string]any{"line": sym.span.StartRow, "character": sym.span.StartCol},
				"end":   map[string]any{"line": sym.span.StartRow, "character": sym.span.StartCol + uint32(len(sym.name))},
			},
		})
	}
	// Templates are not part of the compiled symbol list, so add them
	// from the raw text with a selection range over the template name.
	for _, tpl := range parseTemplateDecls(content) {
		duplicate := false
		for _, sym := range syms {
			if sym.kind == "template" && sym.name == tpl.Name {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		result = append(result, map[string]any{
			"name": tpl.Name,
			"kind": symbolKind("template"),
			"range": map[string]any{
				"start": map[string]any{"line": tpl.Line, "character": tpl.KeywordCol},
				"end":   map[string]any{"line": tpl.Line, "character": tpl.EndCol},
			},
			"selectionRange": map[string]any{
				"start": map[string]any{"line": tpl.Line, "character": tpl.NameCol},
				"end":   map[string]any{"line": tpl.Line, "character": tpl.NameCol + len(tpl.Name)},
			},
		})
	}
	return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: result}
}

func symbolKind(kind string) int {
	switch kind {
	case "rule", "expert", "template":
		return 12 // Function
	case "fact", "outcome":
		return 23 // Struct
	case "segment":
		return 14 // Enum
	case "strategy":
		return 6 // Method
	case "const":
		return 14 // Constant
	case "flag":
		return 8 // Field
	case "worker":
		return 9 // Constructor
	case "arbiter":
		return 2 // Module
	case "table":
		return 16 // Array (closest LSP kind for a data table)
	default:
		return 1 // File
	}
}

// --- Formatting ---

func (s *server) handleFormatting(msg rpcMessage) rpcMessage {
	var params struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	f, ok := s.files[params.TextDocument.URI]
	if !ok {
		s.mu.Unlock()
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: []any{}}
	}
	content := f.content
	s.mu.Unlock()

	formatted := string(format.Format([]byte(content)))
	if formatted == content {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: []any{}}
	}

	// Count lines in original document.
	lineCount := strings.Count(content, "\n")
	if len(content) > 0 && content[len(content)-1] != '\n' {
		lineCount++
	}

	// Return a single TextEdit that replaces the entire document.
	edits := []map[string]any{
		{
			"range": map[string]any{
				"start": map[string]any{"line": 0, "character": 0},
				"end":   map[string]any{"line": lineCount, "character": 0},
			},
			"newText": formatted,
		},
	}
	return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: edits}
}

// --- Helpers ---

func wordAtPosition(content string, line, col int) string {
	lines := strings.Split(content, "\n")
	if line < 0 || line >= len(lines) {
		return ""
	}
	l := lines[line]
	if col < 0 || col >= len(l) {
		return ""
	}
	// Expand left and right to find word boundary.
	start, end := col, col
	for start > 0 && isIdentChar(l[start-1]) {
		start--
	}
	for end < len(l) && isIdentChar(l[end]) {
		end++
	}
	return l[start:end]
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// --- LSP Transport ---

func readMessage(r *bufio.Reader) (rpcMessage, error) {
	// Read headers.
	contentLength := 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return rpcMessage{}, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		if strings.HasPrefix(line, "Content-Length:") {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Content-Length:")))
			if err == nil {
				contentLength = n
			}
		}
	}
	if contentLength == 0 {
		return rpcMessage{}, fmt.Errorf("missing Content-Length")
	}
	body := make([]byte, contentLength)
	if _, err := io.ReadFull(r, body); err != nil {
		return rpcMessage{}, err
	}
	var msg rpcMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		return rpcMessage{}, err
	}
	return msg, nil
}

func writeMessage(w *bufio.Writer, msg rpcMessage) error {
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(body))
	if _, err := w.WriteString(header); err != nil {
		return err
	}
	_, err = w.Write(body)
	return err
}

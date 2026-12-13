package main

import (
	"encoding/json"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	gotreesitter "github.com/odvcencio/gotreesitter"
	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/ir"
)

const maxWorkspaceFiles = 500

var skipWorkspaceDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"target":       true,
	"dist":         true,
	"vendor":       true,
}

var lspParserPool sync.Pool

type lspPosition struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type lspRange struct {
	Start lspPosition `json:"start"`
	End   lspPosition `json:"end"`
}

type workspaceFile struct {
	uri     string
	path    string
	content string
}

type workspaceSymbolDecl struct {
	name     string
	kind     string
	uri      string
	declSpan ir.Span
	nameSpan ir.Span
}

// pathToFileURI converts a filesystem path to a file:// URI.
func pathToFileURI(path string) string {
	if path == "" {
		return ""
	}
	absPath, err := filepath.Abs(path)
	if err == nil {
		path = absPath
	}
	path = filepath.ToSlash(filepath.Clean(path))
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: "file", Path: path}).String()
}

func spanToLSPRange(span ir.Span) map[string]any {
	return map[string]any{
		"start": map[string]any{"line": int(span.StartRow), "character": int(span.StartCol)},
		"end":   map[string]any{"line": int(span.EndRow), "character": int(span.EndCol)},
	}
}

func spanForCSTNode(n *gotreesitter.Node) ir.Span {
	if n == nil {
		return ir.Span{}
	}
	start := n.StartPoint()
	end := n.EndPoint()
	return ir.Span{
		StartByte: n.StartByte(),
		EndByte:   n.EndByte(),
		StartRow:  start.Row,
		StartCol:  start.Column,
		EndRow:    end.Row,
		EndCol:    end.Column,
	}
}

func parseSourceTolerant(content string) (*gotreesitter.Tree, *gotreesitter.Language, []byte) {
	lang, err := arbiter.GetLanguage()
	if err != nil || lang == nil {
		return nil, nil, nil
	}
	var parser *gotreesitter.Parser
	if v := lspParserPool.Get(); v != nil {
		parser = v.(*gotreesitter.Parser)
	} else {
		parser = gotreesitter.NewParser(lang)
	}
	src := []byte(content)
	tree, err := parser.Parse(src)
	lspParserPool.Put(parser)
	if err != nil || tree == nil {
		return nil, nil, nil
	}
	return tree, lang, src
}

func snapshotFiles(src map[string]*fileState) map[string]*fileState {
	out := make(map[string]*fileState, len(src))
	for k, v := range src {
		if v == nil {
			continue
		}
		cp := *v
		out[k] = &cp
	}
	return out
}

func collectWorkspaceFiles(rootURI string, files map[string]*fileState) []workspaceFile {
	overlayByPath := make(map[string]workspaceFile, len(files))
	nonDiskOverlays := make([]workspaceFile, 0)
	seenURIs := make(map[string]bool, len(files))

	for uri, st := range files {
		if st == nil {
			continue
		}
		if path, ok := uriToPath(uri); ok {
			if absPath, err := filepath.Abs(path); err == nil {
				clean := filepath.Clean(absPath)
				overlayByPath[clean] = workspaceFile{
					uri:     uri,
					path:    clean,
					content: st.content,
				}
				continue
			}
		}
		nonDiskOverlays = append(nonDiskOverlays, workspaceFile{
			uri:     uri,
			content: st.content,
		})
	}

	var result []workspaceFile
	seenPaths := make(map[string]bool)

	if rootDir, ok := uriToPath(rootURI); ok {
		if absRoot, err := filepath.Abs(rootDir); err == nil {
			absRoot = filepath.Clean(absRoot)
			if info, err := os.Stat(absRoot); err == nil && info.IsDir() {
				_ = filepath.WalkDir(absRoot, func(path string, entry fs.DirEntry, walkErr error) error {
					if walkErr != nil || entry == nil {
						return nil
					}
					if entry.IsDir() {
						if skipWorkspaceDirs[entry.Name()] {
							return filepath.SkipDir
						}
						return nil
					}
					if !strings.HasSuffix(entry.Name(), ".arb") {
						return nil
					}
					if len(seenPaths) >= maxWorkspaceFiles {
						return filepath.SkipAll
					}
					absPath, err := filepath.Abs(path)
					if err != nil {
						return nil
					}
					clean := filepath.Clean(absPath)
					if seenPaths[clean] {
						return nil
					}
					seenPaths[clean] = true
					if ov, ok := overlayByPath[clean]; ok {
						result = append(result, ov)
						seenURIs[ov.uri] = true
						return nil
					}
					data, err := os.ReadFile(clean)
					if err != nil {
						return nil
					}
					u := pathToFileURI(clean)
					result = append(result, workspaceFile{
						uri:     u,
						path:    clean,
						content: string(data),
					})
					seenURIs[u] = true
					return nil
				})
			}
		}
	}

	for clean, ov := range overlayByPath {
		if seenPaths[clean] || seenURIs[ov.uri] {
			continue
		}
		seenPaths[clean] = true
		seenURIs[ov.uri] = true
		result = append(result, ov)
	}
	for _, ov := range nonDiskOverlays {
		if seenURIs[ov.uri] {
			continue
		}
		seenURIs[ov.uri] = true
		result = append(result, ov)
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].uri < result[j].uri
	})
	return result
}

func declKindFromNodeType(nodeType string) (string, bool) {
	switch nodeType {
	case "rule_declaration":
		return "rule", true
	case "segment_declaration":
		return "segment", true
	case "flag_declaration":
		return "flag", true
	case "strategy_declaration":
		return "strategy", true
	case "const_declaration":
		return "const", true
	case "outcome_declaration":
		return "outcome", true
	case "fact_declaration":
		return "fact", true
	case "worker_declaration":
		return "worker", true
	case "arbiter_declaration":
		return "arbiter", true
	case "expert_rule_declaration":
		return "expert", true
	case "template_declaration":
		return "template", true
	case "table_declaration":
		return "table", true
	default:
		return "", false
	}
}

func extractFileDeclarations(uri, content string) []workspaceSymbolDecl {
	tree, lang, src := parseSourceTolerant(content)
	if tree == nil {
		return nil
	}
	defer tree.Release()

	root := tree.RootNode()
	if root == nil {
		return nil
	}

	var decls []workspaceSymbolDecl
	var visit func(n *gotreesitter.Node)
	visit = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		typ := n.Type(lang)
		if kind, ok := declKindFromNodeType(typ); ok {
			nameNode := n.ChildByFieldName("name", lang)
			if nameNode != nil {
				name := string(src[nameNode.StartByte():nameNode.EndByte()])
				if name != "" {
					decls = append(decls, workspaceSymbolDecl{
						name:     name,
						kind:     kind,
						uri:      uri,
						declSpan: spanForCSTNode(n),
						nameSpan: spanForCSTNode(nameNode),
					})
				}
			}
			return
		}
		if typ == "source_file" || typ == "ERROR" {
			for i := 0; i < int(n.NamedChildCount()); i++ {
				visit(n.NamedChild(i))
			}
		}
	}
	visit(root)
	return decls
}

// --- workspace/symbol ---

func (s *server) handleWorkspaceSymbol(msg rpcMessage) rpcMessage {
	var params struct {
		Query string `json:"query"`
	}
	_ = json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	files := snapshotFiles(s.files)
	rootURI := s.rootURI
	s.mu.Unlock()

	symbols := computeWorkspaceSymbols(params.Query, rootURI, files)
	return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: symbols}
}

func computeWorkspaceSymbols(query, rootURI string, files map[string]*fileState) []map[string]any {
	wsFiles := collectWorkspaceFiles(rootURI, files)
	lowerQuery := strings.ToLower(strings.TrimSpace(query))

	var decls []workspaceSymbolDecl
	for _, wf := range wsFiles {
		for _, d := range extractFileDeclarations(wf.uri, wf.content) {
			if lowerQuery != "" && !strings.Contains(strings.ToLower(d.name), lowerQuery) {
				continue
			}
			decls = append(decls, d)
		}
	}

	sort.Slice(decls, func(i, j int) bool {
		if decls[i].name != decls[j].name {
			return decls[i].name < decls[j].name
		}
		if decls[i].uri != decls[j].uri {
			return decls[i].uri < decls[j].uri
		}
		if decls[i].nameSpan.StartRow != decls[j].nameSpan.StartRow {
			return decls[i].nameSpan.StartRow < decls[j].nameSpan.StartRow
		}
		return decls[i].nameSpan.StartCol < decls[j].nameSpan.StartCol
	})

	out := make([]map[string]any, 0, len(decls))
	for _, d := range decls {
		out = append(out, map[string]any{
			"name": d.name,
			"kind": symbolKind(d.kind),
			"location": map[string]any{
				"uri":   d.uri,
				"range": spanToLSPRange(d.nameSpan),
			},
		})
	}
	return out
}

// --- Module resolution helpers ---

func findManifestDir(path string) (string, bool) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	dir := filepath.Dir(absPath)
	for {
		if _, err := os.Stat(filepath.Join(dir, "arbiter.toml")); err == nil {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func effectiveModuleRoot(docPath, rootURI string) string {
	if dir, ok := findManifestDir(docPath); ok {
		return dir
	}
	if rootURI != "" {
		if rootDir, ok := uriToPath(rootURI); ok {
			if absRoot, err := filepath.Abs(rootDir); err == nil {
				absRoot = filepath.Clean(absRoot)
				if absDoc, err := filepath.Abs(docPath); err == nil {
					rel, relErr := filepath.Rel(absRoot, filepath.Clean(absDoc))
					if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
						return absRoot
					}
				}
			}
		}
	}
	return filepath.Dir(docPath)
}

func effectiveWorkspaceRootURI(docURI, rootURI string) string {
	if rootURI != "" {
		return rootURI
	}
	if docPath, ok := uriToPath(docURI); ok {
		return pathToFileURI(effectiveModuleRoot(docPath, ""))
	}
	return ""
}

func readFileWithOverlay(path string, overlay map[string]string) (string, bool) {
	clean := filepath.Clean(path)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	if content, ok := overlay[clean]; ok {
		return content, true
	}
	b, err := os.ReadFile(clean)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func uriForResolvedPath(resolvedPath string, files map[string]*fileState) string {
	clean := filepath.Clean(resolvedPath)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = filepath.Clean(abs)
	}
	for uri := range files {
		if p, ok := uriToPath(uri); ok && samePath(p, clean) {
			return uri
		}
	}
	return pathToFileURI(clean)
}

func isValidIdentifier(text string) bool {
	if text == "" {
		return false
	}
	for i := 0; i < len(text); i++ {
		b := text[i]
		isLetter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
		isDigit := b >= '0' && b <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func strictQualifiedNameAtPosition(content string, line, char int) (string, bool) {
	word, ok := qualifiedNameAtPosition(content, line, char)
	if !ok {
		return "", false
	}
	parts := strings.SplitN(word, ".", 2)
	if !isValidIdentifier(parts[0]) || !isValidIdentifier(parts[1]) {
		return "", false
	}
	return word, true
}

// --- Cross-module Definition ---

func computeDefinition(uri, content string, line, char int, rootURI string, files map[string]*fileState) map[string]any {
	if qualified, ok := strictQualifiedNameAtPosition(content, line, char); ok {
		if loc := resolveQualifiedDefinition(uri, content, qualified, rootURI, files); loc != nil {
			return loc
		}
	}

	word := wordAtPosition(content, line, char)
	if word == "" {
		return nil
	}

	span := findDefinition([]byte(content), word)
	if span == nil {
		span = findTextDefinitionSpan(content, word)
	}
	if span == nil {
		for _, d := range extractFileDeclarations(uri, content) {
			if d.name == word {
				s := d.nameSpan
				span = &s
				break
			}
		}
	}
	if span == nil {
		return nil
	}
	return map[string]any{
		"uri":   uri,
		"range": spanToLSPRange(*span),
	}
}

func resolveQualifiedDefinition(uri, content, qualified, rootURI string, files map[string]*fileState) map[string]any {
	docPath, ok := uriToPath(uri)
	if !ok {
		return nil
	}
	parts := strings.SplitN(qualified, ".", 2)
	qualifier, target := parts[0], parts[1]

	overlay := snapshotOverlays(files)
	resolver := overlayModuleResolver{
		root:     effectiveModuleRoot(docPath, rootURI),
		overlays: overlay,
	}
	imports := extractImportSites(docPath, content, resolver)
	for _, site := range imports {
		if site.Alias != qualifier || site.ResolveErr != nil || site.ResolvedPath == "" {
			continue
		}
		targetContent, found := readFileWithOverlay(site.ResolvedPath, overlay)
		if !found {
			return nil
		}
		targetURI := uriForResolvedPath(site.ResolvedPath, files)
		for _, d := range extractFileDeclarations(targetURI, targetContent) {
			if d.name == target {
				return map[string]any{
					"uri":   targetURI,
					"range": spanToLSPRange(d.nameSpan),
				}
			}
		}
		return nil
	}
	return nil
}

// --- Cross-module References ---

type resolvedSymbolTarget struct {
	uri     string
	path    string
	content string
	name    string
	cross   bool
}

func resolveSymbolTargetAtPosition(uri, content string, line, char int, rootURI string, files map[string]*fileState) *resolvedSymbolTarget {
	overlay := snapshotOverlays(files)

	if qualified, ok := strictQualifiedNameAtPosition(content, line, char); ok {
		docPath, isFile := uriToPath(uri)
		if isFile {
			parts := strings.SplitN(qualified, ".", 2)
			qualifier, target := parts[0], parts[1]
			resolver := overlayModuleResolver{
				root:     effectiveModuleRoot(docPath, rootURI),
				overlays: overlay,
			}
			for _, site := range extractImportSites(docPath, content, resolver) {
				if site.Alias != qualifier || site.ResolveErr != nil || site.ResolvedPath == "" {
					continue
				}
				targetContent, found := readFileWithOverlay(site.ResolvedPath, overlay)
				if !found {
					return nil
				}
				targetPath := filepath.Clean(site.ResolvedPath)
				targetURI := uriForResolvedPath(targetPath, files)
				for _, d := range extractFileDeclarations(targetURI, targetContent) {
					if d.name == target {
						return &resolvedSymbolTarget{
							uri:     targetURI,
							path:    targetPath,
							content: targetContent,
							name:    target,
							cross:   true,
						}
					}
				}
			}
		}
		return nil
	}

	word := wordAtPosition(content, line, char)
	if word == "" {
		return nil
	}
	if docPath, isFile := uriToPath(uri); isFile {
		for _, d := range extractFileDeclarations(uri, content) {
			if d.name == word {
				cleanPath := filepath.Clean(docPath)
				if abs, err := filepath.Abs(cleanPath); err == nil {
					cleanPath = filepath.Clean(abs)
				}
				return &resolvedSymbolTarget{
					uri:     uri,
					path:    cleanPath,
					content: content,
					name:    word,
					cross:   true,
				}
			}
		}
	}
	return nil
}

func computeReferences(uri, content string, line, char int, rootURI string, files map[string]*fileState) []map[string]any {
	target := resolveSymbolTargetAtPosition(uri, content, line, char, rootURI, files)
	if target != nil && target.cross {
		locs := collectWorkspaceSymbolLocations(target, rootURI, files)
		if len(locs) > 0 {
			return locs
		}
	}

	word := wordAtPosition(content, line, char)
	if word == "" {
		return []map[string]any{}
	}
	refs := findReferences([]byte(content), word)
	locations := make([]map[string]any, 0, len(refs))
	for _, ref := range refs {
		locations = append(locations, map[string]any{
			"uri":   uri,
			"range": spanToLSPRange(ref),
		})
	}
	return locations
}

func collectWorkspaceSymbolLocations(target *resolvedSymbolTarget, rootURI string, files map[string]*fileState) []map[string]any {
	spansByURI := collectWorkspaceSymbolSpans(target, rootURI, files)
	uris := make([]string, 0, len(spansByURI))
	for u := range spansByURI {
		uris = append(uris, u)
	}
	sort.Strings(uris)

	var locations []map[string]any
	for _, u := range uris {
		for _, sp := range spansByURI[u] {
			locations = append(locations, map[string]any{
				"uri":   u,
				"range": spanToLSPRange(sp),
			})
		}
	}
	return locations
}

func collectWorkspaceSymbolSpans(target *resolvedSymbolTarget, rootURI string, files map[string]*fileState) map[string][]ir.Span {
	out := make(map[string][]ir.Span)

	if localSpans := findDefiningFileSpans(target.content, target.name); len(localSpans) > 0 {
		out[target.uri] = dedupeAndSortSpans(localSpans)
	}

	wsRoot := effectiveWorkspaceRootURI(target.uri, rootURI)
	wsFiles := collectWorkspaceFiles(wsRoot, files)
	overlay := snapshotOverlays(files)

	for _, wf := range wsFiles {
		if wf.path == "" || samePath(wf.path, target.path) {
			continue
		}
		resolver := overlayModuleResolver{
			root:     effectiveModuleRoot(wf.path, wsRoot),
			overlays: overlay,
		}
		imports := extractImportSites(wf.path, wf.content, resolver)
		var aliases []string
		for _, site := range imports {
			if site.ResolveErr == nil && site.ResolvedPath != "" && samePath(site.ResolvedPath, target.path) {
				aliases = append(aliases, site.Alias)
			}
		}
		if len(aliases) == 0 {
			continue
		}
		var spans []ir.Span
		for _, alias := range aliases {
			spans = append(spans, findQualifiedReferenceSpans(wf.content, alias, target.name)...)
		}
		if len(spans) > 0 {
			out[wf.uri] = dedupeAndSortSpans(spans)
		}
	}

	return out
}

// --- Cross-module Rename ---

func computeRename(uri, content string, line, char int, newName, rootURI string, files map[string]*fileState) map[string]any {
	if !isValidIdentifier(newName) {
		return nil
	}

	target := resolveSymbolTargetAtPosition(uri, content, line, char, rootURI, files)
	if target != nil && target.cross {
		spansByURI := collectWorkspaceSymbolSpans(target, rootURI, files)
		if len(spansByURI) > 0 {
			changes := make(map[string][]map[string]any, len(spansByURI))
			for u, spans := range spansByURI {
				edits := make([]map[string]any, 0, len(spans))
				for _, sp := range spans {
					edits = append(edits, map[string]any{
						"range":   spanToLSPRange(sp),
						"newText": newName,
					})
				}
				changes[u] = edits
			}
			return map[string]any{"changes": changes}
		}
	}

	// Single-file fallback rename.
	word := wordAtPosition(content, line, char)
	if word == "" {
		return nil
	}
	edits := textBoundaryEdits(content, word, newName)
	if len(edits) == 0 {
		return nil
	}
	return map[string]any{
		"changes": map[string]any{
			uri: edits,
		},
	}
}

func textBoundaryEdits(content, word, newName string) []map[string]any {
	lines := strings.Split(content, "\n")
	var edits []map[string]any
	for lineIdx, l := range lines {
		start := 0
		for {
			idx := strings.Index(l[start:], word)
			if idx < 0 {
				break
			}
			pos := start + idx
			if pos > 0 && isIdentChar(l[pos-1]) {
				start = pos + len(word)
				continue
			}
			end := pos + len(word)
			if end < len(l) && isIdentChar(l[end]) {
				start = end
				continue
			}
			edits = append(edits, map[string]any{
				"range": map[string]any{
					"start": map[string]any{"line": lineIdx, "character": pos},
					"end":   map[string]any{"line": lineIdx, "character": end},
				},
				"newText": newName,
			})
			start = end
		}
	}
	return edits
}

// --- CST reference span finders ---

func findQualifiedReferenceSpans(content, alias, target string) []ir.Span {
	tree, lang, src := parseSourceTolerant(content)
	if tree == nil {
		return scanQualifiedReferenceSpans(content, alias, target)
	}
	defer tree.Release()

	root := tree.RootNode()
	if root == nil {
		return nil
	}

	var spans []ir.Span
	var visit func(n *gotreesitter.Node)
	visit = func(n *gotreesitter.Node) {
		if n == nil {
			return
		}
		switch n.Type(lang) {
		case "qualified_name":
			if n.NamedChildCount() == 2 {
				c0 := n.NamedChild(0)
				c1 := n.NamedChild(1)
				if c0 != nil && c1 != nil &&
					string(src[c0.StartByte():c0.EndByte()]) == alias &&
					string(src[c1.StartByte():c1.EndByte()]) == target {
					spans = append(spans, spanForCSTNode(c1))
				}
			}
			return
		case "member_expr":
			obj := n.ChildByFieldName("object", lang)
			field := n.ChildByFieldName("field", lang)
			if obj != nil && field != nil && obj.Type(lang) == "identifier" &&
				string(src[obj.StartByte():obj.EndByte()]) == alias &&
				string(src[field.StartByte():field.EndByte()]) == target {
				spans = append(spans, spanForCSTNode(field))
			}
			return
		}
		for i := 0; i < int(n.NamedChildCount()); i++ {
			visit(n.NamedChild(i))
		}
	}
	visit(root)

	if root.HasError() {
		spans = append(spans, scanQualifiedReferenceSpans(content, alias, target)...)
	}
	return dedupeAndSortSpans(spans)
}

func findDefiningFileSpans(content, target string) []ir.Span {
	tree, lang, src := parseSourceTolerant(content)
	if tree == nil {
		return scanBareIdentifierSpans(content, target)
	}
	defer tree.Release()

	root := tree.RootNode()
	if root == nil {
		return nil
	}

	var spans []ir.Span
	var visit func(n *gotreesitter.Node, parentType, fieldInParent string)
	visit = func(n *gotreesitter.Node, parentType, fieldInParent string) {
		if n == nil {
			return
		}
		typ := n.Type(lang)

		if _, isDecl := declKindFromNodeType(typ); isDecl {
			if nameNode := n.ChildByFieldName("name", lang); nameNode != nil {
				if string(src[nameNode.StartByte():nameNode.EndByte()]) == target {
					spans = append(spans, spanForCSTNode(nameNode))
				}
			}
			if typ == "strategy_declaration" {
				if retNode := n.ChildByFieldName("returns", lang); retNode != nil {
					if string(src[retNode.StartByte():retNode.EndByte()]) == target {
						spans = append(spans, spanForCSTNode(retNode))
					}
				}
			}
			for i := 0; i < int(n.ChildCount()); i++ {
				child := n.Child(i)
				if child == nil || !child.IsNamed() {
					continue
				}
				if child.Type(lang) == "identifier" {
					// Skip declaration's own name/returns identifiers already handled above.
					if nameNode := n.ChildByFieldName("name", lang); nameNode != nil && child.StartByte() == nameNode.StartByte() {
						continue
					}
					if typ == "strategy_declaration" {
						if retNode := n.ChildByFieldName("returns", lang); retNode != nil && child.StartByte() == retNode.StartByte() {
							continue
						}
					}
				}
				visit(child, typ, n.FieldNameForChild(i, lang))
			}
			return
		}

		switch typ {
		case "comment", "string_literal", "import_declaration":
			return
		case "qualified_name":
			if n.NamedChildCount() == 1 {
				c0 := n.NamedChild(0)
				if c0 != nil && string(src[c0.StartByte():c0.EndByte()]) == target {
					spans = append(spans, spanForCSTNode(c0))
				}
			}
			return
		case "member_expr":
			if obj := n.ChildByFieldName("object", lang); obj != nil {
				visit(obj, typ, "object")
			}
			return
		case "identifier":
			if string(src[n.StartByte():n.EndByte()]) != target {
				return
			}
			switch parentType {
			case "let_binding", "input_field", "schema_field_declaration", "field_declaration", "table_column_header":
				if fieldInParent == "name" {
					return
				}
			case "param_assignment", "flag_metadata":
				if fieldInParent == "key" {
					return
				}
			case "quantifier_expr", "aggregate_expr":
				if fieldInParent == "var" {
					return
				}
			case "join_binding":
				if fieldInParent == "alias" {
					return
				}
			}
			spans = append(spans, spanForCSTNode(n))
			return
		}

		for i := 0; i < int(n.ChildCount()); i++ {
			child := n.Child(i)
			if child == nil || !child.IsNamed() {
				continue
			}
			visit(child, typ, n.FieldNameForChild(i, lang))
		}
	}
	visit(root, "", "")

	if root.HasError() {
		spans = append(spans, scanBareIdentifierSpans(content, target)...)
	}
	return dedupeAndSortSpans(spans)
}

func scanQualifiedReferenceSpans(content, alias, target string) []ir.Span {
	needle := alias + "." + target
	lines := strings.Split(content, "\n")
	var spans []ir.Span
	for lineIdx, line := range lines {
		code, _ := splitLineComment(line)
		start := 0
		for {
			idx := strings.Index(code[start:], needle)
			if idx < 0 {
				break
			}
			pos := start + idx
			if pos > 0 && (isIdentChar(code[pos-1]) || code[pos-1] == '.') {
				start = pos + len(needle)
				continue
			}
			end := pos + len(needle)
			if end < len(code) && isIdentChar(code[end]) {
				start = end
				continue
			}
			targetStart := pos + len(alias) + 1
			spans = append(spans, ir.Span{
				StartRow: uint32(lineIdx),
				StartCol: uint32(targetStart),
				EndRow:   uint32(lineIdx),
				EndCol:   uint32(end),
			})
			start = end
		}
	}
	return spans
}

func scanBareIdentifierSpans(content, target string) []ir.Span {
	lines := strings.Split(content, "\n")
	var spans []ir.Span
	for lineIdx, line := range lines {
		code, _ := splitLineComment(line)
		start := 0
		for {
			idx := strings.Index(code[start:], target)
			if idx < 0 {
				break
			}
			pos := start + idx
			if pos > 0 && (isIdentChar(code[pos-1]) || code[pos-1] == '.') {
				start = pos + len(target)
				continue
			}
			end := pos + len(target)
			if end < len(code) && isIdentChar(code[end]) {
				start = end
				continue
			}
			spans = append(spans, ir.Span{
				StartRow: uint32(lineIdx),
				StartCol: uint32(pos),
				EndRow:   uint32(lineIdx),
				EndCol:   uint32(end),
			})
			start = end
		}
	}
	return spans
}

func dedupeAndSortSpans(spans []ir.Span) []ir.Span {
	if len(spans) == 0 {
		return nil
	}
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].StartRow != spans[j].StartRow {
			return spans[i].StartRow < spans[j].StartRow
		}
		if spans[i].StartCol != spans[j].StartCol {
			return spans[i].StartCol < spans[j].StartCol
		}
		if spans[i].EndRow != spans[j].EndRow {
			return spans[i].EndRow < spans[j].EndRow
		}
		return spans[i].EndCol < spans[j].EndCol
	})
	out := spans[:0]
	for _, sp := range spans {
		if len(out) > 0 {
			prev := out[len(out)-1]
			if prev.StartRow == sp.StartRow && prev.StartCol == sp.StartCol && prev.EndRow == sp.EndRow && prev.EndCol == sp.EndCol {
				continue
			}
		}
		out = append(out, sp)
	}
	return out
}

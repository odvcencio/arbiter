package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	arbiter "m31labs.dev/arbiter"
	"m31labs.dev/arbiter/gostruct"
	"m31labs.dev/arbiter/ir"
	"m31labs.dev/arbiter/protoschema"
)

func (s *server) handleInlayHint(msg rpcMessage) rpcMessage {
	var params struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
		Range lspRange `json:"range"`
	}
	_ = json.Unmarshal(msg.Params, &params)

	s.mu.Lock()
	files := snapshotFiles(s.files)
	current := files[params.TextDocument.URI]
	s.mu.Unlock()

	content := ""
	if current != nil {
		content = current.content
	} else if path, ok := uriToPath(params.TextDocument.URI); ok {
		if b, err := os.ReadFile(path); err == nil {
			content = string(b)
		}
	}
	if content == "" {
		return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: []any{}}
	}

	hints := computeInlayHints(params.TextDocument.URI, content, files, params.Range)
	return rpcMessage{JSONRPC: "2.0", ID: msg.ID, Result: hints}
}

func computeInlayHints(uri, content string, files map[string]*fileState, reqRange lspRange) []map[string]any {
	parsed, err := arbiter.ParseSource([]byte(content))
	if err != nil {
		return []map[string]any{}
	}
	program, err := ir.Lower(parsed.Root, parsed.Source, parsed.Lang)
	if err != nil || program == nil {
		return []map[string]any{}
	}

	localConsts := resolveFoldedConstLabels(program)
	importedConsts := make(map[string]string)
	importAliases := make(map[string]bool)

	overlay := snapshotOverlays(files)
	var inputSchema *ir.InputSchema

	if docPath, isFile := uriToPath(uri); isFile {
		baseDir := filepath.Dir(docPath)
		if program.InputRef != nil {
			inputSchema = resolveExternalInputSchema(program.InputRef, baseDir, overlay)
		}

		if len(program.Imports) > 0 {
			resolver := overlayModuleResolver{
				root:     projectRoot(docPath),
				overlays: overlay,
			}
			for _, site := range extractImportSites(docPath, content, resolver) {
				if site.Alias != "" {
					importAliases[site.Alias] = true
				}
				if site.ResolveErr != nil || site.ResolvedPath == "" {
					continue
				}
				modContent, ok := readFileWithOverlay(site.ResolvedPath, overlay)
				if !ok {
					continue
				}
				modParsed, modErr := arbiter.ParseSource([]byte(modContent))
				if modErr != nil {
					continue
				}
				modProg, modErr := ir.Lower(modParsed.Root, modParsed.Source, modParsed.Lang)
				if modErr != nil || modProg == nil {
					continue
				}
				for name, label := range resolveFoldedConstLabels(modProg) {
					importedConsts[site.Alias+"."+name] = label
				}
				if inputSchema == nil && modProg.InputRef != nil {
					inputSchema = resolveExternalInputSchema(modProg.InputRef, filepath.Dir(site.ResolvedPath), overlay)
				}
			}
		}
	}

	tableCols := make(map[string]map[string]bool, len(program.Tables))
	for _, tbl := range program.Tables {
		cols := make(map[string]bool, len(tbl.Columns))
		for _, col := range tbl.Columns {
			cols[col.Name] = true
		}
		tableCols[tbl.Name] = cols
	}

	var hints []map[string]any
	seen := make(map[lspPosition]bool)

	addHint := func(row, col uint32, label string, kind int) {
		pos := lspPosition{Line: int(row), Character: int(col)}
		if !positionInRange(pos, reqRange) {
			return
		}
		if seen[pos] {
			return
		}
		seen[pos] = true
		hints = append(hints, map[string]any{
			"position": map[string]any{
				"line":      pos.Line,
				"character": pos.Character,
			},
			"label":       label,
			"kind":        kind,
			"paddingLeft": true,
		})
	}

	var walkExpr func(id ir.ExprID, scope map[string]bool, depth int)
	walkExpr = func(id ir.ExprID, scope map[string]bool, depth int) {
		if depth > 64 {
			return
		}
		expr := program.Expr(id)
		if expr == nil {
			return
		}

		switch expr.Kind {
		case ir.ExprConstRef:
			if val, ok := localConsts[expr.Name]; ok && expr.Span.EndByte > expr.Span.StartByte {
				addHint(expr.Span.EndRow, expr.Span.EndCol, "= "+val, 2)
			}
		case ir.ExprVarRef:
			if expr.Span.EndByte <= expr.Span.StartByte {
				return
			}
			if val, ok := importedConsts[expr.Path]; ok {
				addHint(expr.Span.EndRow, expr.Span.EndCol, "= "+val, 2)
				return
			}
			if inputSchema != nil && expr.Path != "" {
				parts := strings.Split(expr.Path, ".")
				rootName := parts[0]
				if !scope[rootName] && !importAliases[rootName] &&
					rootName != "facts" && rootName != "current_round" && rootName != "__now" {
					if typ := resolveInputHintType(inputSchema, expr.Path); typ != "" {
						addHint(expr.Span.EndRow, expr.Span.EndCol, ": "+typ, 1)
					}
				}
			}
		case ir.ExprBinary:
			walkExpr(expr.Left, scope, depth+1)
			walkExpr(expr.Right, scope, depth+1)
		case ir.ExprUnary:
			walkExpr(expr.Operand, scope, depth+1)
		case ir.ExprBetween:
			walkExpr(expr.Value, scope, depth+1)
			walkExpr(expr.Low, scope, depth+1)
			walkExpr(expr.High, scope, depth+1)
		case ir.ExprListLit:
			for _, elem := range expr.Elems {
				walkExpr(elem, scope, depth+1)
			}
		case ir.ExprBuiltinCall:
			for _, arg := range expr.Args {
				walkExpr(arg, scope, depth+1)
			}
		case ir.ExprQuantifier:
			walkExpr(expr.Collection, scope, depth+1)
			inner := cloneScopeMap(scope)
			if expr.VarName != "" {
				inner[expr.VarName] = true
			}
			walkExpr(expr.Body, inner, depth+1)
		case ir.ExprAggregate:
			walkExpr(expr.Collection, scope, depth+1)
			inner := cloneScopeMap(scope)
			if expr.VarName != "" {
				inner[expr.VarName] = true
			}
			if expr.HasValueExpr {
				walkExpr(expr.ValueExpr, inner, depth+1)
			}
		case ir.ExprLookup:
			if expr.Where != 0 {
				inner := cloneScopeMap(scope)
				for col := range tableCols[expr.TableName] {
					inner[col] = true
				}
				walkExpr(expr.Where, inner, depth+1)
			}
			for _, val := range expr.ElseVals {
				walkExpr(val, scope, depth+1)
			}
		}
	}

	emptyScope := map[string]bool{}
	for _, c := range program.Consts {
		walkExpr(c.Value, emptyScope, 0)
	}
	for _, seg := range program.Segments {
		walkExpr(seg.Condition, emptyScope, 0)
	}
	for _, tpl := range program.Templates {
		scope := make(map[string]bool, len(tpl.Params))
		for _, p := range tpl.Params {
			scope[p] = true
		}
		walkExpr(tpl.Body, scope, 0)
	}
	for _, r := range program.Rules {
		scope := make(map[string]bool, len(r.Lets))
		for _, lb := range r.Lets {
			walkExpr(lb.Value, scope, 0)
			scope[lb.Name] = true
		}
		if r.HasCondition {
			walkExpr(r.Condition, scope, 0)
		}
		actionScope := cloneScopeMap(scope)
		for _, lb := range r.Action.Lets {
			walkExpr(lb.Value, actionScope, 0)
			actionScope[lb.Name] = true
		}
		for _, p := range r.Action.Params {
			walkExpr(p.Value, actionScope, 0)
		}
		if r.Fallback != nil {
			fbScope := cloneScopeMap(scope)
			for _, lb := range r.Fallback.Lets {
				walkExpr(lb.Value, fbScope, 0)
				fbScope[lb.Name] = true
			}
			for _, p := range r.Fallback.Params {
				walkExpr(p.Value, fbScope, 0)
			}
		}
	}
	for _, s := range program.Strategies {
		for _, cand := range s.Candidates {
			scope := make(map[string]bool, len(cand.Lets))
			for _, lb := range cand.Lets {
				walkExpr(lb.Value, scope, 0)
				scope[lb.Name] = true
			}
			if cand.HasCondition {
				walkExpr(cand.Condition, scope, 0)
			}
			for _, p := range cand.Params {
				walkExpr(p.Value, scope, 0)
			}
		}
	}
	for _, f := range program.Flags {
		for _, fr := range f.Rules {
			if fr.HasCondition {
				walkExpr(fr.Condition, emptyScope, 0)
			}
		}
		for _, d := range f.Defaults {
			walkExpr(d.Value, emptyScope, 0)
		}
		for _, v := range f.Variants {
			for _, p := range v.Params {
				walkExpr(p.Value, emptyScope, 0)
			}
		}
	}
	for _, er := range program.Expert {
		scope := make(map[string]bool, len(er.Lets))
		for _, lb := range er.Lets {
			walkExpr(lb.Value, scope, 0)
			scope[lb.Name] = true
		}
		if er.HasCondition {
			walkExpr(er.Condition, scope, 0)
		}
		for _, p := range er.Params {
			walkExpr(p.Value, scope, 0)
		}
		for _, p := range er.SetParams {
			walkExpr(p.Value, scope, 0)
		}
	}
	for _, a := range program.Arbiters {
		for _, cl := range a.Clauses {
			if cl.HasFilter {
				walkExpr(cl.Filter, emptyScope, 0)
			}
		}
	}

	sort.Slice(hints, func(i, j int) bool {
		pi := hints[i]["position"].(map[string]any)
		pj := hints[j]["position"].(map[string]any)
		li, lj := pi["line"].(int), pj["line"].(int)
		if li != lj {
			return li < lj
		}
		return pi["character"].(int) < pj["character"].(int)
	})
	if hints == nil {
		return []map[string]any{}
	}
	return hints
}

func resolveFoldedConstLabels(program *ir.Program) map[string]string {
	if program == nil || len(program.Consts) == 0 {
		return nil
	}
	tmp := &ir.Program{
		Consts: append([]ir.Const(nil), program.Consts...),
		Exprs:  append([]ir.Expr(nil), program.Exprs...),
	}
	tmp.RebuildIndexes()
	ir.FoldConstants(tmp)

	out := make(map[string]string, len(tmp.Consts))
	for _, c := range tmp.Consts {
		if !isLiteralConstExpr(tmp, c.Value, 0) {
			continue
		}
		rendered := strings.TrimSpace(ir.RenderExpr(tmp, c.Value))
		if rendered == "" {
			continue
		}
		out[c.Name] = rendered
	}
	return out
}

func isLiteralConstExpr(prog *ir.Program, id ir.ExprID, depth int) bool {
	if depth > 16 {
		return false
	}
	expr := prog.Expr(id)
	if expr == nil {
		return false
	}
	switch expr.Kind {
	case ir.ExprStringLit, ir.ExprNumberLit, ir.ExprQuantityLit, ir.ExprDecimalLit,
		ir.ExprTimestampLit, ir.ExprBoolLit, ir.ExprNullLit:
		return true
	case ir.ExprListLit:
		for _, elem := range expr.Elems {
			if !isLiteralConstExpr(prog, elem, depth+1) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func resolveExternalInputSchema(ref *ir.InputRef, baseDir string, overlay map[string]string) *ir.InputSchema {
	if ref == nil || strings.TrimSpace(ref.Path) == "" || strings.TrimSpace(ref.Message) == "" {
		return nil
	}
	if strings.TrimSpace(baseDir) == "" || filepath.IsAbs(ref.Path) {
		return nil
	}
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return nil
	}
	absBase = filepath.Clean(absBase)
	absTarget := filepath.Clean(filepath.Join(absBase, ref.Path))
	rel, err := filepath.Rel(absBase, absTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}

	switch ref.Kind {
	case "go":
		if content, ok := overlay[absTarget]; ok {
			schema, err := gostruct.FromGoSource([]byte(content), ref.Message)
			if err != nil {
				return nil
			}
			return schema
		}
		schema, err := gostruct.FromStructFile(absTarget, ref.Message)
		if err != nil {
			return nil
		}
		return schema
	case "proto":
		if strings.HasSuffix(ref.Path, ".proto") {
			if content, ok := overlay[absTarget]; ok {
				schema, err := protoschema.FromProtoSource([]byte(content), ref.Message)
				if err != nil {
					return nil
				}
				return schema
			}
			schema, err := protoschema.FromProtoFile(absTarget, ref.Message)
			if err != nil {
				return nil
			}
			return schema
		}
		var data []byte
		if content, ok := overlay[absTarget]; ok {
			data = []byte(content)
		} else {
			data, err = os.ReadFile(absTarget)
			if err != nil {
				return nil
			}
		}
		schema, err := protoschema.FromFileDescriptorSet(data, ref.Message)
		if err != nil {
			return nil
		}
		return schema
	default:
		return nil
	}
}

func resolveInputHintType(schema *ir.InputSchema, path string) string {
	if typ := lookupSchemaFieldType(schema, path); typ != "" {
		return typ
	}
	if strings.HasPrefix(path, "input.") {
		return lookupSchemaFieldType(schema, strings.TrimPrefix(path, "input."))
	}
	return ""
}

func lookupSchemaFieldType(schema *ir.InputSchema, path string) string {
	if schema == nil || path == "" {
		return ""
	}
	parts := strings.Split(path, ".")
	var current *ir.SchemaField
	for i := range schema.Fields {
		if schema.Fields[i].Name == parts[0] {
			current = &schema.Fields[i]
			break
		}
	}
	if current == nil {
		return ""
	}
	for _, part := range parts[1:] {
		if current.Type.Open || len(current.Children) == 0 {
			return ""
		}
		var next *ir.SchemaField
		for i := range current.Children {
			if current.Children[i].Name == part {
				next = &current.Children[i]
				break
			}
		}
		if next == nil {
			return ""
		}
		current = next
	}
	return formatSchemaFieldType(current.Type)
}

func formatSchemaFieldType(ft ir.FieldType) string {
	if ft.Base == "" {
		return ""
	}
	if ft.Base == "list" && ft.Element != nil {
		elem := formatSchemaFieldType(*ft.Element)
		if elem == "" {
			return ""
		}
		base := "list<" + elem + ">"
		if ft.Dimension != "" {
			base += "<" + ft.Dimension + ">"
		}
		return base
	}
	if ft.Dimension != "" {
		return ft.Base + "<" + ft.Dimension + ">"
	}
	return ft.Base
}

func cloneScopeMap(src map[string]bool) map[string]bool {
	out := make(map[string]bool, len(src)+1)
	for k, v := range src {
		out[k] = v
	}
	return out
}

func positionInRange(pos lspPosition, r lspRange) bool {
	if pos.Line < r.Start.Line || (pos.Line == r.Start.Line && pos.Character < r.Start.Character) {
		return false
	}
	if pos.Line > r.End.Line || (pos.Line == r.End.Line && pos.Character > r.End.Character) {
		return false
	}
	return true
}

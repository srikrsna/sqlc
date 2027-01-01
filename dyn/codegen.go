package dyn

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/sqlc-dev/plugin-sdk-go/plugin"
)

// PublicImportPath is the user-facing package imported for exported type aliases.
// RuntimeImportPath is the generated-code-only runtime package imported for SQL
// assembly helpers, operator handles, and constructors.
const (
	PublicImportPath  = "github.com/srikrsna/sqlc"
	PublicPackageName = "sqlcx"
	RuntimeImportPath = "github.com/srikrsna/sqlc/runtime"
)

// Generate is the sqlc plugin codegen entrypoint.
func Generate(ctx context.Context, req *plugin.GenerateRequest) (*plugin.GenerateResponse, error) {
	opts, err := ParseOptions(req)
	if err != nil {
		return nil, err
	}

	cat := BuildCatalogIndex(req, opts)

	var analyzed []*AnalyzedQuery
	for _, q := range req.GetQueries() {
		aq, err := AnalyzeQuery(q, cat, opts)
		if err != nil {
			return nil, err
		}
		if aq != nil {
			analyzed = append(analyzed, aq)
		}
	}

	if len(analyzed) == 0 {
		return &plugin.GenerateResponse{}, nil
	}

	// Sort deterministically by source filename then query name.
	sort.Slice(analyzed, func(i, j int) bool {
		if analyzed[i].Query.GetFilename() != analyzed[j].Query.GetFilename() {
			return analyzed[i].Query.GetFilename() < analyzed[j].Query.GetFilename()
		}
		return analyzed[i].Query.GetName() < analyzed[j].Query.GetName()
	})

	// Group analyzed queries by source filename.
	byFile := map[string][]*AnalyzedQuery{}
	var fileOrder []string
	for _, aq := range analyzed {
		fn := aq.Query.GetFilename()
		if fn == "" {
			fn = "query.sql"
		}
		if _, ok := byFile[fn]; !ok {
			fileOrder = append(fileOrder, fn)
		}
		byFile[fn] = append(byFile[fn], aq)
	}
	sort.Strings(fileOrder)

	resp := &plugin.GenerateResponse{}

	// Compute collision-free output filenames (disambiguating identical basenames in different subdirectories).
	outNames := make(map[string]string, len(fileOrder))
	baseCounts := map[string]int{}
	for _, srcFile := range fileOrder {
		baseCounts[dynOutputFilename(srcFile, opts.OutputFilesSuffix)]++
	}
	usedOut := map[string]bool{}
	for _, srcFile := range fileOrder {
		name := dynOutputFilename(srcFile, opts.OutputFilesSuffix)
		if baseCounts[name] > 1 {
			dir := filepath.Dir(srcFile)
			if dir != "" && dir != "." {
				prefix := sanitizePkgIdent(strings.ReplaceAll(filepath.ToSlash(dir), "/", "_"))
				name = prefix + "_" + name
			}
		}
		if usedOut[name] {
			ext := ".go"
			if strings.HasSuffix(name, ".sql.go") {
				ext = ".sql.go"
			}
			stem := strings.TrimSuffix(name, ext)
			for n := 2; ; n++ {
				cand := fmt.Sprintf("%s_%d%s", stem, n, ext)
				if !usedOut[cand] {
					name = cand
					break
				}
			}
		}
		usedOut[name] = true
		outNames[srcFile] = name
	}

	// Emit one companion file per source .sql file containing dynamic queries.
	for _, srcFile := range fileOrder {
		outName := outNames[srcFile]
		src, err := generateQueryFile(srcFile, byFile[srcFile], opts)
		if err != nil {
			return nil, fmt.Errorf("generate %s: %w", outName, err)
		}
		resp.Files = append(resp.Files, &plugin.File{
			Name:     outName,
			Contents: src,
		})
	}

	return resp, nil
}

func dynOutputFilename(srcFile, suffix string) string {
	base := filepath.Base(srcFile)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if ext == ".sql" {
		return stem + suffix + ".sql.go"
	}
	return stem + suffix + ".go"
}

type importSpec struct {
	path       string
	alias      string // empty if default package name matches without alias
	localIdent string
}

// reservedLocalIdents are parameter/local variable names used inside generated functions
// and method bodies; user override packages whose local identifier matches one of these
// are automatically given a unique non-shadowing import alias.
var reservedLocalIdents = map[string]bool{
	"ctx": true, "db": true, "arg": true, "p": true, "q": true, "i": true, "f": true,
	"da": true, "sb": true, "row": true, "rows": true, "res": true, "result": true,
	"items": true, "err": true, "zero": true, "dest": true, "selCols": true,
	"selExprs": true, "fixedSets": true,
}

type fileImportRegistry struct {
	entries    []importSpec
	byKey      map[string]importSpec // path+"\x00"+desiredIdent -> spec
	identOwner map[string]string     // localIdent -> path
}

func newFileImportRegistry(opts *Options) *fileImportRegistry {
	reg := &fileImportRegistry{
		byKey:      map[string]importSpec{},
		identOwner: map[string]string{},
	}
	reg.registerBase("context", "", "context")
	reg.registerBase("strings", "", "strings")
	reg.registerBase(PublicImportPath, PublicPackageName, PublicPackageName)
	reg.registerBase(RuntimeImportPath, "", "runtime")
	if opts.WrapErrors {
		reg.registerBase("fmt", "", "fmt")
	}
	return reg
}

func (r *fileImportRegistry) registerBase(path, alias, localIdent string) {
	key := path + "\x00" + localIdent
	spec := importSpec{path: path, alias: alias, localIdent: localIdent}
	r.entries = append(r.entries, spec)
	r.byKey[key] = spec
	r.identOwner[localIdent] = path
}

func (r *fileImportRegistry) register(path, explicitAlias string) (origIdent, finalIdent string) {
	origIdent = importLocalIdent(path, explicitAlias)
	key := path + "\x00" + origIdent
	if existing, ok := r.byKey[key]; ok {
		return origIdent, existing.localIdent
	}

	candidate := origIdent
	needAlias := explicitAlias != "" || candidate != filepath.Base(path)
	if owner, taken := r.identOwner[candidate]; (taken && owner != path) || (reservedLocalIdents[candidate] && path != "database/sql") {
		needAlias = true
		for n := 1; ; n++ {
			c := fmt.Sprintf("%s%d", origIdent, n)
			if _, ok := r.identOwner[c]; !ok && !reservedLocalIdents[c] {
				candidate = c
				break
			}
		}
	}
	alias := ""
	if needAlias || candidate != filepath.Base(path) {
		alias = candidate
	}
	// Preserve canonical unaliased standard imports (e.g. database/sql, encoding/json, github.com/lib/pq).
	if explicitAlias == "" && candidate == origIdent && (path == "database/sql" || path == "encoding/json" || path == "time" || path == "net" || path == "net/netip" || path == "github.com/lib/pq" || path == "github.com/google/uuid" || path == "github.com/sqlc-dev/pqtype" || path == "github.com/jackc/pgx/v5/pgtype" || path == "github.com/jackc/pgx/v5/pgconn") {
		alias = ""
	}
	spec := importSpec{path: path, alias: alias, localIdent: candidate}
	r.entries = append(r.entries, spec)
	r.byKey[key] = spec
	r.identOwner[candidate] = path
	return origIdent, candidate
}

func rewriteTypePkgRef(typ, oldIdent, newIdent string) string {
	if oldIdent == newIdent || oldIdent == "" || typ == "" {
		return typ
	}
	oldPrefix := oldIdent + "."
	newPrefix := newIdent + "."
	var sb strings.Builder
	for i := 0; i < len(typ); {
		if strings.HasPrefix(typ[i:], oldPrefix) {
			prevIdent := i > 0 && (isGoIdentPart(typ[i-1]) || typ[i-1] == '.')
			if !prevIdent {
				sb.WriteString(newPrefix)
				i += len(oldPrefix)
				continue
			}
		}
		sb.WriteByte(typ[i])
		i++
	}
	return sb.String()
}

func isGoIdentPart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func registerTypeImports(ti *TypeInfo, reg *fileImportRegistry, opts *Options) {
	for _, imp := range ti.Imports {
		origIdent, finalIdent := reg.register(imp, ti.ImportAliases[imp])
		if origIdent != finalIdent {
			ti.FieldGoType = rewriteTypePkgRef(ti.FieldGoType, origIdent, finalIdent)
			ti.BaseGoType = rewriteTypePkgRef(ti.BaseGoType, origIdent, finalIdent)
			ti.ElemGoType = rewriteTypePkgRef(ti.ElemGoType, origIdent, finalIdent)
		}
	}
	if ti.NeedsPQArray {
		reg.register("github.com/lib/pq", "")
	}
}

func registerQueryImports(aq *AnalyzedQuery, opts *Options, reg *fileImportRegistry) {
	if aq.Query.GetCmd() == ":execresult" {
		if opts.isPGX() {
			reg.register("github.com/jackc/pgx/v5/pgconn", "")
		} else {
			reg.register("database/sql", "")
		}
	}
	for i := range aq.StaticParams {
		registerTypeImports(&aq.StaticParams[i].Type, reg, opts)
	}
	for i := range aq.SelectCols {
		oldField := aq.SelectCols[i].Type.FieldGoType
		registerTypeImports(&aq.SelectCols[i].Type, reg, opts)
		if aq.SelectCols[i].Type.FieldGoType != oldField {
			if aq.ReturnKind == ReturnScalar && i == 0 {
				aq.ReturnType = aq.SelectCols[i].Type.FieldGoType
			}
			for j := range aq.RowFields {
				if aq.RowFields[j].Name == aq.SelectCols[i].FieldPath {
					aq.RowFields[j].Type = aq.SelectCols[i].Type.FieldGoType
				}
			}
		}
		if aq.SelectCols[i].EmbedGroup != nil {
			registerTypeImports(&aq.SelectCols[i].ModelFieldType, reg, opts)
		}
	}
	seenTables := map[*ScopeTable]bool{}
	registerScopeTable := func(st *ScopeTable) {
		if seenTables[st] {
			return
		}
		seenTables[st] = true
		for i := range st.Columns {
			registerTypeImports(&st.Columns[i].Type, reg, opts)
		}
	}
	for _, st := range aq.OuterTables {
		registerScopeTable(st)
	}
	for _, slot := range aq.FilterSlots {
		for _, st := range slot.Tables {
			registerScopeTable(st)
		}
		for i := range slot.ExtraCols {
			registerTypeImports(&slot.ExtraCols[i].Type, reg, opts)
		}
	}
	for i := range aq.UpdateCols {
		registerTypeImports(&aq.UpdateCols[i].Type, reg, opts)
	}
}

// generateQueryFile emits the companion dynamic Go code for all dynamic queries in one .sql file.
func generateQueryFile(srcFile string, queries []*AnalyzedQuery, opts *Options) ([]byte, error) {
	reg := newFileImportRegistry(opts)

	// Collect all required imports and resolve any package identifier collisions or shadowing.
	for _, aq := range queries {
		registerQueryImports(aq, opts, reg)
	}

	var body bytes.Buffer
	for _, aq := range queries {
		if err := writeAnalyzedQuery(&body, aq, opts); err != nil {
			return nil, err
		}
	}

	// Prune any optional imports not actually referenced as unbound package selectors in Go AST.
	bodyStr := body.String()
	usedPkgs := collectUsedPackageIdents(opts.Package, bodyStr)

	var buf bytes.Buffer
	buf.WriteString("// Code generated by sqlc-gen-dyn. DO NOT EDIT.\n")
	fmt.Fprintf(&buf, "// source: %s\n\n", srcFile)
	fmt.Fprintf(&buf, "package %s\n\n", opts.Package)

	var stdImps, extImps []importSpec
	seenOut := map[string]bool{}
	for _, spec := range reg.entries {
		if !usedPkgs[spec.localIdent] {
			continue
		}
		dedupeKey := spec.alias + "\x00" + spec.path
		if seenOut[dedupeKey] {
			continue
		}
		seenOut[dedupeKey] = true
		if strings.Contains(spec.path, ".") {
			extImps = append(extImps, spec)
		} else {
			stdImps = append(stdImps, spec)
		}
	}
	sort.Slice(stdImps, func(i, j int) bool {
		if stdImps[i].path != stdImps[j].path {
			return stdImps[i].path < stdImps[j].path
		}
		return stdImps[i].alias < stdImps[j].alias
	})
	sort.Slice(extImps, func(i, j int) bool {
		if extImps[i].path != extImps[j].path {
			return extImps[i].path < extImps[j].path
		}
		return extImps[i].alias < extImps[j].alias
	})

	writeImpLine := func(spec importSpec) {
		if spec.alias != "" {
			fmt.Fprintf(&buf, "\t%s %q\n", spec.alias, spec.path)
		} else {
			fmt.Fprintf(&buf, "\t%q\n", spec.path)
		}
	}

	if len(stdImps)+len(extImps) > 0 {
		buf.WriteString("import (\n")
		for _, spec := range stdImps {
			writeImpLine(spec)
		}
		if len(stdImps) > 0 && len(extImps) > 0 {
			buf.WriteByte('\n')
		}
		for _, spec := range extImps {
			writeImpLine(spec)
		}
		buf.WriteString(")\n\n")
	}

	buf.Write(body.Bytes())

	formatted, err := format.Source(buf.Bytes())
	if err != nil {
		return nil, fmt.Errorf("format %s: %w\n%s", srcFile, err, buf.String())
	}
	return formatted, nil
}

func importLocalIdent(imp, alias string) string {
	if alias != "" {
		return alias
	}
	if imp == PublicImportPath {
		return PublicPackageName
	}
	if imp == "database/sql" {
		return "sql"
	}
	if imp == "encoding/json" {
		return "json"
	}
	return defaultPackageName(imp)
}

func collectUsedPackageIdents(pkgName, body string) map[string]bool {
	used := map[string]bool{}
	fset := token.NewFileSet()
	src := "package " + pkgName + "\n\n" + body
	f, err := parser.ParseFile(fset, "", src, 0)
	if err != nil {
		return used
	}
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		// Only treat unbound identifiers (Obj == nil) as package references so local
		// variables/parameters (row, rows, f, arg, p, db, i, da, sb, q, res, result)
		// never keep an unused import alive.
		if id, ok := sel.X.(*ast.Ident); ok && id.Obj == nil {
			used[id.Name] = true
		}
		return true
	})
	return used
}

// fieldSpec describes one field inside a generated query Fields namespace struct.
type fieldSpec struct {
	GoName      string
	FilterCol   *ScopeColumn
	FilterScope string
	OrderCol    *OrderColumn
	OrderScope  string
	SelectCol   *SelectColumn
	SelectScope string
	UpdateCol   *UpdateColumn
	UpdateScope string
}

type tableGroupSpec struct {
	GoName string
	Fields []fieldSpec
}

func mainScopeTag(qName string) string {
	return lowerFirst(qName) + "Scope"
}

func slotScopeTag(qName string, slot *FilterSlot) string {
	if slot.IsPrimary {
		return mainScopeTag(qName)
	}
	return lowerFirst(slot.GoTypeName) + "Scope"
}

func writeAnalyzedQuery(b *bytes.Buffer, aq *AnalyzedQuery, opts *Options) error {
	qName := aq.Query.GetName()
	methodName := qName
	paramsType := qName + "Params"
	qScope := mainScopeTag(qName)

	hasPrimaryFilter := false
	for _, slot := range aq.FilterSlots {
		if slot.IsPrimary {
			hasPrimaryFilter = true
			break
		}
	}

	// 1. Emit phantom scope tag(s) and query-scoped type aliases backed by package sqlcx.
	if hasPrimaryFilter || aq.Directives.Select || aq.Directives.Order || aq.Directives.Update {
		fmt.Fprintf(b, "type %s struct{}\n\n", qScope)
	}

	if aq.Directives.Select {
		colType := qName + "Column"
		colConstPrefix := lowerFirst(qName) + "Col"
		fmt.Fprintf(b, "// %s identifies a selectable column of %s.\n", colType, qName)
		fmt.Fprintf(b, "type %s = sqlcx.Column[%s]\n\n", colType, qScope)
		fmt.Fprintf(b, "const (\n")
		for i, sc := range aq.SelectCols {
			if i == 0 {
				fmt.Fprintf(b, "\t%s%s uint16 = iota + 1\n", colConstPrefix, sc.GoName)
			} else {
				fmt.Fprintf(b, "\t%s%s\n", colConstPrefix, sc.GoName)
			}
		}
		fmt.Fprintf(b, ")\n\n")

		if !aq.SelectHasLazyParam {
			fmt.Fprintf(b, "var %sSelectExprs = [...]string{\n", lowerFirst(qName))
			for _, sc := range aq.SelectCols {
				fmt.Fprintf(b, "\t%s%s: %q,\n", colConstPrefix, sc.GoName, sc.SQLExpr)
			}
			fmt.Fprintf(b, "}\n\n")
		}
	}

	for _, slot := range aq.FilterSlots {
		scope := slotScopeTag(qName, slot)
		if !slot.IsPrimary {
			fmt.Fprintf(b, "type %s struct{}\n", scope)
		}
		fmt.Fprintf(b, "// %s is a type-safe predicate scoped to %s (%s).\n", slot.GoTypeName, qName, slot.ParamName)
		fmt.Fprintf(b, "type %s = sqlcx.Filter[%s]\n\n", slot.GoTypeName, scope)
	}

	if aq.Directives.Order {
		fmt.Fprintf(b, "// %sOrder is a type-safe ORDER BY term scoped to %s.\n", qName, qName)
		fmt.Fprintf(b, "type %sOrder = sqlcx.Order[%s]\n\n", qName, qScope)
	}

	if aq.Directives.Update {
		fmt.Fprintf(b, "// %sSet is a type-safe SET assignment scoped to %s.\n", qName, qName)
		fmt.Fprintf(b, "type %sSet = sqlcx.Set[%s]\n\n", qName, qScope)
	}

	// 2. Emit Fields namespace struct(s) and package-level var(s).
	writeMainFieldsNamespace(b, aq, opts)
	for _, slot := range aq.FilterSlots {
		if !slot.IsPrimary {
			writeSlotFieldsNamespace(b, aq, slot, opts)
		}
	}

	// 3. Emit <QueryName>Row struct when the query does not reuse a table model from models.go.
	if aq.ReturnKind == ReturnStruct && !aq.ReturnIsModel && len(aq.RowFields) > 0 {
		fmt.Fprintf(b, "type %s struct {\n", aq.ReturnType)
		for _, rf := range aq.RowFields {
			fmt.Fprintf(b, "\t%s %s\n", rf.Name, rf.Type)
		}
		b.WriteString("}\n\n")
	}

	// 4. Emit <QueryName>Params struct using pre-resolved collision-free field names.
	fmt.Fprintf(b, "type %s struct {\n", paramsType)
	for _, sp := range aq.StaticParams {
		fmt.Fprintf(b, "\t%s %s\n", sp.GoName, sp.Type.FieldGoType)
	}
	if aq.Directives.Select {
		fmt.Fprintf(b, "\t%s []%sColumn\n", aq.SelectParamField, qName)
	}
	if aq.Directives.Update {
		fmt.Fprintf(b, "\t%s []%sSet\n", aq.SetParamField, qName)
	}
	for _, slot := range aq.FilterSlots {
		fmt.Fprintf(b, "\t%s %s\n", slot.GoFieldName, slot.GoTypeName)
	}
	if aq.Directives.Order {
		fmt.Fprintf(b, "\t%s []%sOrder\n", aq.OrderByParamField, qName)
	}
	b.WriteString("}\n\n")

	// 5. Emit internal SQL builder helper function for this query.
	writeBuildSQLFunc(b, aq, opts, methodName, paramsType)

	// 6. Emit main companion method on *Queries.
	writeMainMethod(b, aq, opts, methodName, paramsType)

	return nil
}

func uniqueNamespaceFieldName(base string, used map[string]bool) string {
	if base == "" || base == "_" {
		base = "Col"
	}
	if !used[base] {
		used[base] = true
		return base
	}
	name := base + "Col"
	for i := 2; used[name]; i++ {
		name = fmt.Sprintf("%sCol%d", base, i)
	}
	used[name] = true
	return name
}

func initNamespaceUsed(hasFilter bool) map[string]bool {
	used := map[string]bool{}
	if hasFilter {
		// Prevent struct fields from colliding with embedded runtime.Combinators methods/field.
		used["Combinators"] = true
		used["And"] = true
		used["Or"] = true
		used["Not"] = true
		used["True"] = true
		used["False"] = true
		used["Paginate"] = true
	}
	return used
}

func writeMainFieldsNamespace(b *bytes.Buffer, aq *AnalyzedQuery, opts *Options) {
	qName := aq.Query.GetName()
	qScope := mainScopeTag(qName)
	var primarySlot *FilterSlot
	for _, s := range aq.FilterSlots {
		if s.IsPrimary {
			primarySlot = s
			break
		}
	}

	if primarySlot == nil && !aq.Directives.Select && !aq.Directives.Order && !aq.Directives.Update {
		return
	}

	var mainTables []*ScopeTable
	if primarySlot != nil && len(primarySlot.Tables) > 0 {
		mainTables = primarySlot.Tables
	} else if len(aq.OrderTables) > 0 {
		mainTables = aq.OrderTables
	} else if !aq.IsSetOp && len(aq.OuterTables) > 0 {
		mainTables = aq.OuterTables
	}

	multiTable := len(mainTables) > 1
	fieldsVarName := qName + "Fields"
	fieldsTypeName := lowerFirst(qName) + "FieldsType"

	selBySource := map[string]*SelectColumn{}
	selByAlias := map[string]*SelectColumn{}
	if aq.Directives.Select {
		for i := range aq.SelectCols {
			sc := &aq.SelectCols[i]
			if sc.SourceCol != "" {
				key := sc.SourceTable + "." + sc.SourceCol
				if _, exists := selBySource[key]; !exists || sc.DBName == sc.SourceCol {
					selBySource[key] = sc
				}
				if sc.SourceTable == "" {
					if _, exists := selBySource["."+sc.SourceCol]; !exists || sc.DBName == sc.SourceCol {
						selBySource["."+sc.SourceCol] = sc
					}
				}
			}
			if _, exists := selByAlias[sc.DBName]; !exists {
				selByAlias[sc.DBName] = sc
			}
		}
	}

	ordBySource := map[string]*OrderColumn{}
	ordByGoName := map[string]*OrderColumn{}
	if aq.Directives.Order {
		for i := range aq.OrderCols {
			oc := &aq.OrderCols[i]
			if oc.SourceCol != "" {
				ordBySource[oc.SourceTable+"."+oc.SourceCol] = oc
			}
			if oc.TableAlias == "" {
				ordByGoName[oc.GoName] = oc
			}
		}
	}

	updByCol := map[string]*UpdateColumn{}
	if aq.Directives.Update {
		for i := range aq.UpdateCols {
			uc := &aq.UpdateCols[i]
			updByCol[uc.DBName] = uc
		}
	}

	var topFields []fieldSpec
	var groups []tableGroupSpec
	seenTop := initNamespaceUsed(primarySlot != nil)
	matchedSelect := map[int]bool{}
	matchedOrder := map[string]bool{}
	matchedUpdate := map[string]bool{}

	if multiTable {
		for tblIdx, st := range mainTables {
			grp := tableGroupSpec{}
			seenInGroup := map[string]bool{}
			for i := range st.Columns {
				col := &st.Columns[i]
				fs := fieldSpec{GoName: col.GoName}
				if primarySlot != nil {
					fs.FilterCol = col
					fs.FilterScope = qScope
				}
				if oc, ok := ordBySource[st.Alias+"."+col.DBName]; ok {
					fs.OrderCol = oc
					fs.OrderScope = qScope
					matchedOrder[oc.SQLExpr] = true
				}
				if sc, ok := selBySource[st.Alias+"."+col.DBName]; ok {
					fs.SelectCol = sc
					fs.SelectScope = qScope
					matchedSelect[sc.Index] = true
				}
				if aq.Directives.Update && (st.Alias == aq.UpdateTableAlias || (tblIdx == 0 && st.TableName == aq.UpdateTable)) {
					if uc, ok := updByCol[col.DBName]; ok {
						fs.UpdateCol = uc
						fs.UpdateScope = qScope
						matchedUpdate[uc.DBName] = true
					}
				}
				if fs.FilterCol != nil || fs.OrderCol != nil || fs.SelectCol != nil || fs.UpdateCol != nil {
					fs.GoName = uniqueNamespaceFieldName(fs.GoName, seenInGroup)
					grp.Fields = append(grp.Fields, fs)
				}
			}
			if len(grp.Fields) > 0 {
				grp.GoName = uniqueNamespaceFieldName(StructName(st.Alias, opts), seenTop)
				groups = append(groups, grp)
			}
		}

		if aq.Directives.Update {
			for i := range aq.UpdateCols {
				uc := &aq.UpdateCols[i]
				if matchedUpdate[uc.DBName] {
					continue
				}
				fs := fieldSpec{
					GoName:      uniqueNamespaceFieldName(uc.GoName, seenTop),
					UpdateCol:   uc,
					UpdateScope: qScope,
				}
				if sc, ok := selByAlias[uc.DBName]; ok && !matchedSelect[sc.Index] {
					fs.SelectCol = sc
					fs.SelectScope = qScope
					matchedSelect[sc.Index] = true
				}
				topFields = append(topFields, fs)
				matchedUpdate[uc.DBName] = true
			}
		}

		if aq.Directives.Select {
			for i := range aq.SelectCols {
				sc := &aq.SelectCols[i]
				if !matchedSelect[sc.Index] || sc.DBName != sc.SourceCol {
					fs := fieldSpec{
						GoName:      uniqueNamespaceFieldName(sc.GoName, seenTop),
						SelectCol:   sc,
						SelectScope: qScope,
					}
					if oc, ok := ordByGoName[sc.GoName]; ok && !matchedOrder[oc.SQLExpr] {
						fs.OrderCol = oc
						fs.OrderScope = qScope
						matchedOrder[oc.SQLExpr] = true
					}
					topFields = append(topFields, fs)
					matchedSelect[sc.Index] = true
				}
			}
		}
	} else {
		if len(mainTables) == 1 {
			st := mainTables[0]
			for i := range st.Columns {
				col := &st.Columns[i]
				fs := fieldSpec{GoName: col.GoName}
				if primarySlot != nil {
					fs.FilterCol = col
					fs.FilterScope = qScope
				}
				if oc, ok := ordBySource[st.Alias+"."+col.DBName]; ok {
					fs.OrderCol = oc
					fs.OrderScope = qScope
					matchedOrder[oc.SQLExpr] = true
				}
				if sc, ok := selBySource[st.Alias+"."+col.DBName]; ok {
					fs.SelectCol = sc
					fs.SelectScope = qScope
					matchedSelect[sc.Index] = true
				} else if sc, ok := selBySource["."+col.DBName]; ok {
					fs.SelectCol = sc
					fs.SelectScope = qScope
					matchedSelect[sc.Index] = true
				} else if sc, ok := selByAlias[col.DBName]; ok {
					fs.SelectCol = sc
					fs.SelectScope = qScope
					matchedSelect[sc.Index] = true
				}
				if uc, ok := updByCol[col.DBName]; ok {
					fs.UpdateCol = uc
					fs.UpdateScope = qScope
					matchedUpdate[uc.DBName] = true
				}
				if fs.FilterCol != nil || fs.OrderCol != nil || fs.SelectCol != nil || fs.UpdateCol != nil {
					fs.GoName = uniqueNamespaceFieldName(fs.GoName, seenTop)
					topFields = append(topFields, fs)
				}
			}
		}

		if aq.Directives.Update {
			for i := range aq.UpdateCols {
				uc := &aq.UpdateCols[i]
				if matchedUpdate[uc.DBName] {
					continue
				}
				fs := fieldSpec{
					GoName:      uniqueNamespaceFieldName(uc.GoName, seenTop),
					UpdateCol:   uc,
					UpdateScope: qScope,
				}
				if sc, ok := selByAlias[uc.DBName]; ok && !matchedSelect[sc.Index] {
					fs.SelectCol = sc
					fs.SelectScope = qScope
					matchedSelect[sc.Index] = true
				}
				topFields = append(topFields, fs)
				matchedUpdate[uc.DBName] = true
			}
		}

		if aq.Directives.Select {
			for i := range aq.SelectCols {
				sc := &aq.SelectCols[i]
				if matchedSelect[sc.Index] {
					continue
				}
				fs := fieldSpec{
					GoName:      uniqueNamespaceFieldName(sc.GoName, seenTop),
					SelectCol:   sc,
					SelectScope: qScope,
				}
				if oc, ok := ordByGoName[sc.GoName]; ok && !matchedOrder[oc.SQLExpr] {
					fs.OrderCol = oc
					fs.OrderScope = qScope
					matchedOrder[oc.SQLExpr] = true
				}
				topFields = append(topFields, fs)
				matchedSelect[sc.Index] = true
			}
		}
	}

	if primarySlot != nil {
		for i := range primarySlot.ExtraCols {
			ec := &primarySlot.ExtraCols[i]
			fs := fieldSpec{
				GoName:      uniqueNamespaceFieldName(ec.GoName, seenTop),
				FilterCol:   ec,
				FilterScope: qScope,
			}
			if oc, ok := ordByGoName[ec.GoName]; ok && !matchedOrder[oc.SQLExpr] {
				fs.OrderCol = oc
				fs.OrderScope = qScope
				matchedOrder[oc.SQLExpr] = true
			}
			topFields = append(topFields, fs)
		}
	}

	if aq.Directives.Order {
		for i := range aq.OrderCols {
			oc := &aq.OrderCols[i]
			if matchedOrder[oc.SQLExpr] {
				continue
			}
			topFields = append(topFields, fieldSpec{
				GoName:     uniqueNamespaceFieldName(oc.GoName, seenTop),
				OrderCol:   oc,
				OrderScope: qScope,
			})
			matchedOrder[oc.SQLExpr] = true
		}
	}

	filterScope := ""
	if primarySlot != nil {
		filterScope = qScope
	}
	writeFieldsStructAndVar(b, qName, fieldsTypeName, fieldsVarName, topFields, groups, filterScope, opts)
}

func writeSlotFieldsNamespace(b *bytes.Buffer, aq *AnalyzedQuery, slot *FilterSlot, opts *Options) {
	qName := aq.Query.GetName()
	slotScope := slotScopeTag(qName, slot)
	fieldsVarName := slot.FieldsVar
	if fieldsVarName == "" {
		fieldsVarName = qName + slot.GoFieldName + "Fields"
	}
	fieldsTypeName := lowerFirst(fieldsVarName) + "Type"

	multiTable := len(slot.Tables) > 1
	var topFields []fieldSpec
	var groups []tableGroupSpec
	seenTop := initNamespaceUsed(true)

	if multiTable {
		for _, st := range slot.Tables {
			gName := uniqueNamespaceFieldName(StructName(st.Alias, opts), seenTop)
			grp := tableGroupSpec{GoName: gName}
			seenInGroup := map[string]bool{}
			for i := range st.Columns {
				col := &st.Columns[i]
				grp.Fields = append(grp.Fields, fieldSpec{
					GoName:      uniqueNamespaceFieldName(col.GoName, seenInGroup),
					FilterCol:   col,
					FilterScope: slotScope,
				})
			}
			groups = append(groups, grp)
		}
	} else if len(slot.Tables) == 1 {
		for i := range slot.Tables[0].Columns {
			col := &slot.Tables[0].Columns[i]
			topFields = append(topFields, fieldSpec{
				GoName:      uniqueNamespaceFieldName(col.GoName, seenTop),
				FilterCol:   col,
				FilterScope: slotScope,
			})
		}
	}

	for i := range slot.ExtraCols {
		ec := &slot.ExtraCols[i]
		topFields = append(topFields, fieldSpec{
			GoName:      uniqueNamespaceFieldName(ec.GoName, seenTop),
			FilterCol:   ec,
			FilterScope: slotScope,
		})
	}

	writeFieldsStructAndVar(b, qName, fieldsTypeName, fieldsVarName, topFields, groups, slotScope, opts)
}

func writeFieldsStructAndVar(b *bytes.Buffer, qName, typeName, varName string, topFields []fieldSpec, groups []tableGroupSpec, filterScope string, opts *Options) {
	fmt.Fprintf(b, "type %s struct {\n", typeName)
	if filterScope != "" {
		fmt.Fprintf(b, "\truntime.Combinators[%s]\n", filterScope)
	}
	for _, g := range groups {
		var nonEmpty []fieldSpec
		for _, fs := range g.Fields {
			if fieldStructTypeExpr(fs) != "" {
				nonEmpty = append(nonEmpty, fs)
			}
		}
		if len(nonEmpty) == 0 {
			continue
		}
		fmt.Fprintf(b, "\t%s struct {\n", g.GoName)
		for _, fs := range nonEmpty {
			fmt.Fprintf(b, "\t\t%s %s\n", fs.GoName, fieldStructTypeExpr(fs))
		}
		b.WriteString("\t}\n")
	}
	for _, fs := range topFields {
		if typ := fieldStructTypeExpr(fs); typ != "" {
			fmt.Fprintf(b, "\t%s %s\n", fs.GoName, typ)
		}
	}
	b.WriteString("}\n\n")

	fmt.Fprintf(b, "// %s provides type-safe column handles scoped to %s.\n", varName, qName)
	fmt.Fprintf(b, "var %s = func() (f %s) {\n", varName, typeName)
	for _, g := range groups {
		for _, fs := range g.Fields {
			if fieldStructTypeExpr(fs) == "" {
				continue
			}
			writeFieldInit(b, fmt.Sprintf("f.%s.%s", g.GoName, fs.GoName), qName, fs, opts)
		}
	}
	for _, fs := range topFields {
		if fieldStructTypeExpr(fs) == "" {
			continue
		}
		writeFieldInit(b, fmt.Sprintf("f.%s", fs.GoName), qName, fs, opts)
	}
	b.WriteString("\treturn f\n}()\n\n")
}

func fieldStructTypeExpr(fs fieldSpec) string {
	var embeds []string
	if fs.FilterCol != nil {
		embeds = append(embeds, filterEmbedTypes(fs.FilterScope, fs.FilterCol.Type)...)
		if _, pageTI, ok := pageColSpec(fs); ok {
			if pageTI.Nullable {
				if strings.HasPrefix(pageTI.BaseGoType, "*") {
					embeds = append(embeds, fmt.Sprintf("runtime.NullPtrPageOps[%s, %s]", fs.FilterScope, strings.TrimPrefix(pageTI.BaseGoType, "*")))
				} else {
					embeds = append(embeds, fmt.Sprintf("runtime.NullPageOps[%s, %s]", fs.FilterScope, pageTI.BaseGoType))
				}
			} else {
				embeds = append(embeds, fmt.Sprintf("runtime.PageOps[%s, %s]", fs.FilterScope, pageTI.BaseGoType))
			}
		}
	}
	if fs.OrderCol != nil {
		embeds = append(embeds, fmt.Sprintf("runtime.OrderOps[%s]", fs.OrderScope))
	}
	if fs.SelectCol != nil {
		embeds = append(embeds, fmt.Sprintf("runtime.SelectCol[%s]", fs.SelectScope))
	}
	if fs.UpdateCol != nil {
		embeds = append(embeds, updateEmbedTypes(fs.UpdateScope, fs.UpdateCol.Type)...)
	}
	if len(embeds) == 0 {
		return ""
	}
	if len(embeds) == 1 {
		return embeds[0]
	}
	return "struct{ " + strings.Join(embeds, "; ") + " }"
}

func isOrderedKind(k ColumnKind) bool {
	switch k {
	case KindText, KindInt, KindFloat, KindNumeric, KindTime:
		return true
	}
	return false
}

// pageColSpec returns the SQL expression and TypeInfo for keyset pagination (PageOps/NullPageOps).
// When a computed SELECT alias overrides OrderCol.SQLExpr on the same handle (e.g. lower(name)::text AS name),
// pagination uses that same expression and output type so ORDER BY and Paginate stay consistent.
func pageColSpec(fs fieldSpec) (string, TypeInfo, bool) {
	if fs.FilterCol == nil {
		return "", TypeInfo{}, false
	}
	expr := fs.FilterCol.SQLIdent
	ti := fs.FilterCol.Type
	if fs.OrderCol != nil && fs.OrderCol.SQLExpr != "" && fs.OrderCol.SQLExpr != fs.FilterCol.SQLIdent {
		if fs.OrderCol.HasWindow || fs.OrderCol.HasAggregate {
			return "", TypeInfo{}, false
		}
		expr = fs.OrderCol.SQLExpr
		if fs.SelectCol != nil {
			ti = fs.SelectCol.Type
		}
	}
	if !isOrderedKind(ti.Kind) {
		return "", TypeInfo{}, false
	}
	return expr, ti, true
}

func filterEmbedTypes(scope string, ti TypeInfo) []string {
	var out []string
	switch ti.Kind {
	case KindText:
		if ti.BaseGoType == "string" {
			out = append(out, fmt.Sprintf("runtime.TextOps[%s]", scope))
		} else {
			out = append(out, fmt.Sprintf("runtime.OrderedOps[%s, %s]", scope, ti.BaseGoType))
		}
	case KindInt, KindFloat, KindNumeric, KindTime:
		out = append(out, fmt.Sprintf("runtime.OrderedOps[%s, %s]", scope, ti.BaseGoType))
	case KindBool, KindBytes:
		out = append(out, fmt.Sprintf("runtime.EqOps[%s, %s]", scope, ti.BaseGoType))
	case KindJSON:
		out = append(out, fmt.Sprintf("runtime.PlainJSONOps[%s]", scope))
	case KindJSONB:
		out = append(out, fmt.Sprintf("runtime.JSONOps[%s, %s]", scope, ti.BaseGoType))
	case KindArray:
		out = append(out, fmt.Sprintf("runtime.ArrayOps[%s, %s]", scope, ti.ElemGoType))
	case KindOpaque:
		// No equality/ordering/containment operators in PostgreSQL (e.g. json[], xml, point, polygon); only NullOps if nullable.
	case KindUUID, KindEnum, KindOther:
		if ti.IsArray {
			out = append(out, fmt.Sprintf("runtime.ArrayEqOps[%s, %s]", scope, ti.BaseGoType))
		} else {
			out = append(out, fmt.Sprintf("runtime.ComparableOps[%s, %s]", scope, ti.BaseGoType))
		}
	}
	if ti.Nullable {
		out = append(out, fmt.Sprintf("runtime.NullOps[%s]", scope))
	}
	return out
}

func supportsAddOps(ti TypeInfo) bool {
	return ti.Kind == KindInt || ti.Kind == KindFloat || (ti.Kind == KindNumeric && ti.BaseGoType != "string")
}

func updateEmbedTypes(scope string, ti TypeInfo) []string {
	var out []string
	out = append(out, fmt.Sprintf("runtime.SetOps[%s, %s]", scope, ti.BaseGoType))
	if ti.Nullable {
		out = append(out, fmt.Sprintf("runtime.ClearOps[%s]", scope))
	}
	if supportsAddOps(ti) {
		out = append(out, fmt.Sprintf("runtime.AddOps[%s, %s]", scope, ti.BaseGoType))
	}
	if ti.Kind == KindJSONB {
		out = append(out, fmt.Sprintf("runtime.JSONSetOps[%s]", scope))
	}
	return out
}

func writeFieldInit(b *bytes.Buffer, target, qName string, fs fieldSpec, opts *Options) {
	var parts []struct {
		field string
		init  string
	}
	if fs.FilterCol != nil {
		colLit := strconv.Quote(fs.FilterCol.SQLIdent)
		scope := fs.FilterScope
		ti := fs.FilterCol.Type
		switch ti.Kind {
		case KindText:
			if ti.BaseGoType == "string" {
				parts = append(parts, struct{ field, init string }{
					field: "TextOps",
					init:  fmt.Sprintf("runtime.NewText[%s](%s)", scope, colLit),
				})
			} else {
				parts = append(parts, struct{ field, init string }{
					field: "OrderedOps",
					init:  fmt.Sprintf("runtime.NewOrdered[%s, %s](%s)", scope, ti.BaseGoType, colLit),
				})
			}
		case KindInt, KindFloat, KindNumeric, KindTime:
			parts = append(parts, struct{ field, init string }{
				field: "OrderedOps",
				init:  fmt.Sprintf("runtime.NewOrdered[%s, %s](%s)", scope, ti.BaseGoType, colLit),
			})
		case KindBool, KindBytes:
			parts = append(parts, struct{ field, init string }{
				field: "EqOps",
				init:  fmt.Sprintf("runtime.NewEq[%s, %s](%s)", scope, ti.BaseGoType, colLit),
			})
		case KindJSON:
			parts = append(parts, struct{ field, init string }{
				field: "PlainJSONOps",
				init:  fmt.Sprintf("runtime.NewPlainJSON[%s](%s)", scope, colLit),
			})
		case KindJSONB:
			parts = append(parts, struct{ field, init string }{
				field: "JSONOps",
				init:  fmt.Sprintf("runtime.NewJSON[%s, %s](%s)", scope, ti.BaseGoType, colLit),
			})
		case KindArray:
			// Under database/sql, expand 1D array slices into ARRAY[$1, $2, ...]::elemType[]
			// (or '{}'::elemType[] when empty) so both lib/pq and pgx/v5/stdlib work across
			// all element types (including enums and custom Valuer/Scanner overrides) without
			// requiring github.com/lib/pq.
			init := fmt.Sprintf("runtime.NewArray[%s, %s](%s, %q)", scope, ti.ElemGoType, colLit, ti.ElemPGType)
			if !opts.isPGX() {
				init = fmt.Sprintf("runtime.NewArrayElems[%s, %s](%s, %q)", scope, ti.ElemGoType, colLit, ti.ElemPGType)
			}
			parts = append(parts, struct{ field, init string }{
				field: "ArrayOps",
				init:  init,
			})
		case KindOpaque:
			// No filter ops besides NullOps if nullable.
		default:
			if ti.IsArray {
				init := fmt.Sprintf("runtime.NewArrayEq[%s, %s](%s)", scope, ti.BaseGoType, colLit)
				if ti.NeedsPQArray {
					init = fmt.Sprintf("runtime.NewArrayEqWrap[%s, %s](%s, %s)", scope, ti.BaseGoType, colLit, pqArrayWrapFuncExpr(ti.BaseGoType))
				}
				parts = append(parts, struct{ field, init string }{
					field: "ArrayEqOps",
					init:  init,
				})
			} else {
				parts = append(parts, struct{ field, init string }{
					field: "ComparableOps",
					init:  fmt.Sprintf("runtime.NewComparable[%s, %s](%s)", scope, ti.BaseGoType, colLit),
				})
			}
		}
		if ti.Nullable {
			parts = append(parts, struct{ field, init string }{
				field: "NullOps",
				init:  fmt.Sprintf("runtime.NewNull[%s](%s)", scope, colLit),
			})
		}
		if pageExpr, pageTI, ok := pageColSpec(fs); ok {
			pageLit := strconv.Quote(pageExpr)
			if pageTI.Nullable {
				if strings.HasPrefix(pageTI.BaseGoType, "*") {
					parts = append(parts, struct{ field, init string }{
						field: "NullPtrPageOps",
						init:  fmt.Sprintf("runtime.NewNullPtrPage[%s, %s](%s)", scope, strings.TrimPrefix(pageTI.BaseGoType, "*"), pageLit),
					})
				} else {
					parts = append(parts, struct{ field, init string }{
						field: "NullPageOps",
						init:  fmt.Sprintf("runtime.NewNullPage[%s, %s](%s)", scope, pageTI.BaseGoType, pageLit),
					})
				}
			} else {
				parts = append(parts, struct{ field, init string }{
					field: "PageOps",
					init:  fmt.Sprintf("runtime.NewPage[%s, %s](%s)", scope, pageTI.BaseGoType, pageLit),
				})
			}
		}
	}
	if fs.OrderCol != nil {
		parts = append(parts, struct{ field, init string }{
			field: "OrderOps",
			init:  fmt.Sprintf("runtime.NewOrder[%s](%q)", fs.OrderScope, fs.OrderCol.SQLExpr),
		})
	}
	if fs.SelectCol != nil {
		parts = append(parts, struct{ field, init string }{
			field: "SelectCol",
			init:  fmt.Sprintf("runtime.NewSelect[%s](%sCol%s)", fs.SelectScope, lowerFirst(qName), fs.SelectCol.GoName),
		})
	}
	if fs.UpdateCol != nil {
		colLit := strconv.Quote(fs.UpdateCol.SQLIdent)
		scope := fs.UpdateScope
		ti := fs.UpdateCol.Type
		setInit := fmt.Sprintf("runtime.NewSet[%s, %s](%s)", scope, ti.BaseGoType, colLit)
		if ti.NeedsPQArray {
			setInit = fmt.Sprintf("runtime.NewSetWrap[%s, %s](%s, %s)", scope, ti.BaseGoType, colLit, pqArrayWrapFuncExpr(ti.BaseGoType))
		}
		parts = append(parts, struct{ field, init string }{
			field: "SetOps",
			init:  setInit,
		})
		if ti.Nullable {
			parts = append(parts, struct{ field, init string }{
				field: "ClearOps",
				init:  fmt.Sprintf("runtime.NewClear[%s](%s)", scope, colLit),
			})
		}
		if supportsAddOps(ti) {
			parts = append(parts, struct{ field, init string }{
				field: "AddOps",
				init:  fmt.Sprintf("runtime.NewAdd[%s, %s](%s)", scope, ti.BaseGoType, colLit),
			})
		}
		if ti.Kind == KindJSONB {
			parts = append(parts, struct{ field, init string }{
				field: "JSONSetOps",
				init:  fmt.Sprintf("runtime.NewJSONSet[%s](%s)", scope, colLit),
			})
		}
	}

	if len(parts) == 0 {
		return
	}
	if len(parts) == 1 {
		fmt.Fprintf(b, "\t%s = %s\n", target, parts[0].init)
		return
	}
	for _, p := range parts {
		fmt.Fprintf(b, "\t%s.%s = %s\n", target, p.field, p.init)
	}
}

func pqArrayWrapFuncExpr(goType string) string {
	if strings.HasPrefix(goType, "*") {
		return fmt.Sprintf("func(v %s) any { if v == nil { return nil }; return pq.Array(*v) }", goType)
	}
	return fmt.Sprintf("func(v %s) any { return pq.Array(v) }", goType)
}

func staticParamArgExpr(sp StaticParam) string {
	expr := "arg." + sp.GoName
	if !sp.Type.NeedsPQArray {
		return expr
	}
	if strings.HasPrefix(sp.Type.FieldGoType, "*") {
		return fmt.Sprintf("func() any { if %s == nil { return nil }; return pq.Array(*%s) }()", expr, expr)
	}
	return "pq.Array(" + expr + ")"
}

func formatSQLPartsExpr(aq *AnalyzedQuery, parts []SQLPart) string {
	exprParts := make([]string, 0, len(parts))
	for _, pt := range parts {
		if pt.ParamIndex < 0 {
			exprParts = append(exprParts, strconv.Quote(pt.Text))
		} else {
			sp := aq.StaticParams[pt.ParamIndex]
			exprParts = append(exprParts, fmt.Sprintf("da.AddOnce(&_lp%d, %s)", pt.ParamIndex, staticParamArgExpr(sp)))
		}
	}
	if len(exprParts) == 0 {
		return `""`
	}
	return strings.Join(exprParts, " + ")
}

func writeBuildSQLFunc(b *bytes.Buffer, aq *AnalyzedQuery, opts *Options, methodName, paramsType string) {
	qName := aq.Query.GetName()
	fnName := "build" + methodName + "SQL"

	fmt.Fprintf(b, "func %s(arg %s) (string, []any, error) {\n", fnName, paramsType)

	var eagerParams []StaticParam
	var lazyParamIndices []int
	for idx, sp := range aq.StaticParams {
		if sp.Lazy {
			lazyParamIndices = append(lazyParamIndices, idx)
		} else {
			eagerParams = append(eagerParams, sp)
		}
	}
	if len(eagerParams) > 0 {
		b.WriteString("\tda := runtime.NewArgs(\n")
		for _, sp := range eagerParams {
			fmt.Fprintf(b, "\t\t%s,\n", staticParamArgExpr(sp))
		}
		b.WriteString("\t)\n")
	} else {
		b.WriteString("\tvar da runtime.Args\n")
	}
	for _, idx := range lazyParamIndices {
		fmt.Fprintf(b, "\tvar _lp%d string\n", idx)
	}

	b.WriteString("\tvar sb strings.Builder\n")
	for _, seg := range aq.Segments {
		switch seg.Kind {
		case SegText:
			fmt.Fprintf(b, "\tsb.WriteString(%q)\n", seg.Text)

		case SegSelect:
			if !aq.SelectHasLazyParam {
				fmt.Fprintf(b, "\tselSQL, err := runtime.AssembleSelect(arg.%s, %sSelectExprs[:], %q, %q)\n", aq.SelectParamField, lowerFirst(qName), aq.DefaultSelectSQL, methodName)
			} else {
				colConstPrefix := lowerFirst(qName) + "Col"
				b.WriteString("\tselExprs := [...]runtime.SelectExpr{\n")
				for _, sc := range aq.SelectCols {
					if len(sc.SQLParts) == 0 {
						fmt.Fprintf(b, "\t\t%s%s: {Expr: %q},\n", colConstPrefix, sc.GoName, sc.SQLExpr)
					} else {
						fmt.Fprintf(b, "\t\t%s%s: {Build: func(nextArg func(any) string) string { return %s }},\n", colConstPrefix, sc.GoName, formatSQLPartsExpr(aq, sc.SQLParts))
					}
				}
				b.WriteString("\t}\n")
				defaultBuild := fmt.Sprintf("func(func(any) string) string { return %q }", aq.DefaultSelectSQL)
				if len(aq.DefaultSelectParts) > 0 {
					defaultBuild = fmt.Sprintf("func(nextArg func(any) string) string { return %s }", formatSQLPartsExpr(aq, aq.DefaultSelectParts))
				}
				fmt.Fprintf(b, "\tselSQL, err := runtime.AssembleSelectExpr(arg.%s, selExprs[:], %s, da.Add, %q)\n", aq.SelectParamField, defaultBuild, methodName)
			}
			b.WriteString("\tif err != nil {\n\t\treturn \"\", nil, err\n\t}\n")
			b.WriteString("\tsb.WriteString(selSQL)\n")

		case SegSet:
			fixedArg := "nil"
			if len(aq.FixedSets) > 0 {
				b.WriteString("\tfixedSets := []runtime.FixedSet{\n")
				for _, fs := range aq.FixedSets {
					if len(fs.Parts) == 0 {
						fmt.Fprintf(b, "\t\t{Col: %q, Expr: %q},\n", fs.Col, fs.Expr)
					} else {
						fmt.Fprintf(b, "\t\t{Col: %q, Build: func(nextArg func(any) string) string { return %s }},\n", fs.Col, formatSQLPartsExpr(aq, fs.Parts))
					}
				}
				b.WriteString("\t}\n")
				fixedArg = "fixedSets"
			}
			fmt.Fprintf(b, "\tsetClause, err := runtime.AssembleSet(%s, arg.%s, da.Add)\n", fixedArg, aq.SetParamField)
			b.WriteString("\tif err != nil {\n\t\treturn \"\", nil, err\n\t}\n")
			b.WriteString("\tsb.WriteString(setClause)\n")

		case SegFilter:
			slot := aq.FilterSlots[seg.SlotIndex]
			fmt.Fprintf(b, "\tsb.WriteString(runtime.BuildWhere(arg.%s, da.Add))\n", slot.GoFieldName)

		case SegOrder:
			if len(aq.FallbackOrderParts) > 0 {
				fmt.Fprintf(b, "\tsb.WriteString(runtime.AssembleOrderBuild(arg.%s, func(nextArg func(any) string) string { return %s }, da.Add))\n", aq.OrderByParamField, formatSQLPartsExpr(aq, aq.FallbackOrderParts))
			} else {
				fmt.Fprintf(b, "\tsb.WriteString(runtime.AssembleOrder(arg.%s, %q))\n", aq.OrderByParamField, aq.FallbackOrderSQL)
			}
		}
	}

	b.WriteString("\treturn sb.String(), da.Values(), nil\n")
	b.WriteString("}\n\n")
}

func wrapErrExpr(opts *Options, methodName, errVar string) string {
	if opts.WrapErrors {
		return fmt.Sprintf("fmt.Errorf(\"query %s: %%w\", %s)", methodName, errVar)
	}
	return errVar
}

func writeUnpackParamsArg(b *bytes.Buffer, opts *Options, paramsType string) string {
	if !opts.EmitParamsStructPointers {
		return "arg"
	}
	fmt.Fprintf(b, "\tvar p %s\n", paramsType)
	b.WriteString("\tif arg != nil {\n\t\tp = *arg\n\t}\n")
	return "p"
}

func writeMainMethod(b *bytes.Buffer, aq *AnalyzedQuery, opts *Options, methodName, paramsType string) {
	qName := aq.Query.GetName()
	cmd := aq.Query.GetCmd()
	fnBuild := "build" + methodName + "SQL"

	dbParam := ""
	dbRecv := "q.db"
	if opts.EmitMethodsWithDBArgument {
		dbParam = "db DBTX, "
		dbRecv = "db"
	}

	argDecl := fmt.Sprintf("arg %s", paramsType)
	if opts.EmitParamsStructPointers {
		argDecl = fmt.Sprintf("arg *%s", paramsType)
	}

	retElem := aq.ReturnType
	if aq.ReturnKind == ReturnStruct && aq.ReturnIsPointer {
		retElem = "*" + retElem
	}

	queryMethod := "QueryContext"
	queryRowMethod := "QueryRowContext"
	execMethod := "ExecContext"
	if opts.isPGX() {
		queryMethod = "Query"
		queryRowMethod = "QueryRow"
		execMethod = "Exec"
	}

	errRet := wrapErrExpr(opts, methodName, "err")

	switch cmd {
	case ":one":
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context, %s%s) (%s, error) {\n", methodName, dbParam, argDecl, retElem)
		argPass := writeUnpackParamsArg(b, opts, paramsType)
		fmt.Fprintf(b, "\tqueryStr, queryArgs, err := %s(%s)\n", fnBuild, argPass)
		fmt.Fprintf(b, "\tif err != nil {\n\t\tvar zero %s\n\t\treturn zero, %s\n\t}\n", retElem, errRet)
		fmt.Fprintf(b, "\trow := %s.%s(ctx, queryStr, queryArgs...)\n", dbRecv, queryRowMethod)
		fmt.Fprintf(b, "\tvar i %s\n", aq.ReturnType)
		writeScanRow(b, aq, "row", "i", argPass, qName, true)
		fmt.Fprintf(b, "\tif err != nil {\n\t\tvar zero %s\n\t\treturn zero, %s\n\t}\n", retElem, errRet)
		if aq.ReturnKind == ReturnStruct && aq.ReturnIsPointer {
			b.WriteString("\treturn &i, nil\n")
		} else {
			b.WriteString("\treturn i, nil\n")
		}
		b.WriteString("}\n\n")

	case ":many":
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context, %s%s) ([]%s, error) {\n", methodName, dbParam, argDecl, retElem)
		argPass := writeUnpackParamsArg(b, opts, paramsType)
		fmt.Fprintf(b, "\tqueryStr, queryArgs, err := %s(%s)\n", fnBuild, argPass)
		fmt.Fprintf(b, "\tif err != nil {\n\t\treturn nil, %s\n\t}\n", errRet)
		fmt.Fprintf(b, "\trows, err := %s.%s(ctx, queryStr, queryArgs...)\n", dbRecv, queryMethod)
		fmt.Fprintf(b, "\tif err != nil {\n\t\treturn nil, %s\n\t}\n", errRet)
		b.WriteString("\tdefer rows.Close()\n")
		if opts.EmitEmptySlices {
			fmt.Fprintf(b, "\titems := []%s{}\n", retElem)
		} else {
			fmt.Fprintf(b, "\tvar items []%s\n", retElem)
		}
		b.WriteString("\tfor rows.Next() {\n")
		fmt.Fprintf(b, "\t\tvar i %s\n", aq.ReturnType)
		writeScanRow(b, aq, "rows", "i", argPass, qName, false)
		fmt.Fprintf(b, "\t\tif err != nil {\n\t\t\treturn nil, %s\n\t\t}\n", errRet)
		if aq.ReturnKind == ReturnStruct && aq.ReturnIsPointer {
			b.WriteString("\t\titems = append(items, &i)\n")
		} else {
			b.WriteString("\t\titems = append(items, i)\n")
		}
		b.WriteString("\t}\n")
		if !opts.isPGX() {
			fmt.Fprintf(b, "\tif err := rows.Close(); err != nil {\n\t\treturn nil, %s\n\t}\n", errRet)
		}
		fmt.Fprintf(b, "\tif err := rows.Err(); err != nil {\n\t\treturn nil, %s\n\t}\n", errRet)
		b.WriteString("\treturn items, nil\n")
		b.WriteString("}\n\n")

	case ":exec":
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context, %s%s) error {\n", methodName, dbParam, argDecl)
		argPass := writeUnpackParamsArg(b, opts, paramsType)
		fmt.Fprintf(b, "\tqueryStr, queryArgs, err := %s(%s)\n", fnBuild, argPass)
		fmt.Fprintf(b, "\tif err != nil {\n\t\treturn %s\n\t}\n", errRet)
		fmt.Fprintf(b, "\t_, err = %s.%s(ctx, queryStr, queryArgs...)\n", dbRecv, execMethod)
		if opts.WrapErrors {
			fmt.Fprintf(b, "\tif err != nil {\n\t\treturn %s\n\t}\n\treturn nil\n}\n\n", errRet)
		} else {
			b.WriteString("\treturn err\n}\n\n")
		}

	case ":execrows":
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context, %s%s) (int64, error) {\n", methodName, dbParam, argDecl)
		argPass := writeUnpackParamsArg(b, opts, paramsType)
		fmt.Fprintf(b, "\tqueryStr, queryArgs, err := %s(%s)\n", fnBuild, argPass)
		fmt.Fprintf(b, "\tif err != nil {\n\t\treturn 0, %s\n\t}\n", errRet)
		fmt.Fprintf(b, "\tresult, err := %s.%s(ctx, queryStr, queryArgs...)\n", dbRecv, execMethod)
		fmt.Fprintf(b, "\tif err != nil {\n\t\treturn 0, %s\n\t}\n", errRet)
		if opts.isPGX() {
			b.WriteString("\treturn result.RowsAffected(), nil\n}\n\n")
		} else if opts.WrapErrors {
			b.WriteString("\trowsAffected, err := result.RowsAffected()\n")
			fmt.Fprintf(b, "\tif err != nil {\n\t\treturn 0, %s\n\t}\n\treturn rowsAffected, nil\n}\n\n", errRet)
		} else {
			b.WriteString("\treturn result.RowsAffected()\n}\n\n")
		}

	case ":execresult":
		resType := "sql.Result"
		if opts.isPGX() {
			resType = "pgconn.CommandTag"
		}
		fmt.Fprintf(b, "func (q *Queries) %s(ctx context.Context, %s%s) (%s, error) {\n", methodName, dbParam, argDecl, resType)
		argPass := writeUnpackParamsArg(b, opts, paramsType)
		fmt.Fprintf(b, "\tqueryStr, queryArgs, err := %s(%s)\n", fnBuild, argPass)
		fmt.Fprintf(b, "\tif err != nil {\n\t\tvar zero %s\n\t\treturn zero, %s\n\t}\n", resType, errRet)
		if opts.WrapErrors {
			fmt.Fprintf(b, "\tres, err := %s.%s(ctx, queryStr, queryArgs...)\n", dbRecv, execMethod)
			fmt.Fprintf(b, "\tif err != nil {\n\t\tvar zero %s\n\t\treturn zero, %s\n\t}\n\treturn res, nil\n}\n\n", resType, errRet)
		} else {
			fmt.Fprintf(b, "\treturn %s.%s(ctx, queryStr, queryArgs...)\n}\n\n", dbRecv, execMethod)
		}
	}
}

type nullableScanSpec struct {
	varName    string
	varType    string
	scanDest   string
	nonNull    string
	assignStmt string
}

func hasValidFieldNullType(ti TypeInfo) bool {
	ft := ti.FieldGoType
	if strings.HasPrefix(ft, "sql.Null") || ft == "uuid.NullUUID" || ft == "pqtype.NullRawMessage" ||
		ft == "pqtype.Inet" || ft == "pqtype.CIDR" || ft == "pqtype.Macaddr" {
		return true
	}
	if ti.Kind == KindEnum && ti.Nullable && !strings.HasPrefix(ft, "*") {
		return true
	}
	if strings.HasPrefix(ft, "pgtype.Range[") {
		return true
	}
	switch ft {
	case "pgtype.Text", "pgtype.Int2", "pgtype.Int4", "pgtype.Int8",
		"pgtype.Float4", "pgtype.Float8", "pgtype.Bool", "pgtype.Numeric",
		"pgtype.Date", "pgtype.Time", "pgtype.Timestamp", "pgtype.Timestamptz",
		"pgtype.UUID", "pgtype.Interval", "pgtype.Bits", "pgtype.Uint32",
		"pgtype.Uint64", "pgtype.TID", "pgtype.Box", "pgtype.Circle",
		"pgtype.Line", "pgtype.Lseg", "pgtype.Path", "pgtype.Point",
		"pgtype.Polygon":
		return true
	}
	return false
}

func makeNullableScanSpec(varName, embVar, fieldName string, ti TypeInfo) nullableScanSpec {
	ft := ti.FieldGoType
	switch {
	case hasValidFieldNullType(ti):
		return nullableScanSpec{
			varName:    varName,
			varType:    ft,
			scanDest:   "&" + varName,
			nonNull:    varName + ".Valid",
			assignStmt: fmt.Sprintf("%s.%s = %s", embVar, fieldName, varName),
		}
	case ti.NeedsPQArray:
		if strings.HasPrefix(ft, "*") {
			sliceType := strings.TrimPrefix(ft, "*")
			return nullableScanSpec{
				varName:    varName,
				varType:    sliceType,
				scanDest:   "pq.Array(&" + varName + ")",
				nonNull:    varName + " != nil",
				assignStmt: fmt.Sprintf("if %s != nil {\n\t%s.%s = &%s\n}", varName, embVar, fieldName, varName),
			}
		}
		return nullableScanSpec{
			varName:    varName,
			varType:    ft,
			scanDest:   "pq.Array(&" + varName + ")",
			nonNull:    varName + " != nil",
			assignStmt: fmt.Sprintf("%s.%s = %s", embVar, fieldName, varName),
		}
	case ft == "json.RawMessage":
		return nullableScanSpec{
			varName:    varName,
			varType:    "[]byte",
			scanDest:   "&" + varName,
			nonNull:    varName + " != nil",
			assignStmt: fmt.Sprintf("%s.%s = %s", embVar, fieldName, varName),
		}
	case strings.HasPrefix(ft, "*") || ft == "interface{}" || ft == "any":
		return nullableScanSpec{
			varName:    varName,
			varType:    ft,
			scanDest:   "&" + varName,
			nonNull:    varName + " != nil",
			assignStmt: fmt.Sprintf("%s.%s = %s", embVar, fieldName, varName),
		}
	case ft == "[]byte" || (ti.IsArray && strings.HasPrefix(ft, "[]")) || strings.HasPrefix(ft, "pgtype.Multirange[") || ft == "pgtype.Hstore" || ft == "net.HardwareAddr":
		return nullableScanSpec{
			varName:    varName,
			varType:    ft,
			scanDest:   "&" + varName,
			nonNull:    varName + " != nil",
			assignStmt: fmt.Sprintf("%s.%s = %s", embVar, fieldName, varName),
		}
	default:
		return nullableScanSpec{
			varName:    varName,
			varType:    "*" + ft,
			scanDest:   "&" + varName,
			nonNull:    varName + " != nil",
			assignStmt: fmt.Sprintf("if %s != nil {\n\t%s.%s = *%s\n}", varName, embVar, fieldName, varName),
		}
	}
}

func writeScanRow(b *bytes.Buffer, aq *AnalyzedQuery, scannerVar, itemVar, argVar, qName string, isOne bool) {
	indent := "\t"
	if !isOne {
		indent = "\t\t"
	}

	var nullableGroups []*EmbedGroup
	nullableSpecs := map[int]nullableScanSpec{}
	groupSpecs := map[int][]nullableScanSpec{}
	for _, eg := range aq.EmbedGroups {
		if !eg.Nullable || len(eg.ColIndices) == 0 {
			continue
		}
		nullableGroups = append(nullableGroups, eg)
		embVar := fmt.Sprintf("_emb%d", eg.Index)
		specs := make([]nullableScanSpec, 0, len(eg.ColIndices))
		for k, colIdx := range eg.ColIndices {
			sc := aq.SelectCols[colIdx]
			varName := fmt.Sprintf("_e%dc%d", eg.Index, k)
			spec := makeNullableScanSpec(varName, embVar, sc.EmbedFieldName, sc.ModelFieldType)
			nullableSpecs[colIdx] = spec
			specs = append(specs, spec)
		}
		groupSpecs[eg.Index] = specs
	}

	// For non-nullable-embed columns typed *[]T under database/sql (pq.Array), pq.Array
	// cannot scan directly into **[]T; scan into a local []T and assign its address if non-nil.
	type ptrPQSpec struct {
		varName   string
		sliceType string
		target    string
	}
	ptrPQSpecs := map[int]ptrPQSpec{}
	var ptrPQOrder []int
	for _, sc := range aq.SelectCols {
		if _, isNullEmb := nullableSpecs[sc.Index]; isNullEmb {
			continue
		}
		ti := sc.Type
		if sc.EmbedGroup != nil {
			ti = sc.ModelFieldType
		}
		if ti.NeedsPQArray && strings.HasPrefix(ti.FieldGoType, "*") {
			target := itemVar
			if sc.FieldPath != "" {
				target = itemVar + "." + sc.FieldPath
			}
			ptrPQSpecs[sc.Index] = ptrPQSpec{
				varName:   fmt.Sprintf("_arr%d", sc.Index),
				sliceType: strings.TrimPrefix(ti.FieldGoType, "*"),
				target:    target,
			}
			ptrPQOrder = append(ptrPQOrder, sc.Index)
		}
	}

	// Declare local nullable scan variables for any OUTER JOIN embedded models and *[]T pq.Array columns.
	for _, eg := range nullableGroups {
		for _, spec := range groupSpecs[eg.Index] {
			fmt.Fprintf(b, "%svar %s %s\n", indent, spec.varName, spec.varType)
		}
	}
	for _, colIdx := range ptrPQOrder {
		ps := ptrPQSpecs[colIdx]
		fmt.Fprintf(b, "%svar %s %s\n", indent, ps.varName, ps.sliceType)
	}

	destFor := func(sc SelectColumn) string {
		if spec, ok := nullableSpecs[sc.Index]; ok {
			return spec.scanDest
		}
		if ps, ok := ptrPQSpecs[sc.Index]; ok {
			return "pq.Array(&" + ps.varName + ")"
		}
		return scanDestExpr(itemVar, sc)
	}

	if !aq.Directives.Select {
		dests := make([]string, len(aq.SelectCols))
		for i, sc := range aq.SelectCols {
			dests[i] = destFor(sc)
		}
		fmt.Fprintf(b, "%serr = %s.Scan(%s)\n", indent, scannerVar, strings.Join(dests, ", "))
	} else {
		selExpr := argVar + "." + aq.SelectParamField
		fmt.Fprintf(b, "%sif len(%s) == 0 {\n", indent, selExpr)
		dests := make([]string, len(aq.SelectCols))
		for i, sc := range aq.SelectCols {
			dests[i] = destFor(sc)
		}
		fmt.Fprintf(b, "%s\terr = %s.Scan(%s)\n", indent, scannerVar, strings.Join(dests, ", "))
		fmt.Fprintf(b, "%s} else {\n", indent)
		fmt.Fprintf(b, "%s\tdest := make([]any, len(%s))\n", indent, selExpr)
		fmt.Fprintf(b, "%s\tfor idx, col := range %s {\n", indent, selExpr)
		fmt.Fprintf(b, "%s\t\tswitch runtime.ColID(col) {\n", indent)
		colConstPrefix := lowerFirst(qName) + "Col"
		for _, sc := range aq.SelectCols {
			fmt.Fprintf(b, "%s\t\tcase %s%s:\n%s\t\t\tdest[idx] = %s\n", indent, colConstPrefix, sc.GoName, indent, destFor(sc))
		}
		fmt.Fprintf(b, "%s\t\t}\n", indent)
		fmt.Fprintf(b, "%s\t}\n", indent)
		fmt.Fprintf(b, "%s\terr = %s.Scan(dest...)\n", indent, scannerVar)
		fmt.Fprintf(b, "%s}\n", indent)
	}

	// Assign any local *[]T pq.Array scan variables back into the result target.
	for _, colIdx := range ptrPQOrder {
		ps := ptrPQSpecs[colIdx]
		fmt.Fprintf(b, "%sif err == nil && %s != nil {\n", indent, ps.varName)
		fmt.Fprintf(b, "%s\t%s = &%s\n", indent, ps.target, ps.varName)
		fmt.Fprintf(b, "%s}\n", indent)
	}

	// Hydrate each nullable embedded struct only if at least one column scanned non-null.
	for _, eg := range nullableGroups {
		specs := groupSpecs[eg.Index]
		checks := make([]string, len(specs))
		for k, spec := range specs {
			checks[k] = spec.nonNull
		}
		embVar := fmt.Sprintf("_emb%d", eg.Index)
		fmt.Fprintf(b, "%sif err == nil && (%s) {\n", indent, strings.Join(checks, " || "))
		fmt.Fprintf(b, "%s\tvar %s %s\n", indent, embVar, eg.ModelType)
		for _, spec := range specs {
			for _, line := range strings.Split(spec.assignStmt, "\n") {
				fmt.Fprintf(b, "%s\t%s\n", indent, line)
			}
		}
		fmt.Fprintf(b, "%s\t%s.%s = &%s\n", indent, itemVar, eg.FieldName, embVar)
		fmt.Fprintf(b, "%s}\n", indent)
	}
}

func scanDestExpr(itemVar string, sc SelectColumn) string {
	target := "&" + itemVar
	if sc.FieldPath != "" {
		target = "&" + itemVar + "." + sc.FieldPath
	}
	needsPQ := sc.Type.NeedsPQArray
	if sc.EmbedGroup != nil {
		needsPQ = sc.ModelFieldType.NeedsPQArray
	}
	if needsPQ {
		return "pq.Array(" + target + ")"
	}
	return target
}

func lowerFirst(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToLower(s[:1]) + s[1:]
}

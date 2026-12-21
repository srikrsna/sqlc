package dyn

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"github.com/sqlc-dev/plugin-sdk-go/plugin"
)

// AnalyzedQuery is the fully resolved intermediate representation of a dynamic query.
type AnalyzedQuery struct {
	Query      *plugin.Query
	Directives Directives

	// Return type matching sqlc's built-in Go generator.
	ReturnKind       ReturnKind
	ReturnType       string // e.g. "Credential", "ListCredentialsRow", "string"
	ReturnIsPointer  bool
	SelectCols       []SelectColumn
	DefaultSelectSQL string

	// Dynamic filter slots (ordered by first appearance in SQL).
	FilterSlots []*FilterSlot

	// Dynamic ORDER BY metadata (when Directives.Order is true).
	OrderCols        []OrderColumn
	OrderTables      []*ScopeTable // outermost FROM/JOIN tables (for grouped multi-table fields)
	FallbackOrderSQL string        // original "ORDER BY ..." if present, else ""

	// Dynamic UPDATE SET metadata (when Directives.Update is true).
	UpdateTable string
	UpdateCols  []UpdateColumn
	FixedSets   []FixedSetAssignment

	// Static parameters remaining after excluding dynamic filter args.
	StaticParams []StaticParam

	// SQL segments for fast zero-parse runtime query assembly.
	Segments []SQLSegment
}

type ReturnKind int

const (
	ReturnNone ReturnKind = iota
	ReturnScalar
	ReturnStruct
)

type SelectColumn struct {
	Index       int
	GoName      string // Field name in Go (e.g. "ID", "RecipientEmail", "ChangeRequestID")
	FieldPath   string // Struct field path for Scan (e.g. "ID" or "Credential.ID" if embedded)
	SQLExpr     string // Exact SQL expression from SELECT/RETURNING target list
	DBName      string // Output column alias/name
	SourceTable string // Table alias or name if simple column ref
	SourceCol   string // Original column name if simple column ref
	Type        TypeInfo
}

type OrderColumn struct {
	GoName      string
	TableAlias  string // empty if computed/output alias or single-table
	SQLExpr     string // SQL expression to emit in ORDER BY
	SourceTable string
	SourceCol   string
}

type UpdateColumn struct {
	GoName   string
	DBName   string
	SQLIdent string
	Type     TypeInfo
}

type FixedSetAssignment struct {
	Col  string // quoted SQL column identifier (matching dynSetExpr.col)
	Expr string // full "col = expr" SQL assignment
}

type ScopeTable struct {
	Alias     string // explicit alias or table/CTE name
	TableName string // underlying table or CTE name
	IsAliased bool
	Columns   []ScopeColumn
}

type ScopeColumn struct {
	GoName   string
	DBName   string
	SQLIdent string // properly qualified & quoted SQL reference
	Type     TypeInfo
}

type FilterSlot struct {
	OrigParamNum int
	ParamName    string // original sqlc.arg name (e.g. "__filter", "__creds")
	SlotKey      string // prefix-stripped name (e.g. "filter", "creds")
	GoFieldName  string // field name on DynParams (e.g. "Filter", "Creds")
	GoTypeName   string // scoped filter type name (e.g. "ListCredentialsFilter")
	FieldsVar    string // fields namespace var name (if distinct from main <Q>Fields)
	IsPrimary    bool   // true when this slot's fields live directly on <Q>Fields
	Tables       []*ScopeTable
	ExtraCols    []ScopeColumn // e.g. SELECT target aliases in HAVING
	Spans        []textSpan
}

type StaticParam struct {
	OrigNum  int
	NewNum   int
	GoName   string
	DBName   string
	Type     TypeInfo
	IsSlice  bool
	Column   *plugin.Column
}

type SegmentKind int

const (
	SegText SegmentKind = iota
	SegSelect
	SegSet
	SegFilter
	SegOrder
)

type SQLSegment struct {
	Kind      SegmentKind
	Text      string // for SegText
	SlotIndex int    // for SegFilter
}

type textSpan struct {
	Start     int
	End       int
	Kind      SegmentKind
	SlotIndex int
}

// AnalyzeQuery inspects a compiled sqlc query and returns nil, nil if the query
// does not use any dynamic directives or dynamic filter parameters.
func AnalyzeQuery(query *plugin.Query, cat *CatalogIndex, opts *Options) (*AnalyzedQuery, error) {
	if query.GetName() == "" || query.GetCmd() == "" {
		return nil, nil
	}

	dirs, err := ParseDirectives(query.GetName(), query.GetComments(), opts.FilterPrefix)
	if err != nil {
		return nil, err
	}

	paramByNum := make(map[int]*plugin.Parameter, len(query.GetParams()))
	hasCandidateFilter := false
	for _, p := range query.GetParams() {
		paramByNum[int(p.GetNumber())] = p
		col := p.GetColumn()
		if col != nil && col.GetIsNamedParam() && strings.HasPrefix(col.GetName(), dirs.FilterPrefix) {
			hasCandidateFilter = true
		}
	}

	if !dirs.HasAnyDirective && !hasCandidateFilter {
		return nil, nil
	}

	sqlText := query.GetText()
	parseRes, err := pg_query.Parse(sqlText)
	if err != nil {
		return nil, fmt.Errorf("query %q: parse SQL: %w", query.GetName(), err)
	}
	if len(parseRes.Stmts) != 1 || parseRes.Stmts[0].Stmt == nil {
		return nil, fmt.Errorf("query %q: expected 1 SQL statement, got %d", query.GetName(), len(parseRes.Stmts))
	}

	scanRes, err := pg_query.Scan(sqlText)
	if err != nil {
		return nil, fmt.Errorf("query %q: scan SQL: %w", query.GetName(), err)
	}
	tokens := filterCodeTokens(scanRes.Tokens)

	rootStmt := parseRes.Stmts[0].Stmt
	aq := &AnalyzedQuery{
		Query:      query,
		Directives: dirs,
	}

	// 1. Walk AST to find all dynamic filter ParamRefs and resolve outermost scopes.
	w := &astWalker{
		queryName:    query.GetName(),
		sql:          sqlText,
		tokens:       tokens,
		cat:          cat,
		opts:         opts,
		paramByNum:   paramByNum,
		filterPrefix: dirs.FilterPrefix,
		slotsByNum:   map[int]*FilterSlot{},
	}
	outerTables, err := w.walkRoot(rootStmt)
	if err != nil {
		return nil, err
	}
	aq.FilterSlots = w.slots

	// If no header directive and no boolean-position filter arg was actually found,
	// this is a normal static query (e.g. a non-boolean param happened to start with "__").
	if !dirs.Select && !dirs.Order && !dirs.Update && len(aq.FilterSlots) == 0 {
		return nil, nil
	}

	// Finalize filter slot naming.
	assignFilterSlotNames(aq, opts)

	var spans []textSpan
	for i, slot := range aq.FilterSlots {
		for _, sp := range slot.Spans {
			sp.Kind = SegFilter
			sp.SlotIndex = i
			spans = append(spans, sp)
		}
	}

	// 2. Resolve return type (needed for all row-returning queries, even if only filtering/ordering).
	if err := resolveReturnType(aq, cat, opts, rootStmt, sqlText, tokens); err != nil {
		return nil, err
	}

	// 3. Analyze -- dynamic: select.
	if dirs.Select {
		selSpan, err := analyzeSelect(aq, rootStmt, sqlText, tokens)
		if err != nil {
			return nil, err
		}
		spans = append(spans, selSpan)
	}

	// 4. Analyze -- dynamic: order.
	if dirs.Order {
		ordSpan, err := analyzeOrder(aq, rootStmt, outerTables, sqlText, tokens, opts)
		if err != nil {
			return nil, err
		}
		spans = append(spans, ordSpan)
	}

	// 5. Analyze -- dynamic: update / update(*).
	if dirs.Update {
		setSpan, err := analyzeUpdate(aq, rootStmt, cat, opts, sqlText, tokens)
		if err != nil {
			return nil, err
		}
		spans = append(spans, setSpan)
	}

	// 6. Build SQL segments and compact static parameters.
	if err := buildSegmentsAndParams(aq, sqlText, tokens, spans, paramByNum, cat, opts); err != nil {
		return nil, err
	}

	return aq, nil
}

func assignFilterSlotNames(aq *AnalyzedQuery, opts *Options) {
	qName := aq.Query.GetName()
	singleSlot := len(aq.FilterSlots) == 1
	usedFields := map[string]int{}

	for _, slot := range aq.FilterSlots {
		stripped := slot.SlotKey
		if singleSlot && (strings.EqualFold(stripped, "filter") || strings.EqualFold(stripped, "where")) {
			slot.GoFieldName = "Filter"
			slot.GoTypeName = qName + "Filter"
			slot.IsPrimary = true
			continue
		}
		field := StructName(stripped, opts)
		if field == "" {
			field = "Filter"
		}
		usedFields[field]++
		if usedFields[field] > 1 {
			field = fmt.Sprintf("%s%d", field, usedFields[field])
		}
		slot.GoFieldName = field
		typeName := qName + field + "Filter"
		if strings.HasSuffix(field, "Filter") {
			typeName = qName + field
		}
		slot.GoTypeName = typeName
		if singleSlot && !aq.Directives.Select && !aq.Directives.Order && !aq.Directives.Update {
			slot.IsPrimary = true
		} else {
			slot.FieldsVar = qName + field + "Fields"
		}
	}

	// If there is exactly 1 filter slot and its tables match the outermost statement (or no other primary exists),
	// mark it primary when its stripped name is "filter" or when it's the only filter and not in a nested CTE/subquery.
	if singleSlot && !aq.FilterSlots[0].IsPrimary {
		slot := aq.FilterSlots[0]
		// If stripped name isn't "filter", keep GoFieldName as e.g. Creds, GoTypeName as <Q>CredsFilter,
		// and still allow a dedicated <Q>CredsFields (or share <Q>Fields when it's the sole scope).
		if slot.FieldsVar == "" {
			slot.FieldsVar = qName + slot.GoFieldName + "Fields"
		}
	}
}

func sameScopeTables(a, b []*ScopeTable) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	for i := range a {
		if a[i].Alias != b[i].Alias || a[i].TableName != b[i].TableName {
			return false
		}
	}
	return true
}

type astWalker struct {
	queryName    string
	sql          string
	tokens       []*pg_query.ScanToken
	cat          *CatalogIndex
	opts         *Options
	paramByNum   map[int]*plugin.Parameter
	filterPrefix string
	slotsByNum   map[int]*FilterSlot
	slots        []*FilterSlot
}

func (w *astWalker) walkRoot(stmt *pg_query.Node) ([]*ScopeTable, error) {
	ctes := map[string]*ScopeTable{}
	switch n := stmt.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		return w.walkSelectStmt(n.SelectStmt, ctes)
	case *pg_query.Node_UpdateStmt:
		return w.walkUpdateStmt(n.UpdateStmt, ctes)
	case *pg_query.Node_DeleteStmt:
		return w.walkDeleteStmt(n.DeleteStmt, ctes)
	case *pg_query.Node_InsertStmt:
		return w.walkInsertStmt(n.InsertStmt, ctes)
	default:
		return nil, fmt.Errorf("query %q: unsupported statement type %T", w.queryName, stmt.GetNode())
	}
}

func (w *astWalker) walkWithClause(wc *pg_query.WithClause, parentCTEs map[string]*ScopeTable) (map[string]*ScopeTable, error) {
	ctes := make(map[string]*ScopeTable, len(parentCTEs))
	for k, v := range parentCTEs {
		ctes[k] = v
	}
	if wc == nil {
		return ctes, nil
	}
	for _, item := range wc.Ctes {
		cte := item.GetCommonTableExpr()
		if cte == nil || cte.Ctequery == nil {
			continue
		}
		if wc.Recursive {
			// For recursive CTEs, resolve base term columns first so the recursive term can reference the CTE.
			if sel := cte.Ctequery.GetSelectStmt(); sel != nil && sel.Op != pg_query.SetOperation_SETOP_NONE && sel.Larg != nil {
				baseTables, err := w.walkSelectStmt(sel.Larg, ctes)
				if err != nil {
					return nil, err
				}
				cteTbl := w.buildCTETable(cte, sel.Larg, baseTables)
				ctes[cte.Ctename] = cteTbl
				if sel.Rarg != nil {
					if _, err := w.walkSelectStmt(sel.Rarg, ctes); err != nil {
						return nil, err
					}
				}
				continue
			}
		}
		innerTables, err := w.walkCTEQuery(cte.Ctequery, ctes)
		if err != nil {
			return nil, err
		}
		if sel := cte.Ctequery.GetSelectStmt(); sel != nil {
			ctes[cte.Ctename] = w.buildCTETable(cte, sel, innerTables)
		}
	}
	return ctes, nil
}

func (w *astWalker) walkCTEQuery(node *pg_query.Node, ctes map[string]*ScopeTable) ([]*ScopeTable, error) {
	switch n := node.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		return w.walkSelectStmt(n.SelectStmt, ctes)
	case *pg_query.Node_UpdateStmt:
		return w.walkUpdateStmt(n.UpdateStmt, ctes)
	case *pg_query.Node_DeleteStmt:
		return w.walkDeleteStmt(n.DeleteStmt, ctes)
	case *pg_query.Node_InsertStmt:
		return w.walkInsertStmt(n.InsertStmt, ctes)
	default:
		return nil, nil
	}
}

func (w *astWalker) buildCTETable(cte *pg_query.CommonTableExpr, sel *pg_query.SelectStmt, fromTables []*ScopeTable) *ScopeTable {
	tbl := &ScopeTable{
		Alias:     cte.Ctename,
		TableName: cte.Ctename,
	}
	if sel.Op != pg_query.SetOperation_SETOP_NONE && sel.Larg != nil {
		sel = sel.Larg
	}
	var explicitAliases []string
	for _, cn := range cte.Aliascolnames {
		if s := cn.GetString_(); s != nil {
			explicitAliases = append(explicitAliases, s.Sval)
		}
	}
	cols := w.resolveTargetColumns(sel.TargetList, fromTables)
	for i, c := range cols {
		name := c.DBName
		if i < len(explicitAliases) && explicitAliases[i] != "" {
			name = explicitAliases[i]
		}
		tbl.Columns = append(tbl.Columns, ScopeColumn{
			GoName:   StructName(name, w.opts),
			DBName:   name,
			SQLIdent: quotePGIdent(name),
			Type:     c.Type,
		})
	}
	return tbl
}

func (w *astWalker) walkSelectStmt(sel *pg_query.SelectStmt, parentCTEs map[string]*ScopeTable) ([]*ScopeTable, error) {
	if sel == nil {
		return nil, nil
	}
	ctes, err := w.walkWithClause(sel.WithClause, parentCTEs)
	if err != nil {
		return nil, err
	}
	if sel.Op != pg_query.SetOperation_SETOP_NONE {
		leftTables, err := w.walkSelectStmt(sel.Larg, ctes)
		if err != nil {
			return nil, err
		}
		if _, err := w.walkSelectStmt(sel.Rarg, ctes); err != nil {
			return nil, err
		}
		return leftTables, nil
	}

	var scope []*ScopeTable
	for _, fromItem := range sel.FromClause {
		tbls, err := w.collectFromNode(fromItem, ctes)
		if err != nil {
			return nil, err
		}
		scope = append(scope, tbls...)
	}

	// Qualify SQL identifiers based on whether this scope has multiple tables or explicit aliases.
	scope = qualifyScopeTables(scope)

	// Walk target list (may contain scalar subqueries with filters).
	for _, t := range sel.TargetList {
		if err := w.walkExpr(t, scope, nil, ctes, false, nil); err != nil {
			return nil, err
		}
	}

	// Walk WHERE clause in boolean position.
	if sel.WhereClause != nil {
		if err := w.walkExpr(sel.WhereClause, scope, nil, ctes, true, nil); err != nil {
			return nil, err
		}
	}

	// Walk HAVING clause in boolean position (also exposing target list aliases/expressions!).
	if sel.HavingClause != nil {
		extraCols := w.resolveHavingExtras(sel.TargetList, scope)
		if err := w.walkExpr(sel.HavingClause, scope, extraCols, ctes, true, nil); err != nil {
			return nil, err
		}
	}

	return scope, nil
}

func (w *astWalker) walkUpdateStmt(upd *pg_query.UpdateStmt, parentCTEs map[string]*ScopeTable) ([]*ScopeTable, error) {
	ctes, err := w.walkWithClause(upd.WithClause, parentCTEs)
	if err != nil {
		return nil, err
	}
	var scope []*ScopeTable
	if upd.Relation != nil {
		if tbl := w.tableFromRangeVar(upd.Relation, ctes); tbl != nil {
			scope = append(scope, tbl)
		}
	}
	for _, fromItem := range upd.FromClause {
		tbls, err := w.collectFromNode(fromItem, ctes)
		if err != nil {
			return nil, err
		}
		scope = append(scope, tbls...)
	}
	scope = qualifyScopeTables(scope)

	for _, t := range upd.TargetList {
		if err := w.walkExpr(t, scope, nil, ctes, false, nil); err != nil {
			return nil, err
		}
	}
	if upd.WhereClause != nil {
		if err := w.walkExpr(upd.WhereClause, scope, nil, ctes, true, nil); err != nil {
			return nil, err
		}
	}
	return scope, nil
}

func (w *astWalker) walkDeleteStmt(del *pg_query.DeleteStmt, parentCTEs map[string]*ScopeTable) ([]*ScopeTable, error) {
	ctes, err := w.walkWithClause(del.WithClause, parentCTEs)
	if err != nil {
		return nil, err
	}
	var scope []*ScopeTable
	if del.Relation != nil {
		if tbl := w.tableFromRangeVar(del.Relation, ctes); tbl != nil {
			scope = append(scope, tbl)
		}
	}
	for _, u := range del.UsingClause {
		tbls, err := w.collectFromNode(u, ctes)
		if err != nil {
			return nil, err
		}
		scope = append(scope, tbls...)
	}
	scope = qualifyScopeTables(scope)

	if del.WhereClause != nil {
		if err := w.walkExpr(del.WhereClause, scope, nil, ctes, true, nil); err != nil {
			return nil, err
		}
	}
	return scope, nil
}

func (w *astWalker) walkInsertStmt(ins *pg_query.InsertStmt, parentCTEs map[string]*ScopeTable) ([]*ScopeTable, error) {
	ctes, err := w.walkWithClause(ins.WithClause, parentCTEs)
	if err != nil {
		return nil, err
	}
	if ins.SelectStmt != nil {
		if sel := ins.SelectStmt.GetSelectStmt(); sel != nil {
			if _, err := w.walkSelectStmt(sel, ctes); err != nil {
				return nil, err
			}
		}
	}
	var scope []*ScopeTable
	if ins.Relation != nil {
		if tbl := w.tableFromRangeVar(ins.Relation, ctes); tbl != nil {
			scope = append(scope, tbl)
		}
	}
	return qualifyScopeTables(scope), nil
}

func (w *astWalker) collectFromNode(node *pg_query.Node, ctes map[string]*ScopeTable) ([]*ScopeTable, error) {
	if node == nil {
		return nil, nil
	}
	switch n := node.GetNode().(type) {
	case *pg_query.Node_RangeVar:
		if tbl := w.tableFromRangeVar(n.RangeVar, ctes); tbl != nil {
			return []*ScopeTable{tbl}, nil
		}
		return nil, nil

	case *pg_query.Node_JoinExpr:
		left, err := w.collectFromNode(n.JoinExpr.Larg, ctes)
		if err != nil {
			return nil, err
		}
		right, err := w.collectFromNode(n.JoinExpr.Rarg, ctes)
		if err != nil {
			return nil, err
		}
		switch n.JoinExpr.Jointype {
		case pg_query.JoinType_JOIN_LEFT:
			right = markScopeTablesNullable(right)
		case pg_query.JoinType_JOIN_RIGHT:
			left = markScopeTablesNullable(left)
		case pg_query.JoinType_JOIN_FULL:
			left = markScopeTablesNullable(left)
			right = markScopeTablesNullable(right)
		}
		combined := append(left, right...)
		if n.JoinExpr.Quals != nil {
			if err := w.walkExpr(n.JoinExpr.Quals, qualifyScopeTables(combined), nil, ctes, true, nil); err != nil {
				return nil, err
			}
		}
		return combined, nil

	case *pg_query.Node_RangeSubselect:
		if n.RangeSubselect.Subquery == nil {
			return nil, nil
		}
		subSel := n.RangeSubselect.Subquery.GetSelectStmt()
		if subSel == nil {
			return nil, nil
		}
		innerScope, err := w.walkSelectStmt(subSel, ctes)
		if err != nil {
			return nil, err
		}
		alias := "sub"
		if n.RangeSubselect.Alias != nil && n.RangeSubselect.Alias.Aliasname != "" {
			alias = n.RangeSubselect.Alias.Aliasname
		}
		subTbl := &ScopeTable{
			Alias:     alias,
			TableName: alias,
			IsAliased: true,
		}
		cols := w.resolveTargetColumns(subSel.TargetList, innerScope)
		for _, c := range cols {
			subTbl.Columns = append(subTbl.Columns, ScopeColumn{
				GoName:   StructName(c.DBName, w.opts),
				DBName:   c.DBName,
				SQLIdent: quotePGIdent(c.DBName),
				Type:     c.Type,
			})
		}
		return []*ScopeTable{subTbl}, nil
	}
	return nil, nil
}

func (w *astWalker) tableFromRangeVar(rv *pg_query.RangeVar, ctes map[string]*ScopeTable) *ScopeTable {
	if rv == nil {
		return nil
	}
	alias := rv.Relname
	isAliased := false
	if rv.Alias != nil && rv.Alias.Aliasname != "" {
		alias = rv.Alias.Aliasname
		isAliased = true
	}
	if rv.Schemaname == "" {
		if cte, ok := ctes[rv.Relname]; ok {
			cp := &ScopeTable{
				Alias:     alias,
				TableName: cte.TableName,
				IsAliased: isAliased,
				Columns:   make([]ScopeColumn, len(cte.Columns)),
			}
			copy(cp.Columns, cte.Columns)
			return cp
		}
	}
	tbl := w.cat.FindTable(rv.Schemaname, rv.Relname)
	if tbl == nil {
		return nil
	}
	st := &ScopeTable{
		Alias:     alias,
		TableName: rv.Relname,
		IsAliased: isAliased,
	}
	for _, col := range tbl.GetColumns() {
		ti := w.cat.ResolveColumnType(col, w.opts)
		st.Columns = append(st.Columns, ScopeColumn{
			GoName:   StructName(col.GetName(), w.opts),
			DBName:   col.GetName(),
			SQLIdent: quotePGIdent(col.GetName()),
			Type:     ti,
		})
	}
	return st
}

func markScopeTablesNullable(in []*ScopeTable) []*ScopeTable {
	out := make([]*ScopeTable, len(in))
	for i, st := range in {
		cp := &ScopeTable{
			Alias:     st.Alias,
			TableName: st.TableName,
			IsAliased: st.IsAliased,
			Columns:   make([]ScopeColumn, len(st.Columns)),
		}
		for j, col := range st.Columns {
			col.Type.Nullable = true
			cp.Columns[j] = col
		}
		out[i] = cp
	}
	return out
}

func qualifyScopeTables(in []*ScopeTable) []*ScopeTable {
	multi := len(in) > 1
	out := make([]*ScopeTable, len(in))
	for i, st := range in {
		cp := &ScopeTable{
			Alias:     st.Alias,
			TableName: st.TableName,
			IsAliased: st.IsAliased,
			Columns:   make([]ScopeColumn, len(st.Columns)),
		}
		for j, col := range st.Columns {
			c := col
			if multi || st.IsAliased {
				c.SQLIdent = quotePGIdent(st.Alias) + "." + quotePGIdent(col.DBName)
			} else {
				c.SQLIdent = quotePGIdent(col.DBName)
			}
			cp.Columns[j] = c
		}
		out[i] = cp
	}
	return out
}

func (w *astWalker) resolveTargetColumns(targets []*pg_query.Node, fromTables []*ScopeTable) []ScopeColumn {
	var cols []ScopeColumn
	for idx, item := range targets {
		rt := item.GetResTarget()
		if rt == nil || rt.Val == nil {
			continue
		}
		// Handle ColumnRef (including table.* if unexpanded inside CTE/subquery).
		if cr := rt.Val.GetColumnRef(); cr != nil {
			if hasStarField(cr) {
				prefix := starPrefix(cr)
				for _, st := range fromTables {
					if prefix != "" && st.Alias != prefix && st.TableName != prefix {
						continue
					}
					cols = append(cols, st.Columns...)
				}
				continue
			}
			tblName, colName := splitColumnRef(cr)
			if sc, ok := lookupScopeColumn(fromTables, tblName, colName); ok {
				outName := colName
				if rt.Name != "" {
					outName = rt.Name
				}
				cols = append(cols, ScopeColumn{
					GoName:   StructName(outName, w.opts),
					DBName:   outName,
					SQLIdent: sc.SQLIdent,
					Type:     sc.Type,
				})
				continue
			}
		}

		// Fallback for computed expressions (aggregates, casts, etc.).
		outName := rt.Name
		if outName == "" {
			if fc := rt.Val.GetFuncCall(); fc != nil && len(fc.Funcname) > 0 {
				if s := fc.Funcname[len(fc.Funcname)-1].GetString_(); s != nil {
					outName = s.Sval
				}
			}
		}
		if outName == "" {
			outName = fmt.Sprintf("column_%d", idx+1)
		}
		ti := w.inferExprType(rt.Val, fromTables)
		cols = append(cols, ScopeColumn{
			GoName:   StructName(outName, w.opts),
			DBName:   outName,
			SQLIdent: quotePGIdent(outName),
			Type:     ti,
		})
	}
	return cols
}

func (w *astWalker) resolveHavingExtras(targets []*pg_query.Node, fromTables []*ScopeTable) []ScopeColumn {
	var extras []ScopeColumn
	for _, item := range targets {
		rt := item.GetResTarget()
		if rt == nil || rt.Val == nil || rt.Name == "" {
			continue
		}
		// Only add computed/aggregate expressions (not plain table columns already in fromTables).
		if cr := rt.Val.GetColumnRef(); cr != nil {
			tblName, colName := splitColumnRef(cr)
			if _, ok := lookupScopeColumn(fromTables, tblName, colName); ok && rt.Name == colName {
				continue
			}
		}
		exprSQL := w.deparseNodeOrAlias(rt.Val, rt.Name)
		ti := w.inferExprType(rt.Val, fromTables)
		extras = append(extras, ScopeColumn{
			GoName:   StructName(rt.Name, w.opts),
			DBName:   rt.Name,
			SQLIdent: exprSQL,
			Type:     ti,
		})
	}
	return extras
}

func (w *astWalker) deparseNodeOrAlias(node *pg_query.Node, fallback string) string {
	// Deparse the aggregate/expression node via pg_query so HAVING uses valid SQL
	// (PostgreSQL does not allow SELECT aliases in HAVING!).
	res, err := pg_query.Deparse(&pg_query.ParseResult{
		Stmts: []*pg_query.RawStmt{{
			Stmt: &pg_query.Node{Node: &pg_query.Node_SelectStmt{
				SelectStmt: &pg_query.SelectStmt{
					TargetList: []*pg_query.Node{{
						Node: &pg_query.Node_ResTarget{
							ResTarget: &pg_query.ResTarget{Val: node},
						},
					}},
				},
			}},
		}},
	})
	if err == nil {
		trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(res), "SELECT "))
		if trimmed != "" {
			return trimmed
		}
	}
	return quotePGIdent(fallback)
}

func (w *astWalker) inferExprType(node *pg_query.Node, fromTables []*ScopeTable) TypeInfo {
	if node == nil {
		return TypeInfo{FieldGoType: "any", BaseGoType: "any", Kind: KindOther}
	}
	switch n := node.GetNode().(type) {
	case *pg_query.Node_ColumnRef:
		tbl, col := splitColumnRef(n.ColumnRef)
		if sc, ok := lookupScopeColumn(fromTables, tbl, col); ok {
			return sc.Type
		}
	case *pg_query.Node_TypeCast:
		if n.TypeCast.TypeName != nil && len(n.TypeCast.TypeName.Names) > 0 {
			var parts []string
			for _, p := range n.TypeCast.TypeName.Names {
				if s := p.GetString_(); s != nil {
					parts = append(parts, s.Sval)
				}
			}
			pgName := strings.Join(parts, ".")
			isArr := len(n.TypeCast.TypeName.ArrayBounds) > 0
			return w.cat.ResolveColumnType(&plugin.Column{
				NotNull: true,
				IsArray: isArr,
				Type:    &plugin.Identifier{Name: pgName},
			}, w.opts)
		}
	case *pg_query.Node_FuncCall:
		if len(n.FuncCall.Funcname) > 0 {
			fn := strings.ToLower(n.FuncCall.Funcname[len(n.FuncCall.Funcname)-1].GetString_().GetSval())
			switch fn {
			case "count":
				return TypeInfo{FieldGoType: "int64", BaseGoType: "int64", PGType: "int8", Kind: KindInt}
			case "sum":
				return TypeInfo{FieldGoType: "int64", BaseGoType: "int64", PGType: "int8", Kind: KindInt}
			case "string_agg", "concat", "lower", "upper", "trim", "coalesce":
				if fn == "coalesce" && len(n.FuncCall.Args) > 0 {
					return w.inferExprType(n.FuncCall.Args[0], fromTables)
				}
				return TypeInfo{FieldGoType: "string", BaseGoType: "string", PGType: "text", Kind: KindText}
			case "bool_and", "bool_or":
				return TypeInfo{FieldGoType: "bool", BaseGoType: "bool", PGType: "bool", Kind: KindBool}
			}
		}
	case *pg_query.Node_AConst:
		switch n.AConst.GetVal().(type) {
		case *pg_query.A_Const_Ival:
			return TypeInfo{FieldGoType: "int64", BaseGoType: "int64", PGType: "int8", Kind: KindInt}
		case *pg_query.A_Const_Sval:
			return TypeInfo{FieldGoType: "string", BaseGoType: "string", PGType: "text", Kind: KindText}
		case *pg_query.A_Const_Boolval:
			return TypeInfo{FieldGoType: "bool", BaseGoType: "bool", PGType: "bool", Kind: KindBool}
		}
	}
	return TypeInfo{FieldGoType: "int64", BaseGoType: "int64", PGType: "int8", Kind: KindInt}
}

func (w *astWalker) walkExpr(node *pg_query.Node, scope []*ScopeTable, extraCols []ScopeColumn, ctes map[string]*ScopeTable, inBoolPos bool, boolCastNode *pg_query.TypeCast) error {
	if node == nil {
		return nil
	}
	switch n := node.GetNode().(type) {
	case *pg_query.Node_BoolExpr:
		for _, arg := range n.BoolExpr.Args {
			if err := w.walkExpr(arg, scope, extraCols, ctes, inBoolPos, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_TypeCast:
		if inBoolPos && isBoolTypeName(n.TypeCast.TypeName) {
			return w.walkExpr(n.TypeCast.Arg, scope, extraCols, ctes, true, n.TypeCast)
		}
		return w.walkExpr(n.TypeCast.Arg, scope, extraCols, ctes, false, nil)

	case *pg_query.Node_ParamRef:
		if !inBoolPos {
			return nil
		}
		p := w.paramByNum[int(n.ParamRef.Number)]
		if p == nil || p.GetColumn() == nil || !p.GetColumn().GetIsNamedParam() {
			return nil
		}
		name := p.GetColumn().GetName()
		if !strings.HasPrefix(name, w.filterPrefix) {
			return nil
		}
		stripped := strings.TrimPrefix(name, w.filterPrefix)
		if stripped == "" {
			return fmt.Errorf("query %q: filter parameter %q must have a name after prefix %q", w.queryName, name, w.filterPrefix)
		}
		sp, err := w.findParamSpan(n.ParamRef, boolCastNode)
		if err != nil {
			return err
		}
		if existing, ok := w.slotsByNum[int(n.ParamRef.Number)]; ok {
			existing.Spans = append(existing.Spans, sp)
			return nil
		}
		slot := &FilterSlot{
			OrigParamNum: int(n.ParamRef.Number),
			ParamName:    name,
			SlotKey:      stripped,
			Tables:       scope,
			ExtraCols:    extraCols,
			Spans:        []textSpan{sp},
		}
		w.slotsByNum[int(n.ParamRef.Number)] = slot
		w.slots = append(w.slots, slot)
		return nil

	case *pg_query.Node_SubLink:
		if n.SubLink.Testexpr != nil {
			if err := w.walkExpr(n.SubLink.Testexpr, scope, extraCols, ctes, false, nil); err != nil {
				return err
			}
		}
		if n.SubLink.Subselect != nil {
			if sel := n.SubLink.Subselect.GetSelectStmt(); sel != nil {
				if _, err := w.walkSelectStmt(sel, ctes); err != nil {
					return err
				}
			}
		}

	case *pg_query.Node_AExpr:
		if err := w.walkExpr(n.AExpr.Lexpr, scope, extraCols, ctes, false, nil); err != nil {
			return err
		}
		if err := w.walkExpr(n.AExpr.Rexpr, scope, extraCols, ctes, false, nil); err != nil {
			return err
		}

	case *pg_query.Node_FuncCall:
		for _, arg := range n.FuncCall.Args {
			if err := w.walkExpr(arg, scope, extraCols, ctes, false, nil); err != nil {
				return err
			}
		}
		if n.FuncCall.AggFilter != nil {
			if err := w.walkExpr(n.FuncCall.AggFilter, scope, extraCols, ctes, true, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_ResTarget:
		return w.walkExpr(n.ResTarget.Val, scope, extraCols, ctes, false, nil)

	case *pg_query.Node_CaseExpr:
		if err := w.walkExpr(n.CaseExpr.Arg, scope, extraCols, ctes, false, nil); err != nil {
			return err
		}
		for _, a := range n.CaseExpr.Args {
			if cw := a.GetCaseWhen(); cw != nil {
				if err := w.walkExpr(cw.Expr, scope, extraCols, ctes, n.CaseExpr.Arg == nil, nil); err != nil {
					return err
				}
				if err := w.walkExpr(cw.Result, scope, extraCols, ctes, false, nil); err != nil {
					return err
				}
			}
		}
		if err := w.walkExpr(n.CaseExpr.Defresult, scope, extraCols, ctes, false, nil); err != nil {
			return err
		}

	case *pg_query.Node_CoalesceExpr:
		for _, arg := range n.CoalesceExpr.Args {
			if err := w.walkExpr(arg, scope, extraCols, ctes, false, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_NullTest:
		return w.walkExpr(n.NullTest.Arg, scope, extraCols, ctes, false, nil)

	case *pg_query.Node_BooleanTest:
		return w.walkExpr(n.BooleanTest.Arg, scope, extraCols, ctes, true, nil)
	}
	return nil
}

func (w *astWalker) findParamSpan(pr *pg_query.ParamRef, boolCast *pg_query.TypeCast) (textSpan, error) {
	loc := int(pr.Location)
	tokIdx := -1
	for i, tok := range w.tokens {
		if tok.Token == pg_query.Token_PARAM && int(tok.Start) == loc {
			tokIdx = i
			break
		}
	}
	if tokIdx == -1 {
		return textSpan{}, fmt.Errorf("query %q: could not locate $%d at offset %d", w.queryName, pr.Number, loc)
	}
	start := int(w.tokens[tokIdx].Start)
	end := int(w.tokens[tokIdx].End)

	if boolCast != nil {
		// Case 1: $N::bool or $N::pg_catalog.bool
		if tokIdx+2 < len(w.tokens) && w.tokens[tokIdx+1].Token == pg_query.Token_TYPECAST {
			j := tokIdx + 2
			// Optional schema qualifier (e.g. pg_catalog.bool)
			if j+2 < len(w.tokens) && w.tokens[j+1].Token == pg_query.Token_ASCII_46 {
				j += 2
			}
			end = int(w.tokens[j].End)
		} else if tokIdx >= 2 &&
			w.tokens[tokIdx-1].Token == pg_query.Token_ASCII_40 &&
			strings.EqualFold(w.sql[w.tokens[tokIdx-2].Start:w.tokens[tokIdx-2].End], "CAST") {
			// Case 2: CAST($N AS bool)
			start = int(w.tokens[tokIdx-2].Start)
			depth := 1
			for j := tokIdx; j < len(w.tokens); j++ {
				if w.tokens[j].Token == pg_query.Token_ASCII_40 {
					depth++
				} else if w.tokens[j].Token == pg_query.Token_ASCII_41 {
					depth--
					if depth == 0 {
						end = int(w.tokens[j].End)
						break
					}
				}
			}
		}
	}

	return textSpan{Start: start, End: end}, nil
}

func isBoolTypeName(tn *pg_query.TypeName) bool {
	if tn == nil || len(tn.Names) == 0 || len(tn.ArrayBounds) > 0 {
		return false
	}
	last := strings.ToLower(tn.Names[len(tn.Names)-1].GetString_().GetSval())
	return last == "bool" || last == "boolean"
}

func resolveReturnType(aq *AnalyzedQuery, cat *CatalogIndex, opts *Options, rootStmt *pg_query.Node, sqlText string, tokens []*pg_query.ScanToken) error {
	cmd := aq.Query.GetCmd()
	if cmd != ":one" && cmd != ":many" {
		aq.ReturnKind = ReturnNone
		return nil
	}
	cols := aq.Query.GetColumns()
	if len(cols) == 0 {
		aq.ReturnKind = ReturnNone
		return nil
	}

	// Extract target list SQL expressions if available (needed for SelectColumn metadata).
	targetExprs, targetNodes := extractTargetListInfo(rootStmt, sqlText, tokens)

	// Single non-embedded column -> scalar return (matches sqlc result.go:270).
	if len(cols) == 1 && cols[0].GetEmbedTable() == nil {
		c := cols[0]
		ti := cat.ResolveColumnType(c, opts)
		aq.ReturnKind = ReturnScalar
		aq.ReturnType = ti.FieldGoType
		expr := ""
		if len(targetExprs) == 1 {
			expr = targetExprs[0]
		} else {
			expr = quotePGIdent(ColumnName(c, 0))
		}
		srcTbl, srcCol := targetSourceRef(targetNodes, 0)
		aq.SelectCols = []SelectColumn{{
			Index:       0,
			GoName:      StructName(ColumnName(c, 0), opts),
			FieldPath:   "",
			SQLExpr:     expr,
			DBName:      ColumnName(c, 0),
			SourceTable: srcTbl,
			SourceCol:   srcCol,
			Type:        ti,
		}}
		return nil
	}

	aq.ReturnKind = ReturnStruct
	aq.ReturnIsPointer = opts.EmitResultStructPointers

	// Check if built-in sqlc reuses a model struct.
	if ms := cat.MatchModelStruct(cols, opts); ms != nil {
		aq.ReturnType = ms.Name
		for i, f := range ms.Fields {
			expr := ""
			if i < len(targetExprs) {
				expr = targetExprs[i]
			} else {
				expr = quotePGIdent(f.DBName)
			}
			srcTbl, srcCol := targetSourceRef(targetNodes, i)
			if srcCol == "" {
				srcCol = f.DBName
			}
			aq.SelectCols = append(aq.SelectCols, SelectColumn{
				Index:       i,
				GoName:      f.Name,
				FieldPath:   f.Name,
				SQLExpr:     expr,
				DBName:      f.DBName,
				SourceTable: srcTbl,
				SourceCol:   srcCol,
				Type:        cat.ResolveColumnType(cols[i], opts),
			})
		}
		return nil
	}

	// Otherwise built-in sqlc generates <QueryName>Row.
	aq.ReturnType = aq.Query.GetName() + "Row"
	seen := map[string]int{}
	embedIdx := map[string]int{} // tracks how many columns of an embed_table we've matched
	for i, c := range cols {
		ti := cat.ResolveColumnType(c, opts)
		expr := ""
		if i < len(targetExprs) {
			expr = targetExprs[i]
		} else {
			expr = quotePGIdent(ColumnName(c, i))
		}
		srcTbl, srcCol := targetSourceRef(targetNodes, i)

		if emb := c.GetEmbedTable(); emb != nil {
			ms := cat.FindModel(emb)
			if ms != nil {
				embKey := emb.GetSchema() + "." + emb.GetName()
				subIdx := embedIdx[embKey]
				embedIdx[embKey] = subIdx + 1
				if subIdx < len(ms.Fields) {
					mf := ms.Fields[subIdx]
					goName := ms.Name + mf.Name
					aq.SelectCols = append(aq.SelectCols, SelectColumn{
						Index:       i,
						GoName:      goName,
						FieldPath:   ms.Name + "." + mf.Name,
						SQLExpr:     expr,
						DBName:      mf.DBName,
						SourceTable: srcTbl,
						SourceCol:   mf.DBName,
						Type:        ti,
					})
					continue
				}
			}
		}

		colName := ColumnName(c, i)
		baseField := StructName(colName, opts)
		seen[baseField]++
		fieldName := baseField
		if seen[baseField] > 1 {
			fieldName = fmt.Sprintf("%s_%d", baseField, seen[baseField])
		}
		aq.SelectCols = append(aq.SelectCols, SelectColumn{
			Index:       i,
			GoName:      fieldName,
			FieldPath:   fieldName,
			SQLExpr:     expr,
			DBName:      colName,
			SourceTable: srcTbl,
			SourceCol:   srcCol,
			Type:        ti,
		})
	}
	return nil
}

func analyzeSelect(aq *AnalyzedQuery, rootStmt *pg_query.Node, sqlText string, tokens []*pg_query.ScanToken) (textSpan, error) {
	if aq.ReturnKind == ReturnNone || len(aq.SelectCols) == 0 {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: select requires a row-returning query (:one or :many)", aq.Query.GetName())
	}

	start, end, exprs, err := findTargetListSpan(rootStmt, sqlText, tokens)
	if err != nil {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: select: %w", aq.Query.GetName(), err)
	}
	if len(exprs) != len(aq.SelectCols) {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: select: found %d SQL expressions but %d output columns", aq.Query.GetName(), len(exprs), len(aq.SelectCols))
	}
	for i := range exprs {
		aq.SelectCols[i].SQLExpr = exprs[i]
	}
	aq.DefaultSelectSQL = strings.TrimSpace(sqlText[start:end])
	return textSpan{Start: start, End: end, Kind: SegSelect}, nil
}

func analyzeOrder(aq *AnalyzedQuery, rootStmt *pg_query.Node, outerTables []*ScopeTable, sqlText string, tokens []*pg_query.ScanToken, opts *Options) (textSpan, error) {
	if rootStmt.GetSelectStmt() == nil {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: order is only supported on SELECT queries", aq.Query.GetName())
	}

	aq.OrderTables = outerTables
	seenExpr := map[string]struct{}{}
	multiTable := len(outerTables) > 1

	for _, st := range outerTables {
		for _, col := range st.Columns {
			tblAlias := ""
			if multiTable {
				tblAlias = st.Alias
			}
			aq.OrderCols = append(aq.OrderCols, OrderColumn{
				GoName:      col.GoName,
				TableAlias:  tblAlias,
				SQLExpr:     col.SQLIdent,
				SourceTable: st.Alias,
				SourceCol:   col.DBName,
			})
			seenExpr[col.SQLIdent] = struct{}{}
			seenExpr[col.DBName] = struct{}{}
		}
	}

	// Also expose computed / aliased SELECT output columns for ordering (e.g. count(*) AS credential_count).
	for _, sc := range aq.SelectCols {
		if _, ok := seenExpr[sc.DBName]; ok {
			continue
		}
		if sc.SourceCol != "" {
			if _, ok := seenExpr[sc.SourceCol]; ok {
				continue
			}
		}
		aq.OrderCols = append(aq.OrderCols, OrderColumn{
			GoName:  sc.GoName,
			SQLExpr: quotePGIdent(sc.DBName),
		})
		seenExpr[sc.DBName] = struct{}{}
	}

	orderStart, orderEnd, found := findOuterOrderBySpan(sqlText, tokens)
	if found {
		aq.FallbackOrderSQL = strings.TrimSpace(sqlText[orderStart:orderEnd])
		return textSpan{Start: orderStart, End: orderEnd, Kind: SegOrder}, nil
	}
	insertPos := findOuterOrderInsertPos(sqlText, tokens)
	return textSpan{Start: insertPos, End: insertPos, Kind: SegOrder}, nil
}

func analyzeUpdate(aq *AnalyzedQuery, rootStmt *pg_query.Node, cat *CatalogIndex, opts *Options, sqlText string, tokens []*pg_query.ScanToken) (textSpan, error) {
	upd := rootStmt.GetUpdateStmt()
	if upd == nil {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: update requires an UPDATE statement", aq.Query.GetName())
	}
	if upd.Relation == nil {
		return textSpan{}, fmt.Errorf("query %q: UPDATE statement missing target table", aq.Query.GetName())
	}
	tbl := cat.FindTable(upd.Relation.Schemaname, upd.Relation.Relname)
	if tbl == nil {
		return textSpan{}, fmt.Errorf("query %q: target table %q not found in catalog", aq.Query.GetName(), upd.Relation.Relname)
	}
	aq.UpdateTable = upd.Relation.Relname

	colByName := make(map[string]*plugin.Column, len(tbl.GetColumns()))
	for _, c := range tbl.GetColumns() {
		colByName[c.GetName()] = c
	}

	setStart, setEnd, setItemExprs, err := findUpdateSetSpan(sqlText, tokens)
	if err != nil {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: update: %w", aq.Query.GetName(), err)
	}
	if len(setItemExprs) != len(upd.TargetList) {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: update: SET item count mismatch (%d vs %d)", aq.Query.GetName(), len(setItemExprs), len(upd.TargetList))
	}

	var dynamicColNames []string
	seenDyn := map[string]struct{}{}
	for i, targetNode := range upd.TargetList {
		rt := targetNode.GetResTarget()
		if rt == nil {
			continue
		}
		if isSelfAssignment(rt) {
			if _, ok := seenDyn[rt.Name]; !ok {
				dynamicColNames = append(dynamicColNames, rt.Name)
				seenDyn[rt.Name] = struct{}{}
			}
		} else {
			aq.FixedSets = append(aq.FixedSets, FixedSetAssignment{
				Col:  quotePGIdent(rt.Name),
				Expr: strings.TrimSpace(setItemExprs[i]),
			})
		}
	}

	if aq.Directives.UpdateAll {
		for _, c := range tbl.GetColumns() {
			aq.UpdateCols = append(aq.UpdateCols, UpdateColumn{
				GoName:   StructName(c.GetName(), opts),
				DBName:   c.GetName(),
				SQLIdent: quotePGIdent(c.GetName()),
				Type:     cat.ResolveColumnType(c, opts),
			})
		}
	} else {
		if len(dynamicColNames) == 0 {
			return textSpan{}, fmt.Errorf("query %q: -- dynamic: update requires at least one 'col = col' entry in SET (or use update(*))", aq.Query.GetName())
		}
		for _, name := range dynamicColNames {
			c, ok := colByName[name]
			if !ok {
				return textSpan{}, fmt.Errorf("query %q: column %q not found on table %q", aq.Query.GetName(), name, tbl.GetRel().GetName())
			}
			aq.UpdateCols = append(aq.UpdateCols, UpdateColumn{
				GoName:   StructName(c.GetName(), opts),
				DBName:   c.GetName(),
				SQLIdent: quotePGIdent(c.GetName()),
				Type:     cat.ResolveColumnType(c, opts),
			})
		}
	}

	return textSpan{Start: setStart, End: setEnd, Kind: SegSet}, nil
}

func isSelfAssignment(rt *pg_query.ResTarget) bool {
	if rt == nil || rt.Val == nil || rt.Name == "" {
		return false
	}
	cr := rt.Val.GetColumnRef()
	if cr == nil {
		return false
	}
	_, col := splitColumnRef(cr)
	return col == rt.Name
}

func buildSegmentsAndParams(aq *AnalyzedQuery, sqlText string, tokens []*pg_query.ScanToken, spans []textSpan, paramByNum map[int]*plugin.Parameter, cat *CatalogIndex, opts *Options) error {
	sort.Slice(spans, func(i, j int) bool {
		if spans[i].Start != spans[j].Start {
			return spans[i].Start < spans[j].Start
		}
		return spans[i].End < spans[j].End
	})
	for i := 1; i < len(spans); i++ {
		if spans[i].Start < spans[i-1].End {
			return fmt.Errorf("query %q: overlapping dynamic SQL spans", aq.Query.GetName())
		}
	}

	// Collect all static PARAM tokens outside removed spans, plus any params inside FixedSetExprs.
	isInsideSpan := func(pos int) bool {
		for _, sp := range spans {
			if pos >= sp.Start && pos < sp.End {
				return true
			}
		}
		return false
	}

	// Collect unique static param numbers in ascending original parameter order.
	usedStaticNums := map[int]bool{}
	for _, tok := range tokens {
		if tok.Token != pg_query.Token_PARAM {
			continue
		}
		if isInsideSpan(int(tok.Start)) {
			continue
		}
		num, err := strconv.Atoi(strings.TrimPrefix(sqlText[tok.Start:tok.End], "$"))
		if err == nil {
			usedStaticNums[num] = true
		}
	}
	// Also scan FixedSets for any static $N params.
	for _, fs := range aq.FixedSets {
		if sr, err := pg_query.Scan(fs.Expr); err == nil {
			for _, tok := range sr.Tokens {
				if tok.Token == pg_query.Token_PARAM {
					if num, err := strconv.Atoi(strings.TrimPrefix(fs.Expr[tok.Start:tok.End], "$")); err == nil {
						usedStaticNums[num] = true
					}
				}
			}
		}
	}

	origNums := make([]int, 0, len(usedStaticNums))
	for n := range usedStaticNums {
		origNums = append(origNums, n)
	}
	sort.Ints(origNums)

	remap := make(map[int]int, len(origNums))
	seenGoNames := map[string]int{}
	for i, origNum := range origNums {
		newNum := i + 1
		remap[origNum] = newNum
		p := paramByNum[origNum]
		var col *plugin.Column
		dbName := fmt.Sprintf("dollar_%d", origNum)
		if p != nil && p.GetColumn() != nil {
			col = p.GetColumn()
			if col.GetName() != "" {
				dbName = col.GetName()
			}
		}
		baseGoName := StructName(dbName, opts)
		seenGoNames[baseGoName]++
		goName := baseGoName
		if seenGoNames[baseGoName] > 1 {
			goName = fmt.Sprintf("%s_%d", baseGoName, seenGoNames[baseGoName])
		}
		ti := cat.ResolveColumnType(col, opts)
		aq.StaticParams = append(aq.StaticParams, StaticParam{
			OrigNum: origNum,
			NewNum:  newNum,
			GoName:  goName,
			DBName:  dbName,
			Type:    ti,
			IsSlice: col != nil && col.GetIsSqlcSlice(),
			Column:  col,
		})
	}

	// Rewrite FixedSets with remapped static parameter numbers.
	for i, fs := range aq.FixedSets {
		aq.FixedSets[i].Expr = remapParamsInSnippet(fs.Expr, remap)
	}

	// Emit segments between dynamic spans, rewriting static $N -> $newN inside static chunks.
	cursor := 0
	for _, sp := range spans {
		if sp.Start > cursor {
			chunk := rewriteChunkParams(sqlText, tokens, cursor, sp.Start, remap)
			aq.Segments = append(aq.Segments, SQLSegment{Kind: SegText, Text: chunk})
		}
		aq.Segments = append(aq.Segments, SQLSegment{Kind: sp.Kind, SlotIndex: sp.SlotIndex})
		cursor = sp.End
	}
	if cursor < len(sqlText) {
		chunk := rewriteChunkParams(sqlText, tokens, cursor, len(sqlText), remap)
		aq.Segments = append(aq.Segments, SQLSegment{Kind: SegText, Text: chunk})
	}

	return nil
}

func rewriteChunkParams(sqlText string, tokens []*pg_query.ScanToken, start, end int, remap map[int]int) string {
	var b strings.Builder
	cur := start
	for _, tok := range tokens {
		if int(tok.Start) < start {
			continue
		}
		if int(tok.Start) >= end {
			break
		}
		if tok.Token != pg_query.Token_PARAM {
			continue
		}
		origNum, err := strconv.Atoi(strings.TrimPrefix(sqlText[tok.Start:tok.End], "$"))
		if err != nil {
			continue
		}
		newNum, ok := remap[origNum]
		if !ok || newNum == origNum {
			continue
		}
		b.WriteString(sqlText[cur:tok.Start])
		b.WriteByte('$')
		b.WriteString(strconv.Itoa(newNum))
		cur = int(tok.End)
	}
	b.WriteString(sqlText[cur:end])
	return b.String()
}

func remapParamsInSnippet(snippet string, remap map[int]int) string {
	sr, err := pg_query.Scan(snippet)
	if err != nil {
		return snippet
	}
	return rewriteChunkParams(snippet, filterCodeTokens(sr.Tokens), 0, len(snippet), remap)
}

// --- Lexer-based span helpers ---

func filterCodeTokens(in []*pg_query.ScanToken) []*pg_query.ScanToken {
	out := make([]*pg_query.ScanToken, 0, len(in))
	for _, tok := range in {
		if tok.Token == pg_query.Token_SQL_COMMENT || tok.Token == pg_query.Token_C_COMMENT {
			continue
		}
		out = append(out, tok)
	}
	return out
}

func tokUpper(sql string, tok *pg_query.ScanToken) string {
	return strings.ToUpper(sql[tok.Start:tok.End])
}

func isKeyword(sql string, tok *pg_query.ScanToken, kw string) bool {
	return tok.KeywordKind != pg_query.KeywordKind_NO_KEYWORD && strings.EqualFold(sql[tok.Start:tok.End], kw)
}

// findMainStmtStartIndex skips any top-level WITH [RECURSIVE] ... CTE list and returns
// the token index of the main statement keyword (SELECT, UPDATE, DELETE, INSERT).
func findMainStmtStartIndex(sql string, tokens []*pg_query.ScanToken) int {
	if len(tokens) == 0 {
		return 0
	}
	i := 0
	if !isKeyword(sql, tokens[i], "WITH") {
		return 0
	}
	i++
	if i < len(tokens) && isKeyword(sql, tokens[i], "RECURSIVE") {
		i++
	}
	// Walk CTEs at depth 0: name [(cols)] AS [NOT] [MATERIALIZED] ( ... ) [, ...]
	depth := 0
	for i < len(tokens) {
		tok := tokens[i]
		if tok.Token == pg_query.Token_ASCII_40 {
			depth++
			i++
			continue
		}
		if tok.Token == pg_query.Token_ASCII_41 {
			depth--
			i++
			// After closing CTE paren, if next token is ',' continue to next CTE, else main stmt starts!
			if depth == 0 {
				if i < len(tokens) && tokens[i].Token == pg_query.Token_ASCII_44 {
					i++
					continue
				}
				// Optional SEARCH / CYCLE clauses on recursive CTEs before comma or main stmt
				for i < len(tokens) && depth == 0 {
					if isKeyword(sql, tokens[i], "SELECT") ||
						isKeyword(sql, tokens[i], "UPDATE") ||
						isKeyword(sql, tokens[i], "DELETE") ||
						isKeyword(sql, tokens[i], "INSERT") ||
						isKeyword(sql, tokens[i], "VALUES") {
						return i
					}
					if tokens[i].Token == pg_query.Token_ASCII_44 {
						i++
						break
					}
					if tokens[i].Token == pg_query.Token_ASCII_40 {
						depth++
					} else if tokens[i].Token == pg_query.Token_ASCII_41 {
						depth--
					}
					i++
				}
			}
			continue
		}
		i++
	}
	return 0
}

func extractTargetListInfo(rootStmt *pg_query.Node, sqlText string, tokens []*pg_query.ScanToken) ([]string, []*pg_query.Node) {
	var nodes []*pg_query.Node
	switch n := rootStmt.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		sel := n.SelectStmt
		if sel.Op != pg_query.SetOperation_SETOP_NONE && sel.Larg != nil {
			sel = sel.Larg
		}
		nodes = sel.TargetList
	case *pg_query.Node_InsertStmt:
		nodes = n.InsertStmt.ReturningList
	case *pg_query.Node_UpdateStmt:
		nodes = n.UpdateStmt.ReturningList
	case *pg_query.Node_DeleteStmt:
		nodes = n.DeleteStmt.ReturningList
	}
	_, _, exprs, err := findTargetListSpan(rootStmt, sqlText, tokens)
	if err != nil {
		return nil, nodes
	}
	return exprs, nodes
}

func findTargetListSpan(rootStmt *pg_query.Node, sql string, tokens []*pg_query.ScanToken) (int, int, []string, error) {
	mainIdx := findMainStmtStartIndex(sql, tokens)
	if mainIdx >= len(tokens) {
		return 0, 0, nil, fmt.Errorf("could not find main statement")
	}

	if rootStmt.GetSelectStmt() != nil {
		if !isKeyword(sql, tokens[mainIdx], "SELECT") {
			return 0, 0, nil, fmt.Errorf("expected SELECT keyword")
		}
		i := mainIdx + 1
		// Skip ALL / DISTINCT [ON (...)]
		if i < len(tokens) && isKeyword(sql, tokens[i], "ALL") {
			i++
		} else if i < len(tokens) && isKeyword(sql, tokens[i], "DISTINCT") {
			i++
			if i < len(tokens) && isKeyword(sql, tokens[i], "ON") {
				i++
				if i < len(tokens) && tokens[i].Token == pg_query.Token_ASCII_40 {
					depth := 1
					i++
					for i < len(tokens) && depth > 0 {
						if tokens[i].Token == pg_query.Token_ASCII_40 {
							depth++
						} else if tokens[i].Token == pg_query.Token_ASCII_41 {
							depth--
						}
						i++
					}
				}
			}
		}
		if i >= len(tokens) {
			return 0, 0, nil, fmt.Errorf("empty SELECT target list")
		}
		startTok := i
		endTok := len(tokens)
		depth := 0
		for j := startTok; j < len(tokens); j++ {
			t := tokens[j]
			if t.Token == pg_query.Token_ASCII_40 {
				depth++
				continue
			}
			if t.Token == pg_query.Token_ASCII_41 {
				depth--
				continue
			}
			if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isSelectListTerminator(sql, t)) {
				endTok = j
				break
			}
		}
		return splitSpanByComma(sql, tokens[startTok:endTok])
	}

	// INSERT / UPDATE / DELETE -> find top-level RETURNING clause.
	depth := 0
	retIdx := -1
	for i := mainIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.Token == pg_query.Token_ASCII_40 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 {
			depth--
			continue
		}
		if depth == 0 && isKeyword(sql, t, "RETURNING") {
			retIdx = i
			break
		}
	}
	if retIdx == -1 || retIdx+1 >= len(tokens) {
		return 0, 0, nil, fmt.Errorf("missing RETURNING clause")
	}
	startTok := retIdx + 1
	endTok := len(tokens)
	for j := startTok; j < len(tokens); j++ {
		if tokens[j].Token == pg_query.Token_ASCII_59 {
			endTok = j
			break
		}
	}
	return splitSpanByComma(sql, tokens[startTok:endTok])
}

func isSelectListTerminator(sql string, tok *pg_query.ScanToken) bool {
	if tok.KeywordKind == pg_query.KeywordKind_NO_KEYWORD {
		return false
	}
	switch tokUpper(sql, tok) {
	case "FROM", "WHERE", "GROUP", "HAVING", "WINDOW", "UNION", "INTERSECT", "EXCEPT", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR", "INTO":
		return true
	}
	return false
}

func findOuterOrderBySpan(sql string, tokens []*pg_query.ScanToken) (int, int, bool) {
	mainIdx := findMainStmtStartIndex(sql, tokens)
	depth := 0
	orderIdx := -1
	for i := mainIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.Token == pg_query.Token_ASCII_40 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 {
			depth--
			continue
		}
		if depth == 0 && isKeyword(sql, t, "ORDER") && i+1 < len(tokens) && isKeyword(sql, tokens[i+1], "BY") {
			orderIdx = i
		}
	}
	if orderIdx == -1 {
		return 0, 0, false
	}
	endTok := len(tokens)
	depth = 0
	for j := orderIdx + 2; j < len(tokens); j++ {
		t := tokens[j]
		if t.Token == pg_query.Token_ASCII_40 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 {
			depth--
			continue
		}
		if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isOrderTerminator(sql, t)) {
			endTok = j
			break
		}
	}
	start := int(tokens[orderIdx].Start)
	end := int(tokens[endTok-1].End)
	return start, end, true
}

func findOuterOrderInsertPos(sql string, tokens []*pg_query.ScanToken) int {
	mainIdx := findMainStmtStartIndex(sql, tokens)
	depth := 0
	for i := mainIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.Token == pg_query.Token_ASCII_40 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 {
			depth--
			continue
		}
		if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isOrderTerminator(sql, t)) {
			return int(t.Start)
		}
	}
	return len(sql)
}

func isOrderTerminator(sql string, tok *pg_query.ScanToken) bool {
	if tok.KeywordKind == pg_query.KeywordKind_NO_KEYWORD {
		return false
	}
	switch tokUpper(sql, tok) {
	case "LIMIT", "OFFSET", "FETCH", "FOR":
		return true
	}
	return false
}

func findUpdateSetSpan(sql string, tokens []*pg_query.ScanToken) (int, int, []string, error) {
	mainIdx := findMainStmtStartIndex(sql, tokens)
	depth := 0
	setIdx := -1
	for i := mainIdx; i < len(tokens); i++ {
		t := tokens[i]
		if t.Token == pg_query.Token_ASCII_40 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 {
			depth--
			continue
		}
		if depth == 0 && isKeyword(sql, t, "SET") {
			setIdx = i
			break
		}
	}
	if setIdx == -1 || setIdx+1 >= len(tokens) {
		return 0, 0, nil, fmt.Errorf("missing SET clause")
	}
	endTok := len(tokens)
	depth = 0
	for j := setIdx + 1; j < len(tokens); j++ {
		t := tokens[j]
		if t.Token == pg_query.Token_ASCII_40 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 {
			depth--
			continue
		}
		if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isSetTerminator(sql, t)) {
			endTok = j
			break
		}
	}
	_, itemsEnd, items, err := splitSpanByComma(sql, tokens[setIdx+1:endTok])
	if err != nil {
		return 0, 0, nil, err
	}
	return int(tokens[setIdx].Start), itemsEnd, items, nil
}

func isSetTerminator(sql string, tok *pg_query.ScanToken) bool {
	if tok.KeywordKind == pg_query.KeywordKind_NO_KEYWORD {
		return false
	}
	switch tokUpper(sql, tok) {
	case "FROM", "WHERE", "RETURNING":
		return true
	}
	return false
}

func splitSpanByComma(sql string, spanTokens []*pg_query.ScanToken) (int, int, []string, error) {
	if len(spanTokens) == 0 {
		return 0, 0, nil, fmt.Errorf("empty clause span")
	}
	start := int(spanTokens[0].Start)
	end := int(spanTokens[len(spanTokens)-1].End)

	var items []string
	itemStart := start
	depth := 0
	for _, tok := range spanTokens {
		if tok.Token == pg_query.Token_ASCII_40 {
			depth++
		} else if tok.Token == pg_query.Token_ASCII_41 {
			depth--
		} else if depth == 0 && tok.Token == pg_query.Token_ASCII_44 {
			items = append(items, strings.TrimSpace(sql[itemStart:tok.Start]))
			itemStart = int(tok.End)
		}
	}
	items = append(items, strings.TrimSpace(sql[itemStart:end]))
	return start, end, items, nil
}

// --- AST Ref Helpers ---

func hasStarField(cr *pg_query.ColumnRef) bool {
	for _, f := range cr.Fields {
		if f.GetAStar() != nil {
			return true
		}
	}
	return false
}

func starPrefix(cr *pg_query.ColumnRef) string {
	if len(cr.Fields) >= 2 {
		if s := cr.Fields[len(cr.Fields)-2].GetString_(); s != nil {
			return s.Sval
		}
	}
	return ""
}

func splitColumnRef(cr *pg_query.ColumnRef) (table, col string) {
	var parts []string
	for _, f := range cr.Fields {
		if s := f.GetString_(); s != nil {
			parts = append(parts, s.Sval)
		}
	}
	switch len(parts) {
	case 0:
		return "", ""
	case 1:
		return "", parts[0]
	default:
		return parts[len(parts)-2], parts[len(parts)-1]
	}
}

func targetSourceRef(targetNodes []*pg_query.Node, idx int) (table, col string) {
	if idx < 0 || idx >= len(targetNodes) {
		return "", ""
	}
	rt := targetNodes[idx].GetResTarget()
	if rt == nil || rt.Val == nil {
		return "", ""
	}
	cr := rt.Val.GetColumnRef()
	if cr == nil {
		return "", ""
	}
	return splitColumnRef(cr)
}

func lookupScopeColumn(tables []*ScopeTable, tblName, colName string) (ScopeColumn, bool) {
	for _, st := range tables {
		if tblName != "" && st.Alias != tblName && st.TableName != tblName {
			continue
		}
		for _, c := range st.Columns {
			if c.DBName == colName {
				return c, true
			}
		}
	}
	return ScopeColumn{}, false
}

var simplePGIdentRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

var pgReservedKeywords = map[string]bool{
	"all": true, "analyse": true, "analyze": true, "and": true, "any": true, "array": true,
	"as": true, "asc": true, "asymmetric": true, "both": true, "case": true, "cast": true,
	"check": true, "collate": true, "column": true, "constraint": true, "create": true,
	"current_catalog": true, "current_date": true, "current_role": true, "current_time": true,
	"current_timestamp": true, "current_user": true, "default": true, "deferrable": true,
	"desc": true, "distinct": true, "do": true, "else": true, "end": true, "except": true,
	"false": true, "fetch": true, "for": true, "foreign": true, "from": true, "grant": true,
	"group": true, "having": true, "in": true, "initially": true, "intersect": true, "into": true,
	"lateral": true, "leading": true, "limit": true, "localtime": true, "localtimestamp": true,
	"not": true, "null": true, "offset": true, "on": true, "only": true, "or": true, "order": true,
	"placing": true, "primary": true, "references": true, "returning": true, "select": true,
	"session_user": true, "some": true, "symmetric": true, "table": true, "then": true, "to": true,
	"trailing": true, "true": true, "union": true, "unique": true, "user": true, "using": true,
	"variadic": true, "when": true, "where": true, "window": true, "with": true,
}

func quotePGIdent(ident string) string {
	if !simplePGIdentRe.MatchString(ident) || pgReservedKeywords[ident] {
		return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
	}
	return ident
}

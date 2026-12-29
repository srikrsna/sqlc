package dyn

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	pg_query "github.com/pganalyze/pg_query_go/v6"
	"github.com/sqlc-dev/plugin-sdk-go/plugin"
	"github.com/sqlc-dev/plugin-sdk-go/sdk"
)

// AnalyzedQuery is the fully resolved intermediate representation of a dynamic query.
type AnalyzedQuery struct {
	Query      *plugin.Query
	Directives Directives

	// Return type matching sqlc's built-in Go generator.
	ReturnKind         ReturnKind
	ReturnType         string // e.g. "Credential", "ListCredentialsRow", "string"
	ReturnIsModel      bool   // true when ReturnType reuses a table model struct from models.go
	ReturnIsPointer    bool
	RowFields          []RowField // fields to emit for custom <QueryName>Row structs (when !ReturnIsModel)
	EmbedGroups        []*EmbedGroup
	SelectCols         []SelectColumn
	DefaultSelectSQL   string
	DefaultSelectParts []SQLPart // non-empty when DefaultSelectSQL references lazy static params
	SelectHasLazyParam bool      // true when any SelectCol or DefaultSelectSQL references lazy static params

	// Outermost FROM/JOIN scope tables (used for multi-table grouping and embed nullability).
	OuterTables []*ScopeTable

	// Dynamic filter slots (ordered by first appearance in SQL).
	FilterSlots []*FilterSlot

	// Dynamic ORDER BY metadata (when Directives.Order is true).
	OrderCols          []OrderColumn
	OrderTables        []*ScopeTable // outermost FROM/JOIN tables (for grouped multi-table fields)
	IsSetOp            bool          // true for UNION/INTERSECT/EXCEPT root queries
	FallbackOrderSQL   string        // original "ORDER BY ..." if present, else ""
	FallbackOrderParts []SQLPart     // non-empty when FallbackOrderSQL references lazy static params

	// Dynamic UPDATE SET metadata (when Directives.Update is true).
	UpdateTable      string
	UpdateTableAlias string
	UpdateCols       []UpdateColumn
	FixedSets        []FixedSetAssignment

	// Static parameters remaining after excluding dynamic filter args.
	StaticParams []StaticParam

	// Final collision-free field names on <MethodName>Params.
	SelectParamField  string
	SetParamField     string
	OrderByParamField string

	// SQL segments for fast zero-parse runtime query assembly.
	Segments []SQLSegment
}

type ReturnKind int

const (
	ReturnNone ReturnKind = iota
	ReturnScalar
	ReturnStruct
)

type RowField struct {
	Name string
	Type string
}

type EmbedGroup struct {
	Index      int    // 0-based embed group index
	FieldName  string // Field name on <QueryName>Row (e.g. "ChangeRequest", "ChangeRequest_2")
	ModelType  string // Model struct Go type name (e.g. "ChangeRequest")
	Nullable   bool   // true when embed comes from a nullable OUTER JOIN side
	TableAlias string // SQL table alias if known (e.g. "cr")
	ColIndices []int  // Indices into AnalyzedQuery.SelectCols belonging to this embed group
}

type SelectColumn struct {
	Index             int
	GoName            string      // Field name in Go (e.g. "ID", "RecipientEmail", "ChangeRequestID")
	FieldPath         string      // Struct field path for Scan (e.g. "ID" or "Credential.ID" if embedded)
	EmbedGroup        *EmbedGroup // non-nil when this column belongs to an embedded model struct
	EmbedFieldName    string      // Field name on the embedded model struct (e.g. "ID", "CreateTime")
	ModelFieldType    TypeInfo    // Resolved TypeInfo of the model struct field (catalog nullability)
	SQLExpr           string      // Exact SQL expression from SELECT/RETURNING target list
	SQLParts          []SQLPart   // Non-empty when SQLExpr references lazy static params
	OrderExpr         string      // Deparsed expression for computed aliases (safe when omitted from dynamic SELECT)
	OrderHasParam     bool        // True when computed target expression references a $N parameter
	OrderIsSRF        bool        // True when computed target expression is a set-returning function (illegal in ORDER BY)
	OrderIsConst      bool        // True when target expression is a bare constant (ordinal/illegal in ORDER BY)
	OrderHasWindow    bool        // True when computed target expression contains a window function (illegal in WHERE)
	OrderHasAggregate bool        // True when computed target expression contains an aggregate (illegal in WHERE)
	IsUnnamed         bool        // True when output column has neither table column name nor explicit AS alias
	DBName            string      // Output column alias/name
	SourceSchema      string      // Explicit schema qualifier if present
	SourceTable       string      // Table alias or name if simple column ref
	SourceCol         string      // Original column name if simple column ref
	Type              TypeInfo
}

type OrderColumn struct {
	GoName       string
	TableAlias   string // empty if computed/output alias or single-table
	SQLExpr      string // SQL expression to emit in ORDER BY
	SourceTable  string
	SourceCol    string
	HasWindow    bool
	HasAggregate bool
}

type UpdateColumn struct {
	GoName   string
	DBName   string
	SQLIdent string
	Type     TypeInfo
}

// SQLPart represents either a literal SQL snippet (ParamIndex < 0) or a
// lazily allocated static parameter reference (ParamIndex >= 0, index into StaticParams).
type SQLPart struct {
	Text       string
	ParamIndex int
}

type FixedSetAssignment struct {
	Col   string    // quoted SQL column identifier (matching dynSetExpr.col)
	Expr  string    // full "col = expr" SQL assignment when Parts is empty
	Parts []SQLPart // non-empty when Expr references lazy static params
}

type ScopeTable struct {
	Schema    string // table schema (empty for CTEs/subqueries)
	Alias     string // explicit alias or table/CTE name
	TableName string // underlying table or CTE name
	IsAliased bool
	Nullable  bool // true when table comes from the nullable side of LEFT/RIGHT/FULL JOIN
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
	InOuter      bool   // true when this slot belongs to the outermost query scope (not CTE/subquery)
	Tables       []*ScopeTable
	ExtraCols    []ScopeColumn // e.g. SELECT target aliases in HAVING
	Spans        []textSpan
}

type StaticParam struct {
	OrigNum int
	NewNum  int  // 1..S for eager params; 0 for Lazy params
	Lazy    bool // true when param is only used inside optional dynamic clauses (overridable FixedSets, dynamic SELECT, fallback ORDER BY)
	GoName  string
	DBName  string
	Type    TypeInfo
	Column  *plugin.Column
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
		rootCols:     query.GetColumns(),
		filterPrefix: dirs.FilterPrefix,
		slotsByNum:   map[int]*FilterSlot{},
	}
	outerTables, err := w.walkRoot(rootStmt)
	if err != nil {
		return nil, err
	}
	aq.OuterTables = outerTables
	aq.FilterSlots = w.slots

	// If no header directive and no boolean-position filter arg was actually found,
	// this is a normal static query (e.g. a non-boolean param happened to start with "__").
	if !dirs.Select && !dirs.Order && !dirs.Update && len(aq.FilterSlots) == 0 {
		return nil, nil
	}

	// Reject unsupported sqlc query commands (e.g. :batchexec, :batchone, :batchmany, :copyfrom)
	// rather than silently emitting types and builders with no execution method.
	switch query.GetCmd() {
	case ":one", ":many", ":exec", ":execrows", ":execresult":
	default:
		return nil, fmt.Errorf("query %q: dynamic queries do not support command %q", query.GetName(), query.GetCmd())
	}

	// Reject sqlc.slice() parameters in dynamic queries rather than emitting broken SQL.
	for _, p := range query.GetParams() {
		if col := p.GetColumn(); col != nil && col.GetIsSqlcSlice() {
			return nil, fmt.Errorf("query %q: sqlc.slice(%q) is not supported in dynamic queries", query.GetName(), col.GetName())
		}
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
	if err := resolveReturnType(aq, cat, opts, rootStmt, outerTables, sqlText, tokens); err != nil {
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

	// 7. Compute final collision-free field names for <MethodName>Params once.
	assignParamsStructFieldNames(aq)

	return aq, nil
}

func assignFilterSlotNames(aq *AnalyzedQuery, opts *Options) {
	qName := aq.Query.GetName()
	singleSlot := len(aq.FilterSlots) == 1
	hasOtherDyn := aq.Directives.Select || aq.Directives.Order || aq.Directives.Update
	usedFields := map[string]bool{}
	usedTypes := map[string]bool{}
	usedVars := map[string]bool{}

	uniqueName := func(base string, used map[string]bool) string {
		if !used[base] {
			used[base] = true
			return base
		}
		for i := 2; ; i++ {
			cand := fmt.Sprintf("%s%d", base, i)
			if !used[cand] {
				used[cand] = true
				return cand
			}
		}
	}

	for _, slot := range aq.FilterSlots {
		stripped := slot.SlotKey
		// Only allow a single slot to merge onto the main <Q>Fields namespace when either
		// there are no outer select/order/update directives OR the slot itself is in the outer scope.
		canBePrimary := singleSlot && (!hasOtherDyn || slot.InOuter)
		if canBePrimary && (strings.EqualFold(stripped, "filter") || strings.EqualFold(stripped, "where")) {
			slot.GoFieldName = "Filter"
			slot.GoTypeName = qName + "Filter"
			slot.IsPrimary = true
			usedFields[slot.GoFieldName] = true
			usedTypes[slot.GoTypeName] = true
			continue
		}
		baseField := StructName(stripped, opts)
		if baseField == "" || baseField == "_" {
			baseField = "Filter"
		}
		field := uniqueName(baseField, usedFields)
		slot.GoFieldName = field

		baseType := qName + field + "Filter"
		if strings.HasSuffix(field, "Filter") {
			baseType = qName + field
		}
		slot.GoTypeName = uniqueName(baseType, usedTypes)

		if singleSlot && !hasOtherDyn {
			slot.IsPrimary = true
		} else {
			slot.FieldsVar = uniqueName(qName+field+"Fields", usedVars)
		}
	}

	if singleSlot && !aq.FilterSlots[0].IsPrimary {
		slot := aq.FilterSlots[0]
		if slot.FieldsVar == "" {
			slot.FieldsVar = uniqueName(qName+slot.GoFieldName+"Fields", usedVars)
		}
	}
}

func assignParamsStructFieldNames(aq *AnalyzedQuery) {
	used := map[string]bool{}
	for _, sp := range aq.StaticParams {
		used[sp.GoName] = true
	}
	if aq.Directives.Select {
		aq.SelectParamField = uniqueDynFieldName("Select", used)
	}
	if aq.Directives.Update {
		aq.SetParamField = uniqueDynFieldName("Set", used)
	}
	for _, slot := range aq.FilterSlots {
		slot.GoFieldName = uniqueDynFieldName(slot.GoFieldName, used)
	}
	if aq.Directives.Order {
		aq.OrderByParamField = uniqueDynFieldName("OrderBy", used)
	}
}

func uniqueDynFieldName(base string, used map[string]bool) string {
	if !used[base] {
		used[base] = true
		return base
	}
	name := "Dyn" + base
	for i := 2; used[name]; i++ {
		name = fmt.Sprintf("Dyn%s%d", base, i)
	}
	used[name] = true
	return name
}

type astWalker struct {
	queryName    string
	sql          string
	tokens       []*pg_query.ScanToken
	cat          *CatalogIndex
	opts         *Options
	paramByNum   map[int]*plugin.Parameter
	rootCols     []*plugin.Column
	filterPrefix string
	slotsByNum   map[int]*FilterSlot
	slots        []*FilterSlot
	inNegated    bool
	inCaseWhen   bool
}

func (w *astWalker) walkRoot(stmt *pg_query.Node) ([]*ScopeTable, error) {
	ctes := map[string]*ScopeTable{}
	switch n := stmt.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		return w.walkSelectStmt(n.SelectStmt, ctes, true)
	case *pg_query.Node_UpdateStmt:
		return w.walkUpdateStmt(n.UpdateStmt, ctes, true)
	case *pg_query.Node_DeleteStmt:
		return w.walkDeleteStmt(n.DeleteStmt, ctes, true)
	case *pg_query.Node_InsertStmt:
		return w.walkInsertStmt(n.InsertStmt, ctes, true)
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
			// For recursive CTEs, walk any nested WITH clause first, then resolve base term
			// columns so the recursive term can reference both helper CTEs and itself.
			if sel := cte.Ctequery.GetSelectStmt(); sel != nil && sel.Op != pg_query.SetOperation_SETOP_NONE && sel.Larg != nil {
				recCTEs, err := w.walkWithClause(sel.WithClause, ctes)
				if err != nil {
					return nil, err
				}
				baseTables, err := w.walkSelectStmt(sel.Larg, recCTEs, false)
				if err != nil {
					return nil, err
				}
				cteTbl := w.buildCTETable(cte, sel.Larg, baseTables)
				ctes[cte.Ctename] = cteTbl
				recCTEs[cte.Ctename] = cteTbl
				if sel.Rarg != nil {
					if _, err := w.walkSelectStmt(sel.Rarg, recCTEs, false); err != nil {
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
		switch q := cte.Ctequery.GetNode().(type) {
		case *pg_query.Node_SelectStmt:
			ctes[cte.Ctename] = w.buildCTETable(cte, q.SelectStmt, innerTables)
		case *pg_query.Node_InsertStmt:
			if len(q.InsertStmt.ReturningList) > 0 {
				ctes[cte.Ctename] = w.buildCTETableFromTargets(cte, q.InsertStmt.ReturningList, innerTables)
			}
		case *pg_query.Node_UpdateStmt:
			if len(q.UpdateStmt.ReturningList) > 0 {
				ctes[cte.Ctename] = w.buildCTETableFromTargets(cte, q.UpdateStmt.ReturningList, innerTables)
			}
		case *pg_query.Node_DeleteStmt:
			if len(q.DeleteStmt.ReturningList) > 0 {
				ctes[cte.Ctename] = w.buildCTETableFromTargets(cte, q.DeleteStmt.ReturningList, innerTables)
			}
		}
	}
	return ctes, nil
}

func (w *astWalker) walkCTEQuery(node *pg_query.Node, ctes map[string]*ScopeTable) ([]*ScopeTable, error) {
	switch n := node.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		return w.walkSelectStmt(n.SelectStmt, ctes, false)
	case *pg_query.Node_UpdateStmt:
		return w.walkUpdateStmt(n.UpdateStmt, ctes, false)
	case *pg_query.Node_DeleteStmt:
		return w.walkDeleteStmt(n.DeleteStmt, ctes, false)
	case *pg_query.Node_InsertStmt:
		return w.walkInsertStmt(n.InsertStmt, ctes, false)
	default:
		return nil, nil
	}
}

func leftmostSelect(sel *pg_query.SelectStmt) *pg_query.SelectStmt {
	for sel != nil && sel.Op != pg_query.SetOperation_SETOP_NONE && sel.Larg != nil {
		sel = sel.Larg
	}
	return sel
}

func (w *astWalker) resolveSelectColumns(sel *pg_query.SelectStmt, fromTables []*ScopeTable) []ScopeColumn {
	sel = leftmostSelect(sel)
	if sel == nil {
		return nil
	}
	if len(sel.TargetList) > 0 {
		return w.resolveTargetColumns(sel.TargetList, fromTables)
	}
	if len(sel.ValuesLists) > 0 {
		if row := sel.ValuesLists[0].GetList(); row != nil {
			cols := make([]ScopeColumn, 0, len(row.Items))
			for i, item := range row.Items {
				name := fmt.Sprintf("column%d", i+1)
				cols = append(cols, ScopeColumn{
					GoName:   StructName(name, w.opts),
					DBName:   name,
					SQLIdent: quotePGIdent(name),
					Type:     w.inferExprType(item, fromTables),
				})
			}
			return cols
		}
	}
	return nil
}

func (w *astWalker) buildCTETable(cte *pg_query.CommonTableExpr, sel *pg_query.SelectStmt, fromTables []*ScopeTable) *ScopeTable {
	cols := w.resolveSelectColumns(sel, fromTables)
	return w.buildCTETableFromCols(cte, cols)
}

func (w *astWalker) buildCTETableFromTargets(cte *pg_query.CommonTableExpr, targets []*pg_query.Node, fromTables []*ScopeTable) *ScopeTable {
	cols := w.resolveTargetColumns(targets, fromTables)
	return w.buildCTETableFromCols(cte, cols)
}

func (w *astWalker) buildCTETableFromCols(cte *pg_query.CommonTableExpr, cols []ScopeColumn) *ScopeTable {
	tbl := &ScopeTable{
		Alias:     cte.Ctename,
		TableName: cte.Ctename,
	}
	var explicitAliases []string
	for _, cn := range cte.Aliascolnames {
		if s := cn.GetString_(); s != nil {
			explicitAliases = append(explicitAliases, s.Sval)
		}
	}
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

func (w *astWalker) walkSelectStmt(sel *pg_query.SelectStmt, parentCTEs map[string]*ScopeTable, isRoot bool) ([]*ScopeTable, error) {
	if sel == nil {
		return nil, nil
	}
	ctes, err := w.walkWithClause(sel.WithClause, parentCTEs)
	if err != nil {
		return nil, err
	}
	if sel.Op != pg_query.SetOperation_SETOP_NONE {
		leftTables, err := w.walkSelectStmt(sel.Larg, ctes, false)
		if err != nil {
			return nil, err
		}
		prevNeg := w.inNegated
		if sel.Op == pg_query.SetOperation_SETOP_EXCEPT {
			w.inNegated = true
		}
		_, err = w.walkSelectStmt(sel.Rarg, ctes, false)
		w.inNegated = prevNeg
		if err != nil {
			return nil, err
		}
		for _, s := range sel.SortClause {
			if sb := s.GetSortBy(); sb != nil {
				if err := w.walkExpr(sb.Node, leftTables, nil, ctes, false, false, false, nil); err != nil {
					return nil, err
				}
			}
		}
		if sel.LimitCount != nil {
			if err := w.walkExpr(sel.LimitCount, leftTables, nil, ctes, false, false, false, nil); err != nil {
				return nil, err
			}
		}
		if sel.LimitOffset != nil {
			if err := w.walkExpr(sel.LimitOffset, leftTables, nil, ctes, false, false, false, nil); err != nil {
				return nil, err
			}
		}
		return leftTables, nil
	}

	var scope []*ScopeTable
	hasOpaqueFrom := false
	for _, fromItem := range sel.FromClause {
		tbls, opaque, err := w.collectFromNode(fromItem, ctes, isRoot)
		if err != nil {
			return nil, err
		}
		if opaque {
			hasOpaqueFrom = true
		}
		scope = append(scope, tbls...)
	}

	// Qualify SQL identifiers based on whether this scope has multiple tables, opaque FROM items (e.g. unnest), or explicit aliases.
	scope = qualifyScopeTables(scope, hasOpaqueFrom)

	// Walk VALUES lists (e.g. INSERT INTO t VALUES ((SELECT ... WHERE __f))).
	for _, rowNode := range sel.ValuesLists {
		if list := rowNode.GetList(); list != nil {
			for _, item := range list.Items {
				if err := w.walkExpr(item, scope, nil, ctes, false, false, false, nil); err != nil {
					return nil, err
				}
			}
		}
	}

	// Walk target list (may contain scalar subqueries with filters).
	for _, t := range sel.TargetList {
		if err := w.walkExpr(t, scope, nil, ctes, false, false, false, nil); err != nil {
			return nil, err
		}
	}

	// Walk WHERE clause in boolean position.
	if sel.WhereClause != nil {
		if err := w.walkExpr(sel.WhereClause, scope, nil, ctes, true, false, isRoot, nil); err != nil {
			return nil, err
		}
	}

	// Walk GROUP BY, HAVING, WINDOW, ORDER BY, LIMIT, OFFSET.
	for _, g := range sel.GroupClause {
		if err := w.walkExpr(g, scope, nil, ctes, false, false, false, nil); err != nil {
			return nil, err
		}
	}
	if sel.HavingClause != nil {
		havingScope := filterScopeToGroupBy(sel, scope)
		extraCols := w.resolveHavingExtras(sel.TargetList, scope, isRoot)
		if err := w.walkExpr(sel.HavingClause, havingScope, extraCols, ctes, true, false, isRoot, nil); err != nil {
			return nil, err
		}
	}
	for _, wd := range sel.WindowClause {
		if win := wd.GetWindowDef(); win != nil {
			for _, p := range win.PartitionClause {
				if err := w.walkExpr(p, scope, nil, ctes, false, false, false, nil); err != nil {
					return nil, err
				}
			}
			for _, o := range win.OrderClause {
				if sb := o.GetSortBy(); sb != nil {
					if err := w.walkExpr(sb.Node, scope, nil, ctes, false, false, false, nil); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	for _, s := range sel.SortClause {
		if sb := s.GetSortBy(); sb != nil {
			if err := w.walkExpr(sb.Node, scope, nil, ctes, false, false, false, nil); err != nil {
				return nil, err
			}
		}
	}
	if sel.LimitCount != nil {
		if err := w.walkExpr(sel.LimitCount, scope, nil, ctes, false, false, false, nil); err != nil {
			return nil, err
		}
	}
	if sel.LimitOffset != nil {
		if err := w.walkExpr(sel.LimitOffset, scope, nil, ctes, false, false, false, nil); err != nil {
			return nil, err
		}
	}

	return scope, nil
}

func (w *astWalker) walkUpdateStmt(upd *pg_query.UpdateStmt, parentCTEs map[string]*ScopeTable, isRoot bool) ([]*ScopeTable, error) {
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
	hasOpaqueFrom := false
	for _, fromItem := range upd.FromClause {
		tbls, opaque, err := w.collectFromNode(fromItem, ctes, isRoot)
		if err != nil {
			return nil, err
		}
		if opaque {
			hasOpaqueFrom = true
		}
		scope = append(scope, tbls...)
	}
	scope = qualifyScopeTables(scope, hasOpaqueFrom)

	for _, t := range upd.TargetList {
		if err := w.walkExpr(t, scope, nil, ctes, false, false, false, nil); err != nil {
			return nil, err
		}
	}
	if upd.WhereClause != nil {
		if err := w.walkExpr(upd.WhereClause, scope, nil, ctes, true, false, isRoot, nil); err != nil {
			return nil, err
		}
	}
	for _, r := range upd.ReturningList {
		if err := w.walkExpr(r, scope, nil, ctes, false, false, false, nil); err != nil {
			return nil, err
		}
	}
	return scope, nil
}

func (w *astWalker) walkDeleteStmt(del *pg_query.DeleteStmt, parentCTEs map[string]*ScopeTable, isRoot bool) ([]*ScopeTable, error) {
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
	hasOpaqueFrom := false
	for _, u := range del.UsingClause {
		tbls, opaque, err := w.collectFromNode(u, ctes, isRoot)
		if err != nil {
			return nil, err
		}
		if opaque {
			hasOpaqueFrom = true
		}
		scope = append(scope, tbls...)
	}
	scope = qualifyScopeTables(scope, hasOpaqueFrom)

	if del.WhereClause != nil {
		if err := w.walkExpr(del.WhereClause, scope, nil, ctes, true, false, isRoot, nil); err != nil {
			return nil, err
		}
	}
	for _, r := range del.ReturningList {
		if err := w.walkExpr(r, scope, nil, ctes, false, false, false, nil); err != nil {
			return nil, err
		}
	}
	return scope, nil
}

func (w *astWalker) walkInsertStmt(ins *pg_query.InsertStmt, parentCTEs map[string]*ScopeTable, isRoot bool) ([]*ScopeTable, error) {
	ctes, err := w.walkWithClause(ins.WithClause, parentCTEs)
	if err != nil {
		return nil, err
	}
	if ins.SelectStmt != nil {
		if sel := ins.SelectStmt.GetSelectStmt(); sel != nil {
			if _, err := w.walkSelectStmt(sel, ctes, false); err != nil {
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
	scope = qualifyScopeTables(scope, false)
	// In ON CONFLICT ... DO UPDATE ... WHERE, both the target table and EXCLUDED
	// are in scope, so target columns must always be table-qualified to avoid ambiguity.
	conflictScope := qualifyScopeTables(scope, true)

	if oc := ins.OnConflictClause; oc != nil {
		for _, t := range oc.TargetList {
			if err := w.walkExpr(t, conflictScope, nil, ctes, false, false, false, nil); err != nil {
				return nil, err
			}
		}
		if oc.WhereClause != nil {
			if err := w.walkExpr(oc.WhereClause, conflictScope, nil, ctes, true, false, isRoot, nil); err != nil {
				return nil, err
			}
		}
	}
	for _, r := range ins.ReturningList {
		if err := w.walkExpr(r, scope, nil, ctes, false, false, false, nil); err != nil {
			return nil, err
		}
	}
	return scope, nil
}

func (w *astWalker) applyAliasColnames(cols []ScopeColumn, alias *pg_query.Alias) []ScopeColumn {
	if alias == nil || len(alias.Colnames) == 0 {
		return cols
	}
	out := make([]ScopeColumn, len(cols))
	copy(out, cols)
	for i, cn := range alias.Colnames {
		if i >= len(out) {
			break
		}
		if s := cn.GetString_(); s != nil && s.Sval != "" {
			out[i].DBName = s.Sval
			out[i].GoName = StructName(s.Sval, w.opts)
			out[i].SQLIdent = quotePGIdent(s.Sval)
		}
	}
	return out
}

func (w *astWalker) collectFromNode(node *pg_query.Node, ctes map[string]*ScopeTable, inOuter bool) ([]*ScopeTable, bool, error) {
	if node == nil {
		return nil, false, nil
	}
	switch n := node.GetNode().(type) {
	case *pg_query.Node_RangeVar:
		if tbl := w.tableFromRangeVar(n.RangeVar, ctes); tbl != nil {
			return []*ScopeTable{tbl}, false, nil
		}
		return nil, false, nil

	case *pg_query.Node_JoinExpr:
		left, leftOpaque, err := w.collectFromNode(n.JoinExpr.Larg, ctes, inOuter)
		if err != nil {
			return nil, false, err
		}
		right, rightOpaque, err := w.collectFromNode(n.JoinExpr.Rarg, ctes, inOuter)
		if err != nil {
			return nil, false, err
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
		opaque := leftOpaque || rightOpaque
		if n.JoinExpr.Quals != nil {
			if err := w.walkExpr(n.JoinExpr.Quals, qualifyScopeTables(combined, opaque), nil, ctes, true, false, false, nil); err != nil {
				return nil, false, err
			}
		}
		if n.JoinExpr.Alias != nil && n.JoinExpr.Alias.Aliasname != "" {
			// A JOIN alias (e.g. `(a JOIN b ON ...) AS j`) hides inner table aliases in PostgreSQL.
			var merged []ScopeColumn
			for _, st := range combined {
				merged = append(merged, st.Columns...)
			}
			merged = w.applyAliasColnames(merged, n.JoinExpr.Alias)
			joinTbl := &ScopeTable{
				Alias:     n.JoinExpr.Alias.Aliasname,
				TableName: n.JoinExpr.Alias.Aliasname,
				IsAliased: true,
				Columns:   merged,
			}
			return []*ScopeTable{joinTbl}, opaque, nil
		}
		return combined, opaque, nil

	case *pg_query.Node_RangeSubselect:
		if n.RangeSubselect.Subquery == nil {
			return nil, false, nil
		}
		subSel := n.RangeSubselect.Subquery.GetSelectStmt()
		if subSel == nil {
			return nil, false, nil
		}
		innerScope, err := w.walkSelectStmt(subSel, ctes, false)
		if err != nil {
			return nil, false, err
		}
		alias := "sub"
		if n.RangeSubselect.Alias != nil && n.RangeSubselect.Alias.Aliasname != "" {
			alias = n.RangeSubselect.Alias.Aliasname
		}
		cols := w.resolveSelectColumns(subSel, innerScope)
		cols = w.applyAliasColnames(cols, n.RangeSubselect.Alias)
		subTbl := &ScopeTable{
			Alias:     alias,
			TableName: alias,
			IsAliased: true,
			Columns:   make([]ScopeColumn, 0, len(cols)),
		}
		for _, c := range cols {
			subTbl.Columns = append(subTbl.Columns, ScopeColumn{
				GoName:   StructName(c.DBName, w.opts),
				DBName:   c.DBName,
				SQLIdent: quotePGIdent(c.DBName),
				Type:     c.Type,
			})
		}
		return []*ScopeTable{subTbl}, false, nil

	case *pg_query.Node_RangeFunction:
		// Walk expressions inside set-returning functions (e.g. unnest(ARRAY(SELECT ... WHERE __f)))
		// and mark FROM as having an opaque source so real table columns are qualified.
		for _, fnList := range n.RangeFunction.Functions {
			if list := fnList.GetList(); list != nil {
				for _, item := range list.Items {
					if err := w.walkExpr(item, nil, nil, ctes, false, false, false, nil); err != nil {
						return nil, true, err
					}
				}
			}
		}
		return nil, true, nil

	case *pg_query.Node_RangeTableFunc, *pg_query.Node_RangeTableSample:
		return nil, true, nil
	}
	return nil, false, nil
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
			cols := make([]ScopeColumn, len(cte.Columns))
			copy(cols, cte.Columns)
			cols = w.applyAliasColnames(cols, rv.Alias)
			return &ScopeTable{
				Alias:     alias,
				TableName: cte.TableName,
				IsAliased: isAliased,
				Columns:   cols,
			}
		}
	}
	resolvedSchema, tbl := w.cat.FindTableWithSchema(rv.Schemaname, rv.Relname)
	if tbl == nil {
		return nil
	}
	schema := rv.Schemaname
	if schema == "" {
		schema = resolvedSchema
	}
	st := &ScopeTable{
		Schema:    schema,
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
	st.Columns = w.applyAliasColnames(st.Columns, rv.Alias)
	return st
}

func markScopeTablesNullable(in []*ScopeTable) []*ScopeTable {
	out := make([]*ScopeTable, len(in))
	for i, st := range in {
		cp := &ScopeTable{
			Schema:    st.Schema,
			Alias:     st.Alias,
			TableName: st.TableName,
			IsAliased: st.IsAliased,
			Nullable:  true,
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

func qualifyScopeTables(in []*ScopeTable, forceQualify bool) []*ScopeTable {
	multi := forceQualify || len(in) > 1
	aliasCount := map[string]int{}
	for _, st := range in {
		aliasCount[st.Alias]++
	}
	out := make([]*ScopeTable, len(in))
	for i, st := range in {
		cp := &ScopeTable{
			Schema:    st.Schema,
			Alias:     st.Alias,
			TableName: st.TableName,
			IsAliased: st.IsAliased,
			Nullable:  st.Nullable,
			Columns:   make([]ScopeColumn, len(st.Columns)),
		}
		needSchemaQual := !st.IsAliased && st.Schema != "" && aliasCount[st.Alias] > 1
		if needSchemaQual {
			cp.Alias = st.Schema + "_" + st.TableName
		}
		for j, col := range st.Columns {
			c := col
			switch {
			case needSchemaQual:
				c.SQLIdent = quotePGIdent(st.Schema) + "." + quotePGIdent(st.TableName) + "." + quotePGIdent(col.DBName)
			case multi || st.IsAliased:
				c.SQLIdent = quotePGIdent(st.Alias) + "." + quotePGIdent(col.DBName)
			default:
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
					if prefix != "" && !scopeTableMatchesName(st, "", prefix) {
						continue
					}
					cols = append(cols, st.Columns...)
				}
				continue
			}
			schema, tblName, colName := splitColumnRefFull(cr)
			if sc, ok := lookupScopeColumnFull(fromTables, schema, tblName, colName); ok {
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
			// Unmatched ColumnRef (e.g. from an opaque FROM item like unnest(...) AS x):
			// preserve its column name rather than falling back to synthetic column_N.
			outName := rt.Name
			if outName == "" {
				outName = colName
			}
			if outName != "" {
				cols = append(cols, ScopeColumn{
					GoName:   StructName(outName, w.opts),
					DBName:   outName,
					SQLIdent: quotePGIdent(outName),
					Type:     TypeInfo{FieldGoType: "any", BaseGoType: "any", Kind: KindOther},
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

func filterScopeToGroupBy(sel *pg_query.SelectStmt, scope []*ScopeTable) []*ScopeTable {
	if sel == nil || len(sel.GroupClause) == 0 || len(scope) == 0 {
		return nil
	}
	allowed := map[*ScopeTable]map[string]bool{}
	var collectNode func(node *pg_query.Node)
	collectNode = func(node *pg_query.Node) {
		if node == nil {
			return
		}
		switch n := node.GetNode().(type) {
		case *pg_query.Node_ColumnRef:
			sch, tblName, colName := splitColumnRefFull(n.ColumnRef)
			if tbl, col, ok := lookupScopeTableAndColFull(scope, sch, tblName, colName); ok {
				if allowed[tbl] == nil {
					allowed[tbl] = map[string]bool{}
				}
				allowed[tbl][col.DBName] = true
			}
		case *pg_query.Node_AConst:
			// Positional GROUP BY ordinal (e.g. GROUP BY 1).
			if iv := n.AConst.GetIval(); iv != nil {
				idx := int(iv.Ival) - 1
				if idx >= 0 && idx < len(sel.TargetList) {
					if rt := sel.TargetList[idx].GetResTarget(); rt != nil {
						collectNode(rt.Val)
					}
				}
			}
		case *pg_query.Node_GroupingSet:
			for _, item := range n.GroupingSet.Content {
				collectNode(item)
			}
		case *pg_query.Node_List:
			for _, item := range n.List.Items {
				collectNode(item)
			}
		}
	}
	for _, g := range sel.GroupClause {
		collectNode(g)
	}
	var out []*ScopeTable
	for _, st := range scope {
		cols := allowed[st]
		if len(cols) == 0 {
			continue
		}
		cp := &ScopeTable{
			Schema:    st.Schema,
			Alias:     st.Alias,
			TableName: st.TableName,
			IsAliased: st.IsAliased,
			Nullable:  st.Nullable,
		}
		for _, c := range st.Columns {
			if cols[c.DBName] {
				cp.Columns = append(cp.Columns, c)
			}
		}
		if len(cp.Columns) > 0 {
			out = append(out, cp)
		}
	}
	return out
}

func (w *astWalker) resolveHavingExtras(targets []*pg_query.Node, fromTables []*ScopeTable, isRoot bool) []ScopeColumn {
	rootColByName := map[string]*plugin.Column{}
	if isRoot {
		for _, c := range w.rootCols {
			if c.GetName() != "" {
				rootColByName[c.GetName()] = c
			}
		}
	}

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
		var ti TypeInfo
		if col, ok := rootColByName[rt.Name]; ok && col.GetType() != nil {
			ti = w.cat.ResolveColumnType(col, w.opts)
		}
		if ti.FieldGoType == "" || ti.Kind == KindOther {
			inferred := w.inferExprType(rt.Val, fromTables)
			if ti.FieldGoType == "" || inferred.Kind != KindOther {
				ti = inferred
			}
		}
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
		schema, tbl, col := splitColumnRefFull(n.ColumnRef)
		if sc, ok := lookupScopeColumnFull(fromTables, schema, tbl, col); ok {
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
			var schema, name string
			if len(parts) == 1 {
				name = parts[0]
			} else if len(parts) >= 2 {
				schema = parts[len(parts)-2]
				name = parts[len(parts)-1]
			}
			isArr := len(n.TypeCast.TypeName.ArrayBounds) > 0
			argNullable := w.inferExprType(n.TypeCast.Arg, fromTables).Nullable
			return w.cat.ResolveColumnType(&plugin.Column{
				NotNull:   !argNullable,
				IsArray:   isArr,
				ArrayDims: int32(len(n.TypeCast.TypeName.ArrayBounds)),
				Type:      &plugin.Identifier{Schema: schema, Name: name},
			}, w.opts)
		}
	case *pg_query.Node_FuncCall:
		if len(n.FuncCall.Funcname) > 0 {
			fn := strings.ToLower(n.FuncCall.Funcname[len(n.FuncCall.Funcname)-1].GetString_().GetSval())
			switch fn {
			case "count":
				return TypeInfo{FieldGoType: "int64", BaseGoType: "int64", PGType: "int8", Kind: KindInt}
			case "sum":
				if len(n.FuncCall.Args) > 0 {
					argTI := w.inferExprType(n.FuncCall.Args[0], fromTables)
					switch argTI.Kind {
					case KindFloat:
						return w.cat.ResolveColumnType(&plugin.Column{
							NotNull: false,
							Type:    &plugin.Identifier{Name: "float8"},
						}, w.opts)
					case KindNumeric:
						return w.cat.ResolveColumnType(&plugin.Column{
							NotNull: false,
							Type:    &plugin.Identifier{Name: "numeric"},
						}, w.opts)
					case KindInt:
						// PostgreSQL SUM(bigint/int8) returns numeric; SUM(int2/int4) returns bigint.
						if argTI.PGType == "int8" {
							return w.cat.ResolveColumnType(&plugin.Column{
								NotNull: false,
								Type:    &plugin.Identifier{Name: "numeric"},
							}, w.opts)
						}
					}
				}
				return w.cat.ResolveColumnType(&plugin.Column{
					NotNull: false,
					Type:    &plugin.Identifier{Name: "int8"},
				}, w.opts)
			case "avg":
				if len(n.FuncCall.Args) > 0 {
					argTI := w.inferExprType(n.FuncCall.Args[0], fromTables)
					if argTI.Kind == KindFloat {
						return w.cat.ResolveColumnType(&plugin.Column{
							NotNull: false,
							Type:    &plugin.Identifier{Name: "float8"},
						}, w.opts)
					}
				}
				return w.cat.ResolveColumnType(&plugin.Column{
					NotNull: false,
					Type:    &plugin.Identifier{Name: "numeric"},
				}, w.opts)
			case "min", "max":
				if len(n.FuncCall.Args) > 0 {
					ti := w.inferExprType(n.FuncCall.Args[0], fromTables)
					ti.Nullable = true
					return ti
				}
			case "coalesce", "nullif":
				if len(n.FuncCall.Args) > 0 {
					ti := w.inferExprType(n.FuncCall.Args[0], fromTables)
					if fn == "nullif" {
						ti.Nullable = true
					}
					return ti
				}
			case "string_agg":
				return w.cat.ResolveColumnType(&plugin.Column{
					NotNull: false,
					Type:    &plugin.Identifier{Name: "text"},
				}, w.opts)
			case "concat", "concat_ws", "lower", "upper", "trim", "btrim", "ltrim", "rtrim":
				return TypeInfo{FieldGoType: "string", BaseGoType: "string", PGType: "text", Kind: KindText}
			case "bool_and", "bool_or", "every":
				return w.cat.ResolveColumnType(&plugin.Column{
					NotNull: false,
					Type:    &plugin.Identifier{Name: "bool"},
				}, w.opts)
			case "array_agg":
				if len(n.FuncCall.Args) > 0 {
					argTI := w.inferExprType(n.FuncCall.Args[0], fromTables)
					if argTI.PGType != "" && !argTI.IsArray {
						return w.cat.ResolveColumnType(&plugin.Column{
							NotNull:   false,
							IsArray:   true,
							ArrayDims: 1,
							Type:      &plugin.Identifier{Name: argTI.PGType},
						}, w.opts)
					}
				}
			}
		}
	case *pg_query.Node_CoalesceExpr:
		if len(n.CoalesceExpr.Args) > 0 {
			return w.inferExprType(n.CoalesceExpr.Args[0], fromTables)
		}
	case *pg_query.Node_AConst:
		switch n.AConst.GetVal().(type) {
		case *pg_query.A_Const_Ival:
			return TypeInfo{FieldGoType: "int64", BaseGoType: "int64", PGType: "int8", Kind: KindInt}
		case *pg_query.A_Const_Fval:
			return TypeInfo{FieldGoType: "float64", BaseGoType: "float64", PGType: "float8", Kind: KindFloat}
		case *pg_query.A_Const_Sval:
			return TypeInfo{FieldGoType: "string", BaseGoType: "string", PGType: "text", Kind: KindText}
		case *pg_query.A_Const_Boolval:
			return TypeInfo{FieldGoType: "bool", BaseGoType: "bool", PGType: "bool", Kind: KindBool}
		}
	}
	return TypeInfo{FieldGoType: "any", BaseGoType: "any", Kind: KindOther}
}

func sameScopeTables(a, b []*ScopeTable) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Schema != b[i].Schema || a[i].Alias != b[i].Alias || a[i].TableName != b[i].TableName || len(a[i].Columns) != len(b[i].Columns) {
			return false
		}
		for j := range a[i].Columns {
			if a[i].Columns[j].SQLIdent != b[i].Columns[j].SQLIdent {
				return false
			}
		}
	}
	return true
}

func (w *astWalker) walkExpr(node *pg_query.Node, scope []*ScopeTable, extraCols []ScopeColumn, ctes map[string]*ScopeTable, inBoolPos, negated, inOuter bool, boolCastNode *pg_query.TypeCast) error {
	if node == nil {
		return nil
	}
	switch n := node.GetNode().(type) {
	case *pg_query.Node_BoolExpr:
		childNeg := negated || n.BoolExpr.Boolop == pg_query.BoolExprType_NOT_EXPR
		for _, arg := range n.BoolExpr.Args {
			if err := w.walkExpr(arg, scope, extraCols, ctes, inBoolPos, childNeg, inOuter, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_TypeCast:
		if inBoolPos && isBoolTypeName(n.TypeCast.TypeName) {
			return w.walkExpr(n.TypeCast.Arg, scope, extraCols, ctes, true, negated, inOuter, n.TypeCast)
		}
		return w.walkExpr(n.TypeCast.Arg, scope, extraCols, ctes, false, false, inOuter, nil)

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
		if w.inCaseWhen {
			return fmt.Errorf("query %q: filter parameter %q cannot be used in a CASE WHEN condition (an empty filter fails closed to FALSE, allowing a later WHEN/ELSE branch to match all rows)", w.queryName, name)
		}
		if negated || w.inNegated {
			return fmt.Errorf("query %q: filter parameter %q cannot be negated in SQL (an empty filter fails closed to FALSE, so negating it or placing it inside NOT EXISTS / NOT IN / ALL / EXCEPT would match all rows; use f.Not(...) in Go instead)", w.queryName, name)
		}
		sp, err := w.findParamSpan(n.ParamRef, boolCastNode)
		if err != nil {
			return err
		}
		if existing, ok := w.slotsByNum[int(n.ParamRef.Number)]; ok {
			if !sameScopeTables(existing.Tables, scope) {
				return fmt.Errorf("query %q: filter parameter %q cannot be reused across incompatible table scopes; use distinct filter parameters", w.queryName, name)
			}
			existing.Spans = append(existing.Spans, sp)
			return nil
		}
		slot := &FilterSlot{
			OrigParamNum: int(n.ParamRef.Number),
			ParamName:    name,
			SlotKey:      stripped,
			InOuter:      inOuter,
			Tables:       scope,
			ExtraCols:    extraCols,
			Spans:        []textSpan{sp},
		}
		w.slotsByNum[int(n.ParamRef.Number)] = slot
		w.slots = append(w.slots, slot)
		return nil

	case *pg_query.Node_SubLink:
		if n.SubLink.Testexpr != nil {
			if err := w.walkExpr(n.SubLink.Testexpr, scope, extraCols, ctes, false, false, false, nil); err != nil {
				return err
			}
		}
		if n.SubLink.Subselect != nil {
			if sel := n.SubLink.Subselect.GetSelectStmt(); sel != nil {
				prevNeg := w.inNegated
				if negated || n.SubLink.SubLinkType == pg_query.SubLinkType_ALL_SUBLINK {
					w.inNegated = true
				}
				_, err := w.walkSelectStmt(sel, ctes, false)
				w.inNegated = prevNeg
				if err != nil {
					return err
				}
			}
		}

	case *pg_query.Node_AExpr:
		if err := w.walkExpr(n.AExpr.Lexpr, scope, extraCols, ctes, false, false, false, nil); err != nil {
			return err
		}
		if err := w.walkExpr(n.AExpr.Rexpr, scope, extraCols, ctes, false, false, false, nil); err != nil {
			return err
		}

	case *pg_query.Node_FuncCall:
		for _, arg := range n.FuncCall.Args {
			if err := w.walkExpr(arg, scope, extraCols, ctes, false, false, false, nil); err != nil {
				return err
			}
		}
		if n.FuncCall.AggFilter != nil {
			if err := w.walkExpr(n.FuncCall.AggFilter, scope, extraCols, ctes, true, false, false, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_ResTarget:
		return w.walkExpr(n.ResTarget.Val, scope, extraCols, ctes, false, false, false, nil)

	case *pg_query.Node_CaseExpr:
		if err := w.walkExpr(n.CaseExpr.Arg, scope, extraCols, ctes, false, false, false, nil); err != nil {
			return err
		}
		for _, a := range n.CaseExpr.Args {
			if cw := a.GetCaseWhen(); cw != nil {
				prevCaseWhen := w.inCaseWhen
				if n.CaseExpr.Arg == nil {
					w.inCaseWhen = true
				}
				err := w.walkExpr(cw.Expr, scope, extraCols, ctes, n.CaseExpr.Arg == nil, negated, inOuter, nil)
				w.inCaseWhen = prevCaseWhen
				if err != nil {
					return err
				}
				if err := w.walkExpr(cw.Result, scope, extraCols, ctes, inBoolPos, negated, inOuter, nil); err != nil {
					return err
				}
			}
		}
		if err := w.walkExpr(n.CaseExpr.Defresult, scope, extraCols, ctes, inBoolPos, negated, inOuter, nil); err != nil {
			return err
		}

	case *pg_query.Node_CoalesceExpr:
		for _, arg := range n.CoalesceExpr.Args {
			if err := w.walkExpr(arg, scope, extraCols, ctes, false, false, false, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_NullTest:
		return w.walkExpr(n.NullTest.Arg, scope, extraCols, ctes, false, false, false, nil)

	case *pg_query.Node_BooleanTest:
		childNeg := negated
		switch n.BooleanTest.Booltesttype {
		case pg_query.BoolTestType_IS_FALSE, pg_query.BoolTestType_IS_NOT_TRUE,
			pg_query.BoolTestType_IS_UNKNOWN, pg_query.BoolTestType_IS_NOT_UNKNOWN:
			childNeg = true
		}
		return w.walkExpr(n.BooleanTest.Arg, scope, extraCols, ctes, true, childNeg, inOuter, nil)

	case *pg_query.Node_MinMaxExpr:
		for _, arg := range n.MinMaxExpr.Args {
			if err := w.walkExpr(arg, scope, extraCols, ctes, false, false, false, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_List:
		for _, item := range n.List.Items {
			if err := w.walkExpr(item, scope, extraCols, ctes, false, false, false, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_RowExpr:
		for _, arg := range n.RowExpr.Args {
			if err := w.walkExpr(arg, scope, extraCols, ctes, false, false, false, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_AArrayExpr:
		for _, elem := range n.AArrayExpr.Elements {
			if err := w.walkExpr(elem, scope, extraCols, ctes, false, false, false, nil); err != nil {
				return err
			}
		}

	case *pg_query.Node_AIndirection:
		if err := w.walkExpr(n.AIndirection.Arg, scope, extraCols, ctes, false, false, false, nil); err != nil {
			return err
		}
		for _, ind := range n.AIndirection.Indirection {
			if err := w.walkExpr(ind, scope, extraCols, ctes, false, false, false, nil); err != nil {
				return err
			}
		}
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

func resolveReturnType(aq *AnalyzedQuery, cat *CatalogIndex, opts *Options, rootStmt *pg_query.Node, outerTables []*ScopeTable, sqlText string, tokens []*pg_query.ScanToken) error {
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
		srcSchema, srcTbl, srcCol := targetSourceRefFull(targetNodes, 0)
		orderExpr, orderHasParam, orderIsSRF, orderIsConst, orderHasWindow, orderHasAgg := targetComputedOrderExpr(targetNodes, 0)
		isUnnamed := c.GetName() == "" && targetExplicitAlias(targetNodes, 0) == ""
		aq.SelectCols = []SelectColumn{{
			Index:             0,
			GoName:            StructName(ColumnName(c, 0), opts),
			FieldPath:         "",
			SQLExpr:           expr,
			OrderExpr:         orderExpr,
			OrderHasParam:     orderHasParam,
			OrderIsSRF:        orderIsSRF,
			OrderIsConst:      orderIsConst,
			OrderHasWindow:    orderHasWindow,
			OrderHasAggregate: orderHasAgg,
			IsUnnamed:         isUnnamed,
			DBName:            ColumnName(c, 0),
			SourceSchema:      srcSchema,
			SourceTable:       srcTbl,
			SourceCol:         srcCol,
			Type:              ti,
		}}
		return nil
	}

	aq.ReturnKind = ReturnStruct
	aq.ReturnIsPointer = opts.EmitResultStructPointers

	// Check if built-in sqlc reuses a model struct.
	if ms := cat.MatchModelStruct(cols, opts); ms != nil {
		aq.ReturnType = ms.Name
		aq.ReturnIsModel = true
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
	// Keep RowFields dedup separate from SelectCol constant GoName dedup so embedded
	// fields (e.g. User.ID -> UserID) never rename unrelated top-level RowFields (like o.user_id),
	// while still deduplicating embed struct field names (e.g. User) against non-embed RowFields.
	aq.ReturnType = aq.Query.GetName() + "Row"
	rowUsedGoNames := map[string]bool{}
	rowSeenBase := map[string]int{}
	selUsedGoNames := map[string]bool{}
	selSeenBase := map[string]int{}

	nextUnique := func(base string, used map[string]bool, seen map[string]int) string {
		seen[base]++
		name := base
		if seen[base] > 1 || used[name] {
			for n := max(seen[base], 2); ; n++ {
				cand := fmt.Sprintf("%s_%d", base, n)
				if !used[cand] {
					name = cand
					break
				}
			}
		}
		used[name] = true
		return name
	}

	targetIdx := 0
	for i := 0; i < len(cols); i++ {
		c := cols[i]
		if emb := c.GetEmbedTable(); emb != nil {
			ms := cat.FindModel(emb)
			if ms != nil && len(ms.Fields) > 0 {
				expanded := isExpandedEmbedGroup(cols, i, emb, ms, cat.DefaultSchema)

				embedStructField := nextUnique(ms.Name, rowUsedGoNames, rowSeenBase)

				tableSchema, tableAlias := "", ""
				for k := range ms.Fields {
					if sch, tbl, _ := targetSourceRefFull(targetNodes, targetIdx+k); tbl != "" {
						tableSchema, tableAlias = sch, tbl
						break
					}
				}
				effSchema := tableSchema
				if effSchema == "" {
					effSchema = emb.GetSchema()
				}
				if effSchema == "" {
					effSchema = cat.DefaultSchema
				}

				var expandedCols []*plugin.Column
				if expanded {
					expandedCols = cols[i : i+len(ms.Fields)]
				}
				nullable := isEmbedGroupNullable(expandedCols, ms, effSchema, emb.GetName(), tableAlias, outerTables)

				eg := &EmbedGroup{
					Index:      len(aq.EmbedGroups),
					FieldName:  embedStructField,
					ModelType:  ms.Name,
					Nullable:   nullable,
					TableAlias: tableAlias,
					ColIndices: make([]int, 0, len(ms.Fields)),
				}
				aq.EmbedGroups = append(aq.EmbedGroups, eg)

				rowType := ms.Name
				if nullable {
					rowType = "*" + ms.Name
				}
				aq.RowFields = append(aq.RowFields, RowField{
					Name: embedStructField,
					Type: rowType,
				})

				for k, mf := range ms.Fields {
					tIdx := targetIdx + k
					selIdx := len(aq.SelectCols)
					var qc *plugin.Column
					if expanded {
						qc = cols[i+k]
					}
					expr := ""
					if tIdx < len(targetExprs) {
						expr = targetExprs[tIdx]
					} else {
						expr = quotePGIdent(mf.DBName)
					}
					srcSch, srcTbl, _ := targetSourceRefFull(targetNodes, tIdx)
					if srcTbl == "" {
						srcSch, srcTbl = tableSchema, tableAlias
					}

					modelTI := cat.ResolveColumnType(mf.Column, opts)
					var selTI TypeInfo
					if nullable {
						selTI = resolveNullableQueryColumnType(cat, qc, mf.Column, opts)
					} else if expanded {
						selTI = cat.ResolveColumnType(qc, opts)
					} else {
						selTI = modelTI
					}

					goName := nextUnique(embedStructField+mf.Name, selUsedGoNames, selSeenBase)
					eg.ColIndices = append(eg.ColIndices, selIdx)
					aq.SelectCols = append(aq.SelectCols, SelectColumn{
						Index:          selIdx,
						GoName:         goName,
						FieldPath:      embedStructField + "." + mf.Name,
						EmbedGroup:     eg,
						EmbedFieldName: mf.Name,
						ModelFieldType: modelTI,
						SQLExpr:        expr,
						DBName:         mf.DBName,
						SourceSchema:   srcSch,
						SourceTable:    srcTbl,
						SourceCol:      mf.DBName,
						Type:           selTI,
					})
				}
				targetIdx += len(ms.Fields)
				if expanded {
					i += len(ms.Fields) - 1
				}
				continue
			}
		}

		ti := cat.ResolveColumnType(c, opts)
		selIdx := len(aq.SelectCols)
		colName := ColumnName(c, i)
		expr := ""
		if targetIdx < len(targetExprs) {
			expr = targetExprs[targetIdx]
		} else {
			expr = quotePGIdent(colName)
		}
		srcSch, srcTbl, srcCol := targetSourceRefFull(targetNodes, targetIdx)
		orderExpr, orderHasParam, orderIsSRF, orderIsConst, orderHasWindow, orderHasAgg := targetComputedOrderExpr(targetNodes, targetIdx)
		isUnnamed := c.GetName() == "" && targetExplicitAlias(targetNodes, targetIdx) == ""
		targetIdx++

		baseFieldName := StructName(colName, opts)
		if baseFieldName == "" || baseFieldName == "_" {
			baseFieldName = fmt.Sprintf("Column_%d", i+1)
		}
		fieldName := nextUnique(baseFieldName, rowUsedGoNames, rowSeenBase)
		selGoName := nextUnique(fieldName, selUsedGoNames, selSeenBase)
		aq.RowFields = append(aq.RowFields, RowField{
			Name: fieldName,
			Type: ti.FieldGoType,
		})
		aq.SelectCols = append(aq.SelectCols, SelectColumn{
			Index:             selIdx,
			GoName:            selGoName,
			FieldPath:         fieldName,
			SQLExpr:           expr,
			OrderExpr:         orderExpr,
			OrderHasParam:     orderHasParam,
			OrderIsSRF:        orderIsSRF,
			OrderIsConst:      orderIsConst,
			OrderHasWindow:    orderHasWindow,
			OrderHasAggregate: orderHasAgg,
			IsUnnamed:         isUnnamed,
			DBName:            colName,
			SourceSchema:      srcSch,
			SourceTable:       srcTbl,
			SourceCol:         srcCol,
			Type:              ti,
		})
	}
	return nil
}

// isExpandedEmbedGroup returns true when cols[start:] already contains one plugin.Column
// per model field (synthetic test fixtures), as opposed to sqlc's standard single
// EmbedTable placeholder column per sqlc.embed(alias).
func isExpandedEmbedGroup(cols []*plugin.Column, start int, emb *plugin.Identifier, ms *ModelStruct, defaultSchema string) bool {
	if len(ms.Fields) == 0 || start+len(ms.Fields) > len(cols) {
		return false
	}
	for k, mf := range ms.Fields {
		c := cols[start+k]
		if !sdk.SameTableName(c.GetEmbedTable(), emb, defaultSchema) {
			return false
		}
		if c.GetType() == nil || c.GetType().GetName() == "" {
			return false
		}
		if c.GetName() != mf.DBName {
			return false
		}
	}
	return true
}

func isEmbedGroupNullable(expandedCols []*plugin.Column, ms *ModelStruct, tableSchema, tableName, tableAlias string, outerTables []*ScopeTable) bool {
	// 1. Check outermost SQL AST JoinExpr nullability for this schema+table/alias.
	if tableAlias != "" {
		for _, st := range outerTables {
			if scopeTableMatchesName(st, tableSchema, tableAlias) {
				if st.Nullable {
					return true
				}
				break
			}
		}
	} else {
		for _, st := range outerTables {
			if st.TableName == tableName && (tableSchema == "" || st.Schema == "" || st.Schema == tableSchema) && st.Nullable {
				return true
			}
		}
	}

	// 2. When per-column nullability metadata is present (expanded embed columns),
	// also detect if any catalog NOT NULL non-array column became nullable in query.Columns.
	for k, mf := range ms.Fields {
		if k >= len(expandedCols) || mf.Column == nil {
			continue
		}
		if mf.Column.GetNotNull() && !mf.Column.GetIsArray() && !expandedCols[k].GetNotNull() {
			return true
		}
	}
	return false
}

func resolveNullableQueryColumnType(cat *CatalogIndex, qc, catalogCol *plugin.Column, opts *Options) TypeInfo {
	src := qc
	if src == nil || src.GetType() == nil || src.GetType().GetName() == "" {
		src = catalogCol
	}
	if src == nil {
		return TypeInfo{FieldGoType: "any", BaseGoType: "any", Kind: KindOther, Nullable: true}
	}
	tbl := src.GetTable()
	if tbl == nil && catalogCol != nil {
		tbl = catalogCol.GetTable()
	}
	return cat.ResolveColumnType(&plugin.Column{
		Name:         src.GetName(),
		NotNull:      false,
		IsArray:      src.GetIsArray(),
		ArrayDims:    src.GetArrayDims(),
		Type:         src.GetType(),
		Table:        tbl,
		OriginalName: src.GetOriginalName(),
	}, opts)
}

func analyzeSelect(aq *AnalyzedQuery, rootStmt *pg_query.Node, sqlText string, tokens []*pg_query.ScanToken) (textSpan, error) {
	if aq.ReturnKind == ReturnNone || len(aq.SelectCols) == 0 {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: select requires a row-returning query (:one or :many)", aq.Query.GetName())
	}
	if sel := rootStmt.GetSelectStmt(); sel != nil && sel.Op != pg_query.SetOperation_SETOP_NONE {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: select is not supported on UNION/INTERSECT/EXCEPT queries", aq.Query.GetName())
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

var pgSetReturningFuncs = map[string]bool{
	"unnest":                    true,
	"generate_series":           true,
	"generate_subscripts":       true,
	"json_each":                 true,
	"json_each_text":            true,
	"jsonb_each":                true,
	"jsonb_each_text":           true,
	"json_array_elements":       true,
	"json_array_elements_text":  true,
	"jsonb_array_elements":      true,
	"jsonb_array_elements_text": true,
	"json_object_keys":          true,
	"jsonb_object_keys":         true,
	"regexp_matches":            true,
	"regexp_split_to_table":     true,
	"string_to_table":           true,
	"pg_ls_dir":                 true,
	"pg_tablespace_databases":   true,
}

func nodeHasSRF(node *pg_query.Node) bool {
	if node == nil {
		return false
	}
	switch n := node.GetNode().(type) {
	case *pg_query.Node_FuncCall:
		if len(n.FuncCall.Funcname) > 0 {
			fn := strings.ToLower(n.FuncCall.Funcname[len(n.FuncCall.Funcname)-1].GetString_().GetSval())
			if pgSetReturningFuncs[fn] {
				return true
			}
		}
		for _, a := range n.FuncCall.Args {
			if nodeHasSRF(a) {
				return true
			}
		}
	case *pg_query.Node_TypeCast:
		return nodeHasSRF(n.TypeCast.Arg)
	case *pg_query.Node_AExpr:
		return nodeHasSRF(n.AExpr.Lexpr) || nodeHasSRF(n.AExpr.Rexpr)
	case *pg_query.Node_CoalesceExpr:
		for _, a := range n.CoalesceExpr.Args {
			if nodeHasSRF(a) {
				return true
			}
		}
	}
	return false
}

var pgAggregateFuncs = map[string]bool{
	"count": true, "sum": true, "avg": true, "min": true, "max": true,
	"string_agg": true, "array_agg": true, "json_agg": true, "jsonb_agg": true,
	"json_object_agg": true, "jsonb_object_agg": true, "bool_and": true,
	"bool_or": true, "every": true, "bit_and": true, "bit_or": true,
	"bit_xor": true, "xmlagg": true, "percentile_cont": true, "percentile_disc": true,
	"mode": true, "stddev": true, "stddev_pop": true, "stddev_samp": true,
	"variance": true, "var_pop": true, "var_samp": true,
}

func nodeHasAggregate(node *pg_query.Node) bool {
	if node == nil {
		return false
	}
	switch n := node.GetNode().(type) {
	case *pg_query.Node_ResTarget:
		return nodeHasAggregate(n.ResTarget.Val)
	case *pg_query.Node_FuncCall:
		if n.FuncCall.Over != nil {
			// Window function, not a query-level aggregate.
			return false
		}
		if len(n.FuncCall.Funcname) > 0 {
			fn := strings.ToLower(n.FuncCall.Funcname[len(n.FuncCall.Funcname)-1].GetString_().GetSval())
			if pgAggregateFuncs[fn] || n.FuncCall.AggStar || n.FuncCall.AggFilter != nil {
				return true
			}
		}
		for _, a := range n.FuncCall.Args {
			if nodeHasAggregate(a) {
				return true
			}
		}
	case *pg_query.Node_TypeCast:
		return nodeHasAggregate(n.TypeCast.Arg)
	case *pg_query.Node_AExpr:
		return nodeHasAggregate(n.AExpr.Lexpr) || nodeHasAggregate(n.AExpr.Rexpr)
	case *pg_query.Node_CoalesceExpr:
		for _, a := range n.CoalesceExpr.Args {
			if nodeHasAggregate(a) {
				return true
			}
		}
	case *pg_query.Node_CaseExpr:
		if nodeHasAggregate(n.CaseExpr.Arg) || nodeHasAggregate(n.CaseExpr.Defresult) {
			return true
		}
		for _, a := range n.CaseExpr.Args {
			if cw := a.GetCaseWhen(); cw != nil {
				if nodeHasAggregate(cw.Expr) || nodeHasAggregate(cw.Result) {
					return true
				}
			}
		}
	}
	return false
}

func targetExplicitAlias(targetNodes []*pg_query.Node, idx int) string {
	if idx < 0 || idx >= len(targetNodes) {
		return ""
	}
	if rt := targetNodes[idx].GetResTarget(); rt != nil {
		return rt.Name
	}
	return ""
}

func nodeHasWindow(node *pg_query.Node) bool {
	if node == nil {
		return false
	}
	switch n := node.GetNode().(type) {
	case *pg_query.Node_ResTarget:
		return nodeHasWindow(n.ResTarget.Val)
	case *pg_query.Node_FuncCall:
		if n.FuncCall.Over != nil {
			return true
		}
		for _, a := range n.FuncCall.Args {
			if nodeHasWindow(a) {
				return true
			}
		}
	case *pg_query.Node_TypeCast:
		return nodeHasWindow(n.TypeCast.Arg)
	case *pg_query.Node_AExpr:
		return nodeHasWindow(n.AExpr.Lexpr) || nodeHasWindow(n.AExpr.Rexpr)
	case *pg_query.Node_CoalesceExpr:
		for _, a := range n.CoalesceExpr.Args {
			if nodeHasWindow(a) {
				return true
			}
		}
	case *pg_query.Node_CaseExpr:
		if nodeHasWindow(n.CaseExpr.Arg) || nodeHasWindow(n.CaseExpr.Defresult) {
			return true
		}
		for _, a := range n.CaseExpr.Args {
			if cw := a.GetCaseWhen(); cw != nil {
				if nodeHasWindow(cw.Expr) || nodeHasWindow(cw.Result) {
					return true
				}
			}
		}
	}
	return false
}

func targetComputedOrderExpr(targetNodes []*pg_query.Node, idx int) (expr string, hasParam, isSRF, isConst, hasWindow, hasAgg bool) {
	if idx < 0 || idx >= len(targetNodes) {
		return "", false, false, false, false, false
	}
	rt := targetNodes[idx].GetResTarget()
	if rt == nil || rt.Val == nil {
		return "", false, false, false, false, false
	}
	// Plain column references already resolve to their qualified column identifier.
	if rt.Val.GetColumnRef() != nil {
		return "", false, false, false, false, false
	}
	// Bare constants (1 AS kind, 'y' AS raw) are either ordinal positions or illegal in ORDER BY.
	if rt.Val.GetAConst() != nil {
		return "", false, false, true, false, false
	}
	if nodeHasSRF(rt.Val) {
		return "", false, true, false, false, false
	}
	hasWindow = nodeHasWindow(rt.Val)
	hasAgg = nodeHasAggregate(rt.Val)
	res, err := pg_query.Deparse(&pg_query.ParseResult{
		Stmts: []*pg_query.RawStmt{{
			Stmt: &pg_query.Node{Node: &pg_query.Node_SelectStmt{
				SelectStmt: &pg_query.SelectStmt{
					TargetList: []*pg_query.Node{{
						Node: &pg_query.Node_ResTarget{
							ResTarget: &pg_query.ResTarget{Val: rt.Val},
						},
					}},
				},
			}},
		}},
	})
	if err != nil {
		return "", false, false, false, hasWindow, hasAgg
	}
	expr = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(res), "SELECT "))
	if expr == "" {
		return "", false, false, false, hasWindow, hasAgg
	}
	if sr, err := pg_query.Scan(expr); err == nil {
		for _, tok := range filterCodeTokens(sr.Tokens) {
			if tok.Token == pg_query.Token_PARAM {
				return "", true, false, false, hasWindow, hasAgg
			}
		}
	}
	return expr, false, false, false, hasWindow, hasAgg
}

func isPlainSelectDistinct(sel *pg_query.SelectStmt) bool {
	return sel != nil && len(sel.DistinctClause) == 1 && sel.DistinctClause[0].GetNode() == nil
}

func hasGroupOrAggregate(sel *pg_query.SelectStmt) bool {
	if sel == nil {
		return false
	}
	if len(sel.GroupClause) > 0 || sel.HavingClause != nil {
		return true
	}
	for _, t := range sel.TargetList {
		if nodeHasAggregate(t) {
			return true
		}
	}
	return false
}

func analyzeOrder(aq *AnalyzedQuery, rootStmt *pg_query.Node, outerTables []*ScopeTable, sqlText string, tokens []*pg_query.ScanToken, opts *Options) (textSpan, error) {
	sel := rootStmt.GetSelectStmt()
	if sel == nil {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: order is only supported on SELECT queries", aq.Query.GetName())
	}

	switch {
	case sel.Op != pg_query.SetOperation_SETOP_NONE:
		// UNION/INTERSECT/EXCEPT ORDER BY can only reference unqualified named output columns.
		aq.IsSetOp = true
		aq.OrderTables = nil
		seen := map[string]struct{}{}
		for _, sc := range aq.SelectCols {
			if sc.IsUnnamed || !supportsOrderBy(sc.Type) {
				continue
			}
			if _, ok := seen[sc.DBName]; ok {
				continue
			}
			seen[sc.DBName] = struct{}{}
			aq.OrderCols = append(aq.OrderCols, OrderColumn{
				GoName:  sc.GoName,
				SQLExpr: quotePGIdent(sc.DBName),
			})
		}

	case isPlainSelectDistinct(sel), hasGroupOrAggregate(sel):
		// In SELECT DISTINCT, only SELECT list expressions are legal in ORDER BY.
		// In GROUP BY / aggregate queries, only grouped columns and SELECT list expressions are legal.
		aq.OrderTables = outerTables
		multiTable := len(outerTables) > 1
		seen := map[string]struct{}{}
		if !isPlainSelectDistinct(sel) {
			for _, g := range sel.GroupClause {
				if cr := g.GetColumnRef(); cr != nil {
					sch, tblName, colName := splitColumnRefFull(cr)
					if tbl, col, ok := lookupScopeTableAndColFull(outerTables, sch, tblName, colName); ok {
						if !supportsOrderBy(col.Type) {
							continue
						}
						if _, dup := seen[col.SQLIdent]; dup {
							continue
						}
						seen[col.SQLIdent] = struct{}{}
						tblAlias := ""
						if multiTable {
							tblAlias = tbl.Alias
						}
						aq.OrderCols = append(aq.OrderCols, OrderColumn{
							GoName:      col.GoName,
							TableAlias:  tblAlias,
							SQLExpr:     col.SQLIdent,
							SourceTable: tbl.Alias,
							SourceCol:   col.DBName,
						})
					}
				}
			}
		}
		for _, sc := range aq.SelectCols {
			if sc.OrderIsConst || !supportsOrderBy(sc.Type) {
				continue
			}
			if sc.SourceCol != "" {
				if tbl, col, ok := lookupScopeTableAndColFull(outerTables, sc.SourceSchema, sc.SourceTable, sc.SourceCol); ok {
					if !supportsOrderBy(col.Type) {
						continue
					}
					if _, dup := seen[col.SQLIdent]; dup {
						continue
					}
					seen[col.SQLIdent] = struct{}{}
					tblAlias := ""
					if multiTable {
						tblAlias = tbl.Alias
					}
					aq.OrderCols = append(aq.OrderCols, OrderColumn{
						GoName:      col.GoName,
						TableAlias:  tblAlias,
						SQLExpr:     col.SQLIdent,
						SourceTable: tbl.Alias,
						SourceCol:   col.DBName,
					})
					continue
				}
			}
			if aq.Directives.Select && (sc.OrderHasParam || sc.OrderIsSRF) {
				continue
			}
			expr := sc.OrderExpr
			if expr == "" {
				if sc.IsUnnamed {
					continue
				}
				expr = quotePGIdent(sc.DBName)
			}
			if _, dup := seen[expr]; dup {
				continue
			}
			seen[expr] = struct{}{}
			aq.OrderCols = append(aq.OrderCols, OrderColumn{
				GoName:       sc.GoName,
				SQLExpr:      expr,
				HasWindow:    sc.OrderHasWindow,
				HasAggregate: sc.OrderHasAggregate,
			})
		}

	default:
		aq.OrderTables = outerTables
		seenExpr := map[string]struct{}{}
		orderIdxByCol := map[string]int{}
		multiTable := len(outerTables) > 1

		for _, st := range outerTables {
			for _, col := range st.Columns {
				if !supportsOrderBy(col.Type) {
					continue
				}
				tblAlias := ""
				if multiTable {
					tblAlias = st.Alias
				}
				orderIdxByCol[col.DBName] = len(aq.OrderCols)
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
		// Use the underlying deparsed SQL expression when available so ordering still works even if
		// -- dynamic: select omits that column from the SELECT list.
		for _, sc := range aq.SelectCols {
			if sc.OrderIsConst || !supportsOrderBy(sc.Type) {
				continue
			}
			if sc.OrderExpr != "" {
				if !multiTable {
					if idx, shadowed := orderIdxByCol[sc.DBName]; shadowed {
						aq.OrderCols[idx].SQLExpr = sc.OrderExpr
						aq.OrderCols[idx].HasWindow = sc.OrderHasWindow
						aq.OrderCols[idx].HasAggregate = sc.OrderHasAggregate
						seenExpr[sc.OrderExpr] = struct{}{}
						continue
					}
				}
				if _, ok := seenExpr[sc.OrderExpr]; ok {
					continue
				}
				aq.OrderCols = append(aq.OrderCols, OrderColumn{
					GoName:       sc.GoName,
					SQLExpr:      sc.OrderExpr,
					HasWindow:    sc.OrderHasWindow,
					HasAggregate: sc.OrderHasAggregate,
				})
				seenExpr[sc.OrderExpr] = struct{}{}
				seenExpr[sc.DBName] = struct{}{}
				continue
			}
			if _, ok := seenExpr[sc.DBName]; ok {
				continue
			}
			if sc.SourceCol != "" {
				if _, ok := seenExpr[sc.SourceCol]; ok {
					continue
				}
			}
			if sc.IsUnnamed || (aq.Directives.Select && (sc.OrderHasParam || sc.OrderIsSRF)) {
				continue
			}
			aq.OrderCols = append(aq.OrderCols, OrderColumn{
				GoName:       sc.GoName,
				SQLExpr:      quotePGIdent(sc.DBName),
				HasWindow:    sc.OrderHasWindow,
				HasAggregate: sc.OrderHasAggregate,
			})
			seenExpr[sc.DBName] = struct{}{}
		}
	}

	orderStart, orderEnd, found := findOuterOrderBySpan(sqlText, tokens)
	if found {
		aq.FallbackOrderSQL = strings.TrimSpace(sqlText[orderStart:orderEnd])
		return textSpan{Start: orderStart, End: orderEnd, Kind: SegOrder}, nil
	}
	insertPos := findOuterOrderInsertPos(sqlText, tokens)
	return textSpan{Start: insertPos, End: insertPos, Kind: SegOrder}, nil
}

func scopeTableMatchesName(st *ScopeTable, schema, tblName string) bool {
	if schema != "" && st.Schema != "" && st.Schema != schema {
		return false
	}
	if st.IsAliased {
		return st.Alias == tblName
	}
	return st.Alias == tblName || st.TableName == tblName
}

func lookupScopeTableAndColFull(tables []*ScopeTable, schema, tblName, colName string) (*ScopeTable, ScopeColumn, bool) {
	for _, st := range tables {
		if tblName != "" && !scopeTableMatchesName(st, schema, tblName) {
			continue
		}
		for _, c := range st.Columns {
			if c.DBName == colName {
				return st, c, true
			}
		}
	}
	return nil, ScopeColumn{}, false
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
	aq.UpdateTableAlias = upd.Relation.Relname
	hasExplicitAlias := false
	if upd.Relation.Alias != nil && upd.Relation.Alias.Aliasname != "" {
		aq.UpdateTableAlias = upd.Relation.Alias.Aliasname
		hasExplicitAlias = true
	}

	colByName := make(map[string]*plugin.Column, len(tbl.GetColumns()))
	for _, c := range tbl.GetColumns() {
		colByName[c.GetName()] = c
	}

	setStart, setEnd, setItemExprs, err := findUpdateSetSpan(sqlText, tokens)
	if err != nil {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: update: %w", aq.Query.GetName(), err)
	}

	// Group pg_query ResTargets by textual SET item: a multi-column assignment like
	// `SET (a, b) = ($1, $2)` expands to N ResTargets sharing MultiAssignRef (Colno 1..N)
	// for a single comma-separated textual item.
	type setTargetGroup struct {
		targets []*pg_query.ResTarget
	}
	var groups []setTargetGroup
	for _, targetNode := range upd.TargetList {
		rt := targetNode.GetResTarget()
		if rt == nil {
			continue
		}
		if mar := rt.Val.GetMultiAssignRef(); mar != nil && mar.Colno > 1 && len(groups) > 0 {
			groups[len(groups)-1].targets = append(groups[len(groups)-1].targets, rt)
			continue
		}
		groups = append(groups, setTargetGroup{targets: []*pg_query.ResTarget{rt}})
	}
	if len(setItemExprs) != len(groups) {
		return textSpan{}, fmt.Errorf("query %q: -- dynamic: update: SET item count mismatch (%d vs %d)", aq.Query.GetName(), len(setItemExprs), len(groups))
	}

	var dynamicColNames []string
	seenDyn := map[string]struct{}{}
	lockedFixedCols := map[string]bool{}
	for i, grp := range groups {
		if len(grp.targets) == 1 && isSelfAssignment(grp.targets[0], upd.Relation.Schemaname, aq.UpdateTable, aq.UpdateTableAlias, hasExplicitAlias, cat.DefaultSchema) {
			rt := grp.targets[0]
			if _, ok := seenDyn[rt.Name]; !ok {
				dynamicColNames = append(dynamicColNames, rt.Name)
				seenDyn[rt.Name] = struct{}{}
			}
		} else {
			fixedCol := ""
			if len(grp.targets) == 1 && len(grp.targets[0].Indirection) == 0 {
				fixedCol = quotePGIdent(grp.targets[0].Name)
			} else {
				// Non-overridable multi-column tuple or subscript assignments (e.g. (a, b) = (...)
				// or tags[1] = ...) cannot be replaced by single-column dynamic Set handles without
				// triggering PostgreSQL "multiple assignments to same column".
				for _, rt := range grp.targets {
					if rt.Name != "" {
						lockedFixedCols[rt.Name] = true
					}
				}
			}
			aq.FixedSets = append(aq.FixedSets, FixedSetAssignment{
				Col:  fixedCol,
				Expr: strings.TrimSpace(setItemExprs[i]),
			})
		}
	}

	if aq.Directives.UpdateAll {
		for _, c := range tbl.GetColumns() {
			if lockedFixedCols[c.GetName()] {
				continue
			}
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
			if lockedFixedCols[name] {
				return textSpan{}, fmt.Errorf("query %q: column %q is already assigned in a fixed multi-column or subscript SET expression and cannot also be dynamically updated", aq.Query.GetName(), name)
			}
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

func isSelfAssignment(rt *pg_query.ResTarget, targetSchema, targetTable, targetAlias string, hasExplicitAlias bool, defaultSchema string) bool {
	if rt == nil || rt.Val == nil || rt.Name == "" || len(rt.Indirection) > 0 {
		return false
	}
	cr := rt.Val.GetColumnRef()
	if cr == nil {
		return false
	}
	schema, tbl, col := splitColumnRefFull(cr)
	if col != rt.Name {
		return false
	}
	if tbl == "" {
		return true
	}
	if schema != "" {
		if hasExplicitAlias {
			return false
		}
		effSchema := targetSchema
		if effSchema == "" {
			effSchema = defaultSchema
		}
		return schema == effSchema && tbl == targetTable
	}
	if targetAlias != "" {
		return tbl == targetAlias
	}
	return tbl == targetTable
}

func describeSpanOverlapError(aq *AnalyzedQuery, a, b textSpan) error {
	var filterSpan, otherSpan textSpan
	switch {
	case a.Kind == SegFilter && b.Kind != SegFilter:
		filterSpan, otherSpan = a, b
	case b.Kind == SegFilter && a.Kind != SegFilter:
		filterSpan, otherSpan = b, a
	default:
		return fmt.Errorf("query %q: overlapping dynamic SQL spans", aq.Query.GetName())
	}
	paramName := ""
	if filterSpan.SlotIndex >= 0 && filterSpan.SlotIndex < len(aq.FilterSlots) {
		paramName = aq.FilterSlots[filterSpan.SlotIndex].ParamName
	}
	switch otherSpan.Kind {
	case SegSelect:
		return fmt.Errorf("query %q: filter parameter %q cannot be placed inside a -- dynamic: select target list (e.g. aggregate FILTER (WHERE ...)) because dynamic projection rewrites the SELECT clause", aq.Query.GetName(), paramName)
	case SegSet:
		return fmt.Errorf("query %q: filter parameter %q cannot be placed inside a -- dynamic: update SET clause", aq.Query.GetName(), paramName)
	case SegOrder:
		return fmt.Errorf("query %q: filter parameter %q cannot be placed inside a -- dynamic: order ORDER BY clause", aq.Query.GetName(), paramName)
	default:
		return fmt.Errorf("query %q: filter parameter %q overlaps another dynamic SQL clause", aq.Query.GetName(), paramName)
	}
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
			return describeSpanOverlapError(aq, spans[i-1], spans[i])
		}
	}

	isInsideSpan := func(pos int) bool {
		for _, sp := range spans {
			if pos >= sp.Start && pos < sp.End {
				return true
			}
		}
		return false
	}

	// Reject any filter parameter that is also referenced outside its dynamic filter spans
	// (e.g. reused in a non-boolean expression).
	filterParamNums := make(map[int]string, len(aq.FilterSlots))
	for _, slot := range aq.FilterSlots {
		filterParamNums[slot.OrigParamNum] = slot.ParamName
	}

	// Track which columns can be overridden by dynamic Set assignments at runtime.
	overridableSetCols := make(map[string]bool, len(aq.UpdateCols))
	for _, uc := range aq.UpdateCols {
		overridableSetCols[uc.SQLIdent] = true
	}

	// Collect static parameter numbers used outside dynamic spans (always eager),
	// inside FixedSets (eager if fixed set cannot be overridden, lazy if ONLY used in overridable fixed sets),
	// inside dynamic SELECT expressions (lazy unless also used eagerly),
	// and inside fallback ORDER BY (lazy unless also used eagerly).
	eagerNums := map[int]bool{}
	allStaticNums := map[int]bool{}
	collectSnippetParams := func(snippet string, eager bool) error {
		if snippet == "" {
			return nil
		}
		if sr, err := pg_query.Scan(snippet); err == nil {
			for _, tok := range filterCodeTokens(sr.Tokens) {
				if tok.Token == pg_query.Token_PARAM {
					if num, err := strconv.Atoi(strings.TrimPrefix(snippet[tok.Start:tok.End], "$")); err == nil {
						if fname, isFilter := filterParamNums[num]; isFilter {
							return fmt.Errorf("query %q: filter parameter %q cannot also be used in a non-boolean expression", aq.Query.GetName(), fname)
						}
						allStaticNums[num] = true
						if eager {
							eagerNums[num] = true
						}
					}
				}
			}
		}
		return nil
	}
	for _, tok := range tokens {
		if tok.Token != pg_query.Token_PARAM {
			continue
		}
		if isInsideSpan(int(tok.Start)) {
			continue
		}
		num, err := strconv.Atoi(strings.TrimPrefix(sqlText[tok.Start:tok.End], "$"))
		if err == nil {
			if fname, isFilter := filterParamNums[num]; isFilter {
				return fmt.Errorf("query %q: filter parameter %q cannot also be used in a non-boolean expression", aq.Query.GetName(), fname)
			}
			eagerNums[num] = true
			allStaticNums[num] = true
		}
	}
	for _, fs := range aq.FixedSets {
		if err := collectSnippetParams(fs.Expr, fs.Col == "" || !overridableSetCols[fs.Col]); err != nil {
			return err
		}
	}
	if aq.Directives.Select {
		for _, sc := range aq.SelectCols {
			if err := collectSnippetParams(sc.SQLExpr, false); err != nil {
				return err
			}
		}
		if err := collectSnippetParams(aq.DefaultSelectSQL, false); err != nil {
			return err
		}
	}
	if aq.Directives.Order && aq.FallbackOrderSQL != "" {
		if err := collectSnippetParams(aq.FallbackOrderSQL, false); err != nil {
			return err
		}
	}

	origNums := make([]int, 0, len(allStaticNums))
	for n := range allStaticNums {
		origNums = append(origNums, n)
	}
	sort.Ints(origNums)

	remap := make(map[int]int, len(origNums))
	lazyParamIdx := make(map[int]int) // origNum -> index in aq.StaticParams
	usedParamGoNames := map[string]bool{}
	seenGoNames := map[string]int{}
	nextEagerNum := 1
	for _, origNum := range origNums {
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
		if baseGoName == "" || baseGoName == "_" {
			baseGoName = fmt.Sprintf("Param%d", origNum)
		}
		seenGoNames[baseGoName]++
		goName := baseGoName
		if seenGoNames[baseGoName] > 1 || usedParamGoNames[goName] {
			for n := max(seenGoNames[baseGoName], 2); ; n++ {
				cand := fmt.Sprintf("%s_%d", baseGoName, n)
				if !usedParamGoNames[cand] {
					goName = cand
					break
				}
			}
		}
		usedParamGoNames[goName] = true
		ti := cat.ResolveColumnType(col, opts)
		isLazy := !eagerNums[origNum]
		newNum := 0
		if !isLazy {
			newNum = nextEagerNum
			remap[origNum] = newNum
			nextEagerNum++
		} else {
			lazyParamIdx[origNum] = len(aq.StaticParams)
		}
		aq.StaticParams = append(aq.StaticParams, StaticParam{
			OrigNum: origNum,
			NewNum:  newNum,
			Lazy:    isLazy,
			GoName:  goName,
			DBName:  dbName,
			Type:    ti,
			Column:  col,
		})
	}

	// Remap eager static params inside FilterSlot.ExtraCols (e.g. HAVING count(*) FILTER (WHERE kind = $2));
	// drop any ExtraCol whose expression references a lazy param that might not be eagerly bound.
	for _, slot := range aq.FilterSlots {
		if len(slot.ExtraCols) == 0 {
			continue
		}
		filtered := slot.ExtraCols[:0]
		for _, ec := range slot.ExtraCols {
			if _, hasLazy := splitSQLSnippet(ec.SQLIdent, remap, lazyParamIdx); hasLazy {
				continue
			}
			ec.SQLIdent = remapParamsInSnippet(ec.SQLIdent, remap)
			filtered = append(filtered, ec)
		}
		slot.ExtraCols = filtered
	}

	// Rewrite FixedSets: eager params are statically renumbered, while lazy params are split into Parts
	// so they are only bound via nextArg() if the fixed assignment is not overridden at runtime.
	for i, fs := range aq.FixedSets {
		parts, hasLazy := splitSQLSnippet(fs.Expr, remap, lazyParamIdx)
		if hasLazy {
			aq.FixedSets[i].Parts = parts
			aq.FixedSets[i].Expr = ""
		} else {
			aq.FixedSets[i].Expr = remapParamsInSnippet(fs.Expr, remap)
		}
	}

	// Rewrite dynamic SELECT expressions & DefaultSelectSQL.
	if aq.Directives.Select {
		for i, sc := range aq.SelectCols {
			parts, hasLazy := splitSQLSnippet(sc.SQLExpr, remap, lazyParamIdx)
			if hasLazy {
				aq.SelectCols[i].SQLParts = parts
				aq.SelectCols[i].SQLExpr = ""
				aq.SelectHasLazyParam = true
			} else {
				aq.SelectCols[i].SQLExpr = remapParamsInSnippet(sc.SQLExpr, remap)
			}
		}
		parts, hasLazy := splitSQLSnippet(aq.DefaultSelectSQL, remap, lazyParamIdx)
		if hasLazy {
			aq.DefaultSelectParts = parts
			aq.DefaultSelectSQL = ""
			aq.SelectHasLazyParam = true
		} else {
			aq.DefaultSelectSQL = remapParamsInSnippet(aq.DefaultSelectSQL, remap)
		}
	}

	// Rewrite fallback ORDER BY.
	if aq.Directives.Order && aq.FallbackOrderSQL != "" {
		parts, hasLazy := splitSQLSnippet(aq.FallbackOrderSQL, remap, lazyParamIdx)
		if hasLazy {
			aq.FallbackOrderParts = parts
			aq.FallbackOrderSQL = ""
		} else {
			aq.FallbackOrderSQL = remapParamsInSnippet(aq.FallbackOrderSQL, remap)
		}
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

func splitSQLSnippet(snippet string, remap map[int]int, lazyParamIdx map[int]int) ([]SQLPart, bool) {
	sr, err := pg_query.Scan(snippet)
	if err != nil {
		return nil, false
	}
	toks := filterCodeTokens(sr.Tokens)
	hasLazy := false
	for _, tok := range toks {
		if tok.Token != pg_query.Token_PARAM {
			continue
		}
		if origNum, err := strconv.Atoi(strings.TrimPrefix(snippet[tok.Start:tok.End], "$")); err == nil {
			if _, ok := lazyParamIdx[origNum]; ok {
				hasLazy = true
				break
			}
		}
	}
	if !hasLazy {
		return nil, false
	}

	var parts []SQLPart
	var lit strings.Builder
	cur := 0
	flushLit := func() {
		if lit.Len() > 0 {
			parts = append(parts, SQLPart{Text: lit.String(), ParamIndex: -1})
			lit.Reset()
		}
	}
	for _, tok := range toks {
		if tok.Token != pg_query.Token_PARAM {
			continue
		}
		origNum, err := strconv.Atoi(strings.TrimPrefix(snippet[tok.Start:tok.End], "$"))
		if err != nil {
			continue
		}
		if idx, ok := lazyParamIdx[origNum]; ok {
			lit.WriteString(snippet[cur:tok.Start])
			flushLit()
			parts = append(parts, SQLPart{ParamIndex: idx})
			cur = int(tok.End)
		} else if newNum, ok := remap[origNum]; ok && newNum != origNum {
			lit.WriteString(snippet[cur:tok.Start])
			lit.WriteByte('$')
			lit.WriteString(strconv.Itoa(newNum))
			cur = int(tok.End)
		}
	}
	lit.WriteString(snippet[cur:])
	flushLit()
	return parts, true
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

func isIdentPosition(sql string, tokens []*pg_query.ScanToken, idx int) bool {
	if idx <= 0 {
		return false
	}
	prev := tokens[idx-1]
	return prev.Token == pg_query.Token_ASCII_46 || isKeyword(sql, prev, "AS")
}

func isDistinctFrom(sql string, tokens []*pg_query.ScanToken, idx int) bool {
	if idx >= 2 && isKeyword(sql, tokens[idx-2], "IS") && isKeyword(sql, tokens[idx-1], "DISTINCT") {
		return true
	}
	if idx >= 3 && isKeyword(sql, tokens[idx-3], "IS") && isKeyword(sql, tokens[idx-2], "NOT") && isKeyword(sql, tokens[idx-1], "DISTINCT") {
		return true
	}
	return false
}

// findMainStmtStartIndex skips any top-level WITH [RECURSIVE] ... CTE list and returns
// the token index of the main statement (SELECT, UPDATE, DELETE, INSERT, VALUES, or '(').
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
	skipParens := func() {
		if i >= len(tokens) || tokens[i].Token != pg_query.Token_ASCII_40 {
			return
		}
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
	// Walk CTEs: name [(cols)] AS [[NOT] MATERIALIZED] ( query ) [SEARCH ...] [CYCLE ...] [, ...]
	for i < len(tokens) {
		// CTE name
		i++
		// Optional column alias list (col1, col2, ...)
		if i < len(tokens) && tokens[i].Token == pg_query.Token_ASCII_40 {
			skipParens()
		}
		// AS [NOT] [MATERIALIZED]
		if i < len(tokens) && isKeyword(sql, tokens[i], "AS") {
			i++
		}
		if i < len(tokens) && isKeyword(sql, tokens[i], "NOT") {
			i++
		}
		if i < len(tokens) && isKeyword(sql, tokens[i], "MATERIALIZED") {
			i++
		}
		// CTE body ( ... )
		if i >= len(tokens) || tokens[i].Token != pg_query.Token_ASCII_40 {
			return 0
		}
		skipParens()

		// Optional SEARCH (BREADTH|DEPTH) FIRST BY col, ... SET seq_col
		if i < len(tokens) && isKeyword(sql, tokens[i], "SEARCH") {
			i++
			for i < len(tokens) && !isKeyword(sql, tokens[i], "SET") {
				i++
			}
			if i < len(tokens) && isKeyword(sql, tokens[i], "SET") {
				i += 2 // skip SET + seq_col
			}
		}
		// Optional CYCLE col, ... SET mark_col [TO val DEFAULT val] USING path_col
		if i < len(tokens) && isKeyword(sql, tokens[i], "CYCLE") {
			i++
			for i < len(tokens) && !isKeyword(sql, tokens[i], "USING") {
				i++
			}
			if i < len(tokens) && isKeyword(sql, tokens[i], "USING") {
				i += 2 // skip USING + path_col
			}
		}

		if i < len(tokens) && tokens[i].Token == pg_query.Token_ASCII_44 {
			i++
			continue
		}
		if i < len(tokens) {
			return i
		}
		return 0
	}
	return 0
}

func extractTargetListInfo(rootStmt *pg_query.Node, sqlText string, tokens []*pg_query.ScanToken) ([]string, []*pg_query.Node) {
	var nodes []*pg_query.Node
	switch n := rootStmt.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		sel := leftmostSelect(n.SelectStmt)
		if sel != nil {
			nodes = sel.TargetList
		}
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
			if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
				depth++
				continue
			}
			if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
				depth--
				continue
			}
			if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isSelectListTerminatorAt(sql, tokens, j)) {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
			depth--
			continue
		}
		if depth == 0 && isKeyword(sql, t, "RETURNING") && !isIdentPosition(sql, tokens, i) {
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

func isSelectListTerminatorAt(sql string, tokens []*pg_query.ScanToken, idx int) bool {
	tok := tokens[idx]
	if tok.KeywordKind == pg_query.KeywordKind_NO_KEYWORD || isIdentPosition(sql, tokens, idx) {
		return false
	}
	switch tokUpper(sql, tok) {
	case "FROM":
		// Do not terminate on `IS [NOT] DISTINCT FROM`.
		if isDistinctFrom(sql, tokens, idx) {
			return false
		}
		return true
	case "WHERE", "GROUP", "HAVING", "WINDOW", "UNION", "INTERSECT", "EXCEPT", "ORDER", "LIMIT", "OFFSET", "FETCH", "FOR", "INTO":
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
			depth--
			continue
		}
		if depth == 0 && isKeyword(sql, t, "ORDER") && !isIdentPosition(sql, tokens, i) && i+1 < len(tokens) && isKeyword(sql, tokens[i+1], "BY") {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
			depth--
			continue
		}
		if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isOrderTerminatorAt(sql, tokens, j)) {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
			depth--
			continue
		}
		if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isOrderTerminatorAt(sql, tokens, i)) {
			return int(t.Start)
		}
	}
	// Insert right after the last code token so any trailing `-- comment` cannot swallow ORDER BY.
	if len(tokens) > 0 {
		return int(tokens[len(tokens)-1].End)
	}
	return len(sql)
}

func isOrderTerminatorAt(sql string, tokens []*pg_query.ScanToken, idx int) bool {
	tok := tokens[idx]
	if tok.KeywordKind == pg_query.KeywordKind_NO_KEYWORD || isIdentPosition(sql, tokens, idx) {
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
	// Skip UPDATE [ONLY] [schema.]table [*] [[AS] alias] so a table or alias named "set"
	// is never mistaken for the SET clause keyword.
	startSearch := mainIdx
	if startSearch < len(tokens) && isKeyword(sql, tokens[startSearch], "UPDATE") {
		i := startSearch + 1
		if i < len(tokens) && isKeyword(sql, tokens[i], "ONLY") {
			i++
		}
		if i < len(tokens) {
			i++ // table or schema name
			for i+1 < len(tokens) && tokens[i].Token == pg_query.Token_ASCII_46 {
				i += 2
			}
		}
		if i < len(tokens) && tokens[i].Token == pg_query.Token_ASCII_42 {
			i++ // optional '*' inheritance marker
		}
		if i < len(tokens) && isKeyword(sql, tokens[i], "AS") {
			i += 2
		} else if i < len(tokens) && (!isKeyword(sql, tokens[i], "SET") || (i+1 < len(tokens) && isKeyword(sql, tokens[i+1], "SET"))) {
			i++ // optional unquoted alias (including alias named "set")
		}
		startSearch = i
	}

	depth := 0
	setIdx := -1
	for i := startSearch; i < len(tokens); i++ {
		t := tokens[i]
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
			depth--
			continue
		}
		if depth == 0 && isKeyword(sql, t, "SET") && !isIdentPosition(sql, tokens, i) {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
			depth--
			continue
		}
		if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isSetTerminatorAt(sql, tokens, j)) {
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

func isSetTerminatorAt(sql string, tokens []*pg_query.ScanToken, idx int) bool {
	tok := tokens[idx]
	if tok.KeywordKind == pg_query.KeywordKind_NO_KEYWORD || isIdentPosition(sql, tokens, idx) {
		return false
	}
	switch tokUpper(sql, tok) {
	case "FROM":
		// Do not terminate on `IS [NOT] DISTINCT FROM`.
		if isDistinctFrom(sql, tokens, idx) {
			return false
		}
		return true
	case "WHERE", "RETURNING":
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
		if tok.Token == pg_query.Token_ASCII_40 || tok.Token == pg_query.Token_ASCII_91 {
			depth++
		} else if tok.Token == pg_query.Token_ASCII_41 || tok.Token == pg_query.Token_ASCII_93 {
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

func splitColumnRefFull(cr *pg_query.ColumnRef) (schema, table, col string) {
	var parts []string
	for _, f := range cr.Fields {
		if s := f.GetString_(); s != nil {
			parts = append(parts, s.Sval)
		}
	}
	switch len(parts) {
	case 0:
		return "", "", ""
	case 1:
		return "", "", parts[0]
	case 2:
		return "", parts[0], parts[1]
	default:
		return parts[len(parts)-3], parts[len(parts)-2], parts[len(parts)-1]
	}
}

func splitColumnRef(cr *pg_query.ColumnRef) (table, col string) {
	_, table, col = splitColumnRefFull(cr)
	return table, col
}

func targetSourceRefFull(targetNodes []*pg_query.Node, idx int) (schema, table, col string) {
	if idx < 0 || idx >= len(targetNodes) {
		return "", "", ""
	}
	rt := targetNodes[idx].GetResTarget()
	if rt == nil || rt.Val == nil {
		return "", "", ""
	}
	cr := rt.Val.GetColumnRef()
	if cr == nil {
		return "", "", ""
	}
	return splitColumnRefFull(cr)
}

func targetSourceRef(targetNodes []*pg_query.Node, idx int) (table, col string) {
	_, table, col = targetSourceRefFull(targetNodes, idx)
	return table, col
}

func lookupScopeColumnFull(tables []*ScopeTable, schema, tblName, colName string) (ScopeColumn, bool) {
	for _, st := range tables {
		if tblName != "" && !scopeTableMatchesName(st, schema, tblName) {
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

func lookupScopeColumn(tables []*ScopeTable, tblName, colName string) (ScopeColumn, bool) {
	return lookupScopeColumnFull(tables, "", tblName, colName)
}

var simplePGIdentRe = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

func isPGReservedIdent(ident string) bool {
	sr, err := pg_query.Scan(ident)
	if err != nil || len(sr.Tokens) != 1 {
		return true
	}
	switch sr.Tokens[0].KeywordKind {
	case pg_query.KeywordKind_RESERVED_KEYWORD, pg_query.KeywordKind_TYPE_FUNC_NAME_KEYWORD:
		return true
	default:
		return false
	}
}

func quotePGIdent(ident string) string {
	if !simplePGIdentRe.MatchString(ident) || isPGReservedIdent(ident) {
		return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
	}
	return ident
}

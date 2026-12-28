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
	ReturnKind       ReturnKind
	ReturnType       string // e.g. "Credential", "ListCredentialsRow", "string"
	ReturnIsModel    bool   // true when ReturnType reuses a table model struct from models.go
	ReturnIsPointer  bool
	RowFields        []RowField // fields to emit for custom <QueryName>Row structs (when !ReturnIsModel)
	EmbedGroups      []*EmbedGroup
	SelectCols       []SelectColumn
	DefaultSelectSQL string

	// Outermost FROM/JOIN scope tables (used for multi-table grouping and embed nullability).
	OuterTables []*ScopeTable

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
	Index          int
	GoName         string      // Field name in Go (e.g. "ID", "RecipientEmail", "ChangeRequestID")
	FieldPath      string      // Struct field path for Scan (e.g. "ID" or "Credential.ID" if embedded)
	EmbedGroup     *EmbedGroup // non-nil when this column belongs to an embedded model struct
	EmbedFieldName string      // Field name on the embedded model struct (e.g. "ID", "CreateTime")
	ModelFieldType TypeInfo    // Resolved TypeInfo of the model struct field (catalog nullability)
	SQLExpr        string      // Exact SQL expression from SELECT/RETURNING target list
	DBName         string      // Output column alias/name
	SourceTable    string      // Table alias or name if simple column ref
	SourceCol      string      // Original column name if simple column ref
	Type           TypeInfo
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

// FixedSetPart represents either a literal SQL snippet (ParamIndex < 0) or a
// lazily allocated static parameter reference (ParamIndex >= 0, index into StaticParams).
type FixedSetPart struct {
	Text       string
	ParamIndex int
}

type FixedSetAssignment struct {
	Col   string         // quoted SQL column identifier (matching dynSetExpr.col)
	Expr  string         // full "col = expr" SQL assignment when Parts is empty
	Parts []FixedSetPart // non-empty when Expr references lazy static params
}

type ScopeTable struct {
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
	Tables       []*ScopeTable
	ExtraCols    []ScopeColumn // e.g. SELECT target aliases in HAVING
	Spans        []textSpan
}

type StaticParam struct {
	OrigNum        int
	NewNum         int  // 1..S for eager params; 0 for LazyInFixedSet params
	LazyInFixedSet bool // true when param is only used inside overridable FixedSets
	GoName         string
	DBName         string
	Type           TypeInfo
	Column         *plugin.Column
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

	if singleSlot && !aq.FilterSlots[0].IsPrimary {
		slot := aq.FilterSlots[0]
		if slot.FieldsVar == "" {
			slot.FieldsVar = qName + slot.GoFieldName + "Fields"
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
}

func (w *astWalker) walkRoot(stmt *pg_query.Node) ([]*ScopeTable, error) {
	ctes := map[string]*ScopeTable{}
	switch n := stmt.GetNode().(type) {
	case *pg_query.Node_SelectStmt:
		return w.walkSelectStmt(n.SelectStmt, ctes, true)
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
				baseTables, err := w.walkSelectStmt(sel.Larg, ctes, false)
				if err != nil {
					return nil, err
				}
				cteTbl := w.buildCTETable(cte, sel.Larg, baseTables)
				ctes[cte.Ctename] = cteTbl
				if sel.Rarg != nil {
					if _, err := w.walkSelectStmt(sel.Rarg, ctes, false); err != nil {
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
	if sel.Op != pg_query.SetOperation_SETOP_NONE && sel.Larg != nil {
		sel = sel.Larg
	}
	return w.buildCTETableFromTargets(cte, sel.TargetList, fromTables)
}

func (w *astWalker) buildCTETableFromTargets(cte *pg_query.CommonTableExpr, targets []*pg_query.Node, fromTables []*ScopeTable) *ScopeTable {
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
	cols := w.resolveTargetColumns(targets, fromTables)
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
		if _, err := w.walkSelectStmt(sel.Rarg, ctes, false); err != nil {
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
		extraCols := w.resolveHavingExtras(sel.TargetList, scope, isRoot)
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
	for _, r := range upd.ReturningList {
		if err := w.walkExpr(r, scope, nil, ctes, false, nil); err != nil {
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
	for _, r := range del.ReturningList {
		if err := w.walkExpr(r, scope, nil, ctes, false, nil); err != nil {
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
	scope = qualifyScopeTables(scope)

	if oc := ins.OnConflictClause; oc != nil {
		for _, t := range oc.TargetList {
			if err := w.walkExpr(t, scope, nil, ctes, false, nil); err != nil {
				return nil, err
			}
		}
		if oc.WhereClause != nil {
			if err := w.walkExpr(oc.WhereClause, scope, nil, ctes, true, nil); err != nil {
				return nil, err
			}
		}
	}
	for _, r := range ins.ReturningList {
		if err := w.walkExpr(r, scope, nil, ctes, false, nil); err != nil {
			return nil, err
		}
	}
	return scope, nil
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
		innerScope, err := w.walkSelectStmt(subSel, ctes, false)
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

func qualifyScopeTables(in []*ScopeTable) []*ScopeTable {
	multi := len(in) > 1
	out := make([]*ScopeTable, len(in))
	for i, st := range in {
		cp := &ScopeTable{
			Alias:     st.Alias,
			TableName: st.TableName,
			IsAliased: st.IsAliased,
			Nullable:  st.Nullable,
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
				NotNull:   true,
				IsArray:   isArr,
				ArrayDims: int32(len(n.TypeCast.TypeName.ArrayBounds)),
				Type:      &plugin.Identifier{Name: pgName},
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
						return TypeInfo{FieldGoType: "float64", BaseGoType: "float64", PGType: "float8", Kind: KindFloat}
					case KindNumeric:
						return w.cat.ResolveColumnType(&plugin.Column{
							NotNull: true,
							Type:    &plugin.Identifier{Name: "numeric"},
						}, w.opts)
					}
				}
				return TypeInfo{FieldGoType: "int64", BaseGoType: "int64", PGType: "int8", Kind: KindInt}
			case "avg":
				if len(n.FuncCall.Args) > 0 {
					argTI := w.inferExprType(n.FuncCall.Args[0], fromTables)
					if argTI.Kind == KindFloat {
						return TypeInfo{FieldGoType: "float64", BaseGoType: "float64", PGType: "float8", Kind: KindFloat}
					}
				}
				return w.cat.ResolveColumnType(&plugin.Column{
					NotNull: true,
					Type:    &plugin.Identifier{Name: "numeric"},
				}, w.opts)
			case "min", "max", "coalesce", "nullif":
				if len(n.FuncCall.Args) > 0 {
					return w.inferExprType(n.FuncCall.Args[0], fromTables)
				}
			case "string_agg", "concat", "concat_ws", "lower", "upper", "trim", "btrim", "ltrim", "rtrim":
				return TypeInfo{FieldGoType: "string", BaseGoType: "string", PGType: "text", Kind: KindText}
			case "bool_and", "bool_or", "every":
				return TypeInfo{FieldGoType: "bool", BaseGoType: "bool", PGType: "bool", Kind: KindBool}
			case "array_agg":
				if len(n.FuncCall.Args) > 0 {
					argTI := w.inferExprType(n.FuncCall.Args[0], fromTables)
					if argTI.PGType != "" && !argTI.IsArray {
						return w.cat.ResolveColumnType(&plugin.Column{
							NotNull:   true,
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
				if _, err := w.walkSelectStmt(sel, ctes, false); err != nil {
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
	aq.ReturnType = aq.Query.GetName() + "Row"
	usedGoNames := map[string]bool{}
	seenBase := map[string]int{}
	embedInstances := map[string]int{} // tracks how many full embed groups seen per embed_table

	nextUniqueGoName := func(base string) string {
		seenBase[base]++
		name := base
		if seenBase[base] > 1 || usedGoNames[name] {
			for n := max(seenBase[base], 2); ; n++ {
				cand := fmt.Sprintf("%s_%d", base, n)
				if !usedGoNames[cand] {
					name = cand
					break
				}
			}
		}
		usedGoNames[name] = true
		return name
	}

	targetIdx := 0
	for i := 0; i < len(cols); i++ {
		c := cols[i]
		if emb := c.GetEmbedTable(); emb != nil {
			ms := cat.FindModel(emb)
			if ms != nil && len(ms.Fields) > 0 {
				expanded := isExpandedEmbedGroup(cols, i, emb, ms, cat.DefaultSchema)

				embSchema := emb.GetSchema()
				if embSchema == "" {
					embSchema = cat.DefaultSchema
				}
				embKey := embSchema + "." + emb.GetName()
				instance := embedInstances[embKey]
				embedInstances[embKey] = instance + 1

				embedStructField := ms.Name
				if instance > 0 {
					embedStructField = fmt.Sprintf("%s_%d", ms.Name, instance+1)
				}

				tableAlias := ""
				for k := range ms.Fields {
					if tbl, _ := targetSourceRef(targetNodes, targetIdx+k); tbl != "" {
						tableAlias = tbl
						break
					}
				}

				var expandedCols []*plugin.Column
				if expanded {
					expandedCols = cols[i : i+len(ms.Fields)]
				}
				nullable := isEmbedGroupNullable(expandedCols, ms, emb.GetName(), tableAlias, outerTables)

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
					srcTbl, _ := targetSourceRef(targetNodes, tIdx)
					if srcTbl == "" {
						srcTbl = tableAlias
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

					goName := nextUniqueGoName(embedStructField + mf.Name)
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
		expr := ""
		if targetIdx < len(targetExprs) {
			expr = targetExprs[targetIdx]
		} else {
			expr = quotePGIdent(ColumnName(c, selIdx))
		}
		srcTbl, srcCol := targetSourceRef(targetNodes, targetIdx)
		targetIdx++

		colName := ColumnName(c, selIdx)
		fieldName := nextUniqueGoName(StructName(colName, opts))
		aq.RowFields = append(aq.RowFields, RowField{
			Name: fieldName,
			Type: ti.FieldGoType,
		})
		aq.SelectCols = append(aq.SelectCols, SelectColumn{
			Index:       selIdx,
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

func isEmbedGroupNullable(expandedCols []*plugin.Column, ms *ModelStruct, tableName, tableAlias string, outerTables []*ScopeTable) bool {
	// 1. Check outermost SQL AST JoinExpr nullability for this alias (or table name if unaliased).
	if tableAlias != "" {
		for _, st := range outerTables {
			if st.Alias == tableAlias {
				if st.Nullable {
					return true
				}
				break
			}
		}
	} else {
		for _, st := range outerTables {
			if st.TableName == tableName && st.Nullable {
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

	isInsideSpan := func(pos int) bool {
		for _, sp := range spans {
			if pos >= sp.Start && pos < sp.End {
				return true
			}
		}
		return false
	}

	// Track which columns can be overridden by dynamic Set assignments at runtime.
	overridableSetCols := make(map[string]bool, len(aq.UpdateCols))
	for _, uc := range aq.UpdateCols {
		overridableSetCols[uc.SQLIdent] = true
	}

	// Collect static parameter numbers used outside dynamic spans (always eager),
	// and inside FixedSets (eager if fixed set cannot be overridden, lazy if ONLY used in overridable fixed sets).
	eagerNums := map[int]bool{}
	allStaticNums := map[int]bool{}
	for _, tok := range tokens {
		if tok.Token != pg_query.Token_PARAM {
			continue
		}
		if isInsideSpan(int(tok.Start)) {
			continue
		}
		num, err := strconv.Atoi(strings.TrimPrefix(sqlText[tok.Start:tok.End], "$"))
		if err == nil {
			eagerNums[num] = true
			allStaticNums[num] = true
		}
	}
	for _, fs := range aq.FixedSets {
		canOverride := overridableSetCols[fs.Col]
		if sr, err := pg_query.Scan(fs.Expr); err == nil {
			for _, tok := range filterCodeTokens(sr.Tokens) {
				if tok.Token == pg_query.Token_PARAM {
					if num, err := strconv.Atoi(strings.TrimPrefix(fs.Expr[tok.Start:tok.End], "$")); err == nil {
						allStaticNums[num] = true
						if !canOverride {
							eagerNums[num] = true
						}
					}
				}
			}
		}
	}

	origNums := make([]int, 0, len(allStaticNums))
	for n := range allStaticNums {
		origNums = append(origNums, n)
	}
	sort.Ints(origNums)

	remap := make(map[int]int, len(origNums))
	lazyParamIdx := make(map[int]int) // origNum -> index in aq.StaticParams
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
		seenGoNames[baseGoName]++
		goName := baseGoName
		if seenGoNames[baseGoName] > 1 {
			goName = fmt.Sprintf("%s_%d", baseGoName, seenGoNames[baseGoName])
		}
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
			OrigNum:        origNum,
			NewNum:         newNum,
			LazyInFixedSet: isLazy,
			GoName:         goName,
			DBName:         dbName,
			Type:           ti,
			Column:         col,
		})
	}

	// Rewrite FixedSets: eager params are statically renumbered, while lazy params are split into Parts
	// so they are only bound via nextArg() if the fixed assignment is not overridden at runtime.
	for i, fs := range aq.FixedSets {
		parts, hasLazy := splitFixedSetSnippet(fs.Expr, remap, lazyParamIdx)
		if hasLazy {
			aq.FixedSets[i].Parts = parts
			aq.FixedSets[i].Expr = ""
		} else {
			aq.FixedSets[i].Expr = remapParamsInSnippet(fs.Expr, remap)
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

func splitFixedSetSnippet(snippet string, remap map[int]int, lazyParamIdx map[int]int) ([]FixedSetPart, bool) {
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

	var parts []FixedSetPart
	var lit strings.Builder
	cur := 0
	flushLit := func() {
		if lit.Len() > 0 {
			parts = append(parts, FixedSetPart{Text: lit.String(), ParamIndex: -1})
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
			parts = append(parts, FixedSetPart{ParamIndex: idx})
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
			if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
				depth++
				continue
			}
			if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
			depth--
			continue
		}
		if depth == 0 && (t.Token == pg_query.Token_ASCII_59 || isOrderTerminator(sql, t)) {
			return int(t.Start)
		}
	}
	// Insert right after the last code token so any trailing `-- comment` cannot swallow ORDER BY.
	if len(tokens) > 0 {
		return int(tokens[len(tokens)-1].End)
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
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
		if t.Token == pg_query.Token_ASCII_40 || t.Token == pg_query.Token_ASCII_91 {
			depth++
			continue
		}
		if t.Token == pg_query.Token_ASCII_41 || t.Token == pg_query.Token_ASCII_93 {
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

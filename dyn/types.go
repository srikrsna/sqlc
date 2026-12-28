package dyn

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	upstreamInflection "github.com/jinzhu/inflection"
	"github.com/sqlc-dev/plugin-sdk-go/plugin"
	"github.com/sqlc-dev/plugin-sdk-go/sdk"
)

// ColumnKind classifies which type-safe filter/set operators apply to a column.
type ColumnKind int

const (
	KindOther ColumnKind = iota
	KindText
	KindInt
	KindFloat
	KindNumeric
	KindBool
	KindTime
	KindJSON
	KindJSONB
	KindBytes
	KindUUID
	KindEnum
	KindArray
)

// TypeInfo captures Go & PostgreSQL type metadata for a column or parameter.
type TypeInfo struct {
	FieldGoType   string // Go type as stored in sqlc structs/params (e.g. sql.NullTime, []string, string)
	BaseGoType    string // Unwrapped Go value type for filters/setters (e.g. time.Time, string)
	ElemGoType    string // Element Go type for 1D arrays (e.g. string for []string)
	ElemPGType    string // Element PG type name for array SQL casts (e.g. text, int8)
	PGType        string // Normalized PG type name (e.g. text, int8, timestamptz, jsonb)
	Kind          ColumnKind
	Nullable      bool
	IsArray       bool
	ArrayDims     int // Array dimensions (1 for T[], 2 for T[][], etc.)
	NeedsPQArray  bool
	Imports       []string          // Required Go import paths for FieldGoType / BaseGoType / ElemGoType
	ImportAliases map[string]string // Optional import path -> local package alias (for custom overrides)
}

// ModelStruct mirrors sqlc's generated table struct so dynamic queries reuse the exact same Go type.
type ModelStruct struct {
	Table  *plugin.Identifier
	Name   string
	Fields []ModelField
}

type ModelField struct {
	Name   string
	DBName string
	Type   string
	Column *plugin.Column
}

// CatalogIndex provides fast lookup over tables, enums, and sqlc model structs.
type CatalogIndex struct {
	DefaultSchema string
	Tables        map[string]map[string]*plugin.Table // schema -> table -> Table
	Enums         map[string]map[string]*plugin.Enum  // schema -> enum -> Enum
	Models        []ModelStruct
}

func BuildCatalogIndex(req *plugin.GenerateRequest, opts *Options) *CatalogIndex {
	cat := req.GetCatalog()
	defaultSchema := "public"
	if cat != nil && cat.GetDefaultSchema() != "" {
		defaultSchema = cat.GetDefaultSchema()
	}
	idx := &CatalogIndex{
		DefaultSchema: defaultSchema,
		Tables:        map[string]map[string]*plugin.Table{},
		Enums:         map[string]map[string]*plugin.Enum{},
	}
	if cat == nil {
		return idx
	}

	for _, schema := range cat.GetSchemas() {
		if schema.GetName() == "pg_catalog" || schema.GetName() == "information_schema" {
			continue
		}
		if idx.Tables[schema.GetName()] == nil {
			idx.Tables[schema.GetName()] = map[string]*plugin.Table{}
		}
		if idx.Enums[schema.GetName()] == nil {
			idx.Enums[schema.GetName()] = map[string]*plugin.Enum{}
		}
		for _, enum := range schema.GetEnums() {
			idx.Enums[schema.GetName()][enum.GetName()] = enum
		}
		for _, tbl := range schema.GetTables() {
			if tbl.GetRel() == nil {
				continue
			}
			idx.Tables[schema.GetName()][tbl.GetRel().GetName()] = tbl
		}
	}

	// Build model structs matching sqlc/internal/codegen/golang/result.go:buildStructs
	for _, schema := range cat.GetSchemas() {
		if schema.GetName() == "pg_catalog" || schema.GetName() == "information_schema" {
			continue
		}
		for _, tbl := range schema.GetTables() {
			if tbl.GetRel() == nil {
				continue
			}
			tableName := tbl.GetRel().GetName()
			if schema.GetName() != defaultSchema {
				tableName = schema.GetName() + "_" + tableName
			}
			structName := tableName
			if !opts.EmitExactTableNames {
				structName = singularize(structName, opts.InflectionExcludeTableNames)
			}
			ms := ModelStruct{
				Table: &plugin.Identifier{
					Schema: schema.GetName(),
					Name:   tbl.GetRel().GetName(),
				},
				Name: StructName(structName, opts),
			}
			for _, col := range tbl.GetColumns() {
				ti := idx.ResolveColumnType(col, opts)
				ms.Fields = append(ms.Fields, ModelField{
					Name:   StructName(col.GetName(), opts),
					DBName: col.GetName(),
					Type:   ti.FieldGoType,
					Column: col,
				})
			}
			idx.Models = append(idx.Models, ms)
		}
	}
	sort.Slice(idx.Models, func(i, j int) bool {
		return idx.Models[i].Name < idx.Models[j].Name
	})
	return idx
}

func (idx *CatalogIndex) FindTable(schema, name string) *plugin.Table {
	explicitSchema := schema != ""
	lookupSchema := schema
	if lookupSchema == "" {
		lookupSchema = idx.DefaultSchema
	}
	if m, ok := idx.Tables[lookupSchema]; ok {
		if t, ok := m[name]; ok {
			return t
		}
	}
	// Only fall back across schemas when no explicit schema was specified.
	if explicitSchema {
		return nil
	}
	schemas := make([]string, 0, len(idx.Tables))
	for s := range idx.Tables {
		schemas = append(schemas, s)
	}
	sort.Strings(schemas)
	for _, s := range schemas {
		if t, ok := idx.Tables[s][name]; ok {
			return t
		}
	}
	return nil
}

func (idx *CatalogIndex) FindModel(table *plugin.Identifier) *ModelStruct {
	if table == nil {
		return nil
	}
	for i := range idx.Models {
		if sdk.SameTableName(table, idx.Models[i].Table, idx.DefaultSchema) {
			return &idx.Models[i]
		}
	}
	return nil
}

// MatchModelStruct matches query output columns against built-in sqlc table structs,
// replicating sqlc/internal/codegen/golang/result.go:303-319.
func (idx *CatalogIndex) MatchModelStruct(cols []*plugin.Column, opts *Options) *ModelStruct {
	for i := range idx.Models {
		ms := &idx.Models[i]
		if len(ms.Fields) != len(cols) {
			continue
		}
		same := true
		for j, f := range ms.Fields {
			c := cols[j]
			if c.GetEmbedTable() != nil {
				same = false
				break
			}
			colName := ColumnName(c, j)
			ti := idx.ResolveColumnType(c, opts)
			if f.Name != StructName(colName, opts) ||
				f.Type != ti.FieldGoType ||
				!sdk.SameTableName(c.GetTable(), ms.Table, idx.DefaultSchema) {
				same = false
				break
			}
		}
		if same {
			return ms
		}
	}
	return nil
}

// ResolveColumnType computes both the exact sqlc Go struct type and the unwrapped operator types.
func (idx *CatalogIndex) ResolveColumnType(col *plugin.Column, opts *Options) TypeInfo {
	if col == nil {
		return TypeInfo{FieldGoType: "any", BaseGoType: "any", Kind: KindOther}
	}

	rawPGType := sdk.DataType(col.GetType())
	normPG := normalizePGType(rawPGType)

	// Check explicit overrides first.
	if ov, ok := matchOverride(col, idx.DefaultSchema, opts); ok {
		goTyp := formatOverrideGoType(ov.GoType)
		baseTyp := strings.TrimPrefix(goTyp, "*")
		var imports []string
		var aliases map[string]string
		if ov.GoType.ImportPath != "" {
			imports = append(imports, ov.GoType.ImportPath)
			if ov.GoType.Package != "" && ov.GoType.Package != defaultPackageName(ov.GoType.ImportPath) {
				aliases = map[string]string{ov.GoType.ImportPath: ov.GoType.Package}
			}
		}
		isArr := col.GetIsArray()
		dims := int(col.GetArrayDims())
		if isArr && dims <= 0 {
			dims = 1
		}
		isGoSlice := strings.HasPrefix(baseTyp, "[]")
		needsPQ := isArr && !opts.isPGX() && isGoSlice && goTyp != "[]byte"
		if needsPQ {
			imports = append(imports, "github.com/lib/pq")
		}
		if isArr {
			elemGo := ""
			if dims == 1 {
				if isGoSlice {
					elemGo = strings.TrimPrefix(baseTyp, "[]")
				} else {
					// Custom named array type (e.g. entity.Parent implementing Valuer/Scanner):
					// preserve 1D element operators (Contains, ContainsAll, Overlap) using the PG element Go type.
					var elemImps []string
					elemGo, _, _, elemImps, _ = idx.resolveScalarType(col, rawPGType, normPG, opts)
					if elemGo != "" {
						imports = append(imports, elemImps...)
					}
				}
			}
			kind := KindOther
			if dims == 1 && elemGo != "" {
				kind = KindArray
			}
			return TypeInfo{
				FieldGoType:   goTyp,
				BaseGoType:    baseTyp,
				ElemGoType:    elemGo,
				ElemPGType:    normPG,
				PGType:        normPG + "[]",
				Kind:          kind,
				Nullable:      false,
				IsArray:       true,
				ArrayDims:     dims,
				NeedsPQArray:  needsPQ,
				Imports:       dedupeStrings(imports),
				ImportAliases: aliases,
			}
		}
		kind := classifyPGType(rawPGType, false)
		return TypeInfo{
			FieldGoType:   goTyp,
			BaseGoType:    baseTyp,
			PGType:        normPG,
			Kind:          kind,
			Nullable:      !col.GetNotNull(),
			IsArray:       false,
			NeedsPQArray:  false,
			Imports:       dedupeStrings(imports),
			ImportAliases: aliases,
		}
	}

	isArray := col.GetIsArray()
	notNull := col.GetNotNull() || isArray

	// First resolve scalar base info (treating as non-null) and nullable Go type.
	baseGo, nullGo, kind, baseImps, nullImps := idx.resolveScalarType(col, rawPGType, normPG, opts)

	if isArray {
		dims := int(col.GetArrayDims())
		if dims <= 0 {
			dims = 1
		}
		elemGo := baseGo
		elemImps := baseImps
		// In pgx/v5, sqlc uses []pgtype.Date / []pgtype.Timestamp / []pgtype.Timestamptz for temporal arrays.
		if opts.isPGX() && (nullGo == "pgtype.Date" || nullGo == "pgtype.Timestamp" || nullGo == "pgtype.Timestamptz") {
			elemGo = nullGo
			elemImps = nullImps
		}
		prefix := strings.Repeat("[]", dims)
		fieldGo := prefix + elemGo
		imps := append([]string{}, elemImps...)
		needsPQ := !opts.isPGX() && fieldGo != "[]byte"
		if needsPQ {
			imps = append(imps, "github.com/lib/pq")
		}
		arrKind := KindArray
		if dims > 1 {
			// Multi-dimensional arrays do not support 1D ARRAY[$1] / @> element operators.
			arrKind = KindOther
		}
		return TypeInfo{
			FieldGoType:  fieldGo,
			BaseGoType:   fieldGo,
			ElemGoType:   elemGo,
			ElemPGType:   normPG,
			PGType:       normPG + "[]",
			Kind:         arrKind,
			Nullable:     false,
			IsArray:      true,
			ArrayDims:    dims,
			NeedsPQArray: needsPQ,
			Imports:      dedupeStrings(imps),
		}
	}

	if notNull {
		fieldGo := baseGo
		fieldImps := baseImps
		// In pgx/v5, sqlc uses pgtype.Date/Timestamp/Timestamptz even for NOT NULL columns,
		// while time.Time is accepted directly as a bind parameter for operators/setters.
		if opts.isPGX() && (nullGo == "pgtype.Date" || nullGo == "pgtype.Timestamp" || nullGo == "pgtype.Timestamptz") {
			fieldGo = nullGo
			fieldImps = append(append([]string{}, baseImps...), nullImps...)
		}
		return TypeInfo{
			FieldGoType: fieldGo,
			BaseGoType:  baseGo,
			PGType:      normPG,
			Kind:        kind,
			Nullable:    false,
			Imports:     dedupeStrings(fieldImps),
		}
	}

	return TypeInfo{
		FieldGoType: nullGo,
		BaseGoType:  baseGo,
		PGType:      normPG,
		Kind:        kind,
		Nullable:    true,
		Imports:     dedupeStrings(append(append([]string{}, baseImps...), nullImps...)),
	}
}

func (idx *CatalogIndex) resolveScalarType(col *plugin.Column, rawPGType, normPG string, opts *Options) (baseGo, nullGo string, kind ColumnKind, baseImps, nullImps []string) {
	emitPtr := opts.emitPointersForNull()
	pgx5 := opts.isPGX()

	switch rawPGType {
	case "serial", "serial4", "pg_catalog.serial4", "integer", "int", "int4", "pg_catalog.int4":
		baseGo = "int32"
		kind = KindInt
		switch {
		case emitPtr:
			nullGo = "*int32"
		case pgx5:
			nullGo = "pgtype.Int4"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		default:
			nullGo = "sql.NullInt32"
			nullImps = []string{"database/sql"}
		}

	case "bigserial", "serial8", "pg_catalog.serial8", "bigint", "int8", "pg_catalog.int8":
		baseGo = "int64"
		kind = KindInt
		switch {
		case emitPtr:
			nullGo = "*int64"
		case pgx5:
			nullGo = "pgtype.Int8"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		default:
			nullGo = "sql.NullInt64"
			nullImps = []string{"database/sql"}
		}

	case "smallserial", "serial2", "pg_catalog.serial2", "smallint", "int2", "pg_catalog.int2":
		baseGo = "int16"
		kind = KindInt
		switch {
		case emitPtr:
			nullGo = "*int16"
		case pgx5:
			nullGo = "pgtype.Int2"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		default:
			nullGo = "sql.NullInt16"
			nullImps = []string{"database/sql"}
		}

	case "float", "double precision", "float8", "pg_catalog.float8":
		baseGo = "float64"
		kind = KindFloat
		switch {
		case emitPtr:
			nullGo = "*float64"
		case pgx5:
			nullGo = "pgtype.Float8"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		default:
			nullGo = "sql.NullFloat64"
			nullImps = []string{"database/sql"}
		}

	case "real", "float4", "pg_catalog.float4":
		baseGo = "float32"
		kind = KindFloat
		switch {
		case emitPtr:
			nullGo = "*float32"
		case pgx5:
			nullGo = "pgtype.Float4"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		default:
			nullGo = "sql.NullFloat64"
			nullImps = []string{"database/sql"}
		}

	case "numeric", "pg_catalog.numeric", "money":
		kind = KindNumeric
		if pgx5 {
			baseGo = "pgtype.Numeric"
			nullGo = "pgtype.Numeric"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo = "string"
			nullGo = "sql.NullString"
			nullImps = []string{"database/sql"}
		}

	case "boolean", "bool", "pg_catalog.bool":
		baseGo = "bool"
		kind = KindBool
		switch {
		case emitPtr:
			nullGo = "*bool"
		case pgx5:
			nullGo = "pgtype.Bool"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		default:
			nullGo = "sql.NullBool"
			nullImps = []string{"database/sql"}
		}

	case "json", "pg_catalog.json":
		kind = KindJSON
		if pgx5 {
			baseGo = "[]byte"
			nullGo = "[]byte"
		} else {
			baseGo = "json.RawMessage"
			nullGo = "pqtype.NullRawMessage"
			baseImps = []string{"encoding/json"}
			nullImps = []string{"github.com/sqlc-dev/pqtype"}
		}

	case "jsonb", "pg_catalog.jsonb":
		kind = KindJSONB
		if pgx5 {
			baseGo = "[]byte"
			nullGo = "[]byte"
		} else {
			baseGo = "json.RawMessage"
			nullGo = "pqtype.NullRawMessage"
			baseImps = []string{"encoding/json"}
			nullImps = []string{"github.com/sqlc-dev/pqtype"}
		}

	case "bytea", "blob", "pg_catalog.bytea":
		baseGo = "[]byte"
		nullGo = "[]byte"
		kind = KindBytes

	case "date":
		kind = KindTime
		baseGo = "time.Time"
		baseImps = []string{"time"}
		if pgx5 {
			nullGo = "pgtype.Date"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			nullGo = "sql.NullTime"
			nullImps = []string{"database/sql"}
		}

	case "pg_catalog.time", "time":
		kind = KindTime
		if pgx5 {
			baseGo = "pgtype.Time"
			nullGo = "pgtype.Time"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo = "time.Time"
			baseImps = []string{"time"}
			nullGo = "sql.NullTime"
			nullImps = []string{"database/sql"}
		}

	case "pg_catalog.timetz", "timetz":
		if pgx5 {
			// Matches sqlc's pgx/v5 mapping for timetz.
			kind = KindOther
			baseGo = "interface{}"
			nullGo = "interface{}"
		} else {
			kind = KindTime
			baseGo = "time.Time"
			baseImps = []string{"time"}
			nullGo = "sql.NullTime"
			nullImps = []string{"database/sql"}
		}

	case "pg_catalog.timestamp", "timestamp":
		kind = KindTime
		baseGo = "time.Time"
		baseImps = []string{"time"}
		if pgx5 {
			nullGo = "pgtype.Timestamp"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			nullGo = "sql.NullTime"
			nullImps = []string{"database/sql"}
		}

	case "pg_catalog.timestamptz", "timestamptz":
		kind = KindTime
		baseGo = "time.Time"
		baseImps = []string{"time"}
		if pgx5 {
			nullGo = "pgtype.Timestamptz"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			nullGo = "sql.NullTime"
			nullImps = []string{"database/sql"}
		}

	case "text", "pg_catalog.varchar", "varchar", "character varying", "pg_catalog.bpchar", "bpchar", "char", "character", "string", "citext", "name", "ltree", "lquery", "ltxtquery":
		baseGo = "string"
		kind = KindText
		switch {
		case emitPtr:
			nullGo = "*string"
		case pgx5:
			nullGo = "pgtype.Text"
			nullImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		default:
			nullGo = "sql.NullString"
			nullImps = []string{"database/sql"}
		}

	case "uuid":
		kind = KindUUID
		if pgx5 {
			baseGo = "pgtype.UUID"
			nullGo = "pgtype.UUID"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo = "uuid.UUID"
			nullGo = "uuid.NullUUID"
			baseImps = []string{"github.com/google/uuid"}
		}

	case "interval", "pg_catalog.interval":
		kind = KindInt
		if pgx5 {
			baseGo = "pgtype.Interval"
			nullGo = "pgtype.Interval"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo = "int64"
			nullGo = "sql.NullInt64"
			nullImps = []string{"database/sql"}
		}

	default:
		// Check catalog enums.
		if enumName, ok := idx.matchEnum(col.GetType(), opts); ok {
			baseGo = enumName
			kind = KindEnum
			if opts.emitPointersForNullEnums() {
				nullGo = "*" + enumName
			} else {
				nullGo = "Null" + enumName
			}
			return
		}
		baseGo = "interface{}"
		nullGo = "interface{}"
		kind = KindOther
	}
	return
}

func (idx *CatalogIndex) matchEnum(id *plugin.Identifier, opts *Options) (string, bool) {
	if id == nil {
		return "", false
	}
	schema := id.GetSchema()
	if schema == "" {
		schema = idx.DefaultSchema
	}
	if m, ok := idx.Enums[schema]; ok {
		if _, exists := m[id.GetName()]; exists {
			name := id.GetName()
			if schema != idx.DefaultSchema {
				name = schema + "_" + name
			}
			return StructName(name, opts), true
		}
	}
	return "", false
}

func matchOverride(col *plugin.Column, defaultSchema string, opts *Options) (Override, bool) {
	// Prefer specific column overrides over general db_type overrides.
	if col.GetTable() != nil {
		colSchema := col.GetTable().GetSchema()
		if colSchema == "" {
			colSchema = defaultSchema
		}
		for _, ov := range opts.Overrides {
			if ov.Column == "" {
				continue
			}
			parts := strings.Split(ov.Column, ".")
			switch len(parts) {
			case 2:
				if parts[0] == col.GetTable().GetName() && parts[1] == col.GetName() {
					return ov, true
				}
			case 3:
				if parts[0] == colSchema && parts[1] == col.GetTable().GetName() && parts[2] == col.GetName() {
					return ov, true
				}
			}
		}
	}

	colType := sdk.DataType(col.GetType())
	colNullable := !col.GetNotNull() && !col.GetIsArray()
	for _, ov := range opts.Overrides {
		if ov.DBType != "" && (ov.DBType == colType || normalizePGType(ov.DBType) == normalizePGType(colType)) {
			if ov.Nullable == colNullable {
				return ov, true
			}
		}
	}
	return Override{}, false
}

func formatOverrideGoType(g GoTypeSpec) string {
	typ := g.TypeName
	if g.Package != "" {
		typ = g.Package + "." + typ
	}
	if g.pointerOuter {
		if g.Slice {
			typ = "[]" + typ
		}
		if g.Pointer {
			typ = "*" + typ
		}
		return typ
	}
	if g.Pointer {
		typ = "*" + typ
	}
	if g.Slice {
		typ = "[]" + typ
	}
	return typ
}

func normalizePGType(t string) string {
	t = strings.TrimPrefix(t, "pg_catalog.")
	switch t {
	case "integer", "int", "int4", "serial", "serial4":
		return "int4"
	case "bigint", "int8", "bigserial", "serial8":
		return "int8"
	case "smallint", "int2", "smallserial", "serial2":
		return "int2"
	case "float", "double precision", "float8":
		return "float8"
	case "real", "float4":
		return "float4"
	case "boolean", "bool":
		return "bool"
	case "varchar", "character varying", "bpchar", "character", "char", "string":
		return "text"
	case "timestamptz", "timestamp with time zone":
		return "timestamptz"
	case "timestamp", "timestamp without time zone":
		return "timestamp"
	default:
		return t
	}
}

func classifyPGType(raw string, isArray bool) ColumnKind {
	if isArray {
		return KindArray
	}
	switch normalizePGType(raw) {
	case "text", "citext", "name", "ltree":
		return KindText
	case "int2", "int4", "int8":
		return KindInt
	case "float4", "float8":
		return KindFloat
	case "numeric", "money":
		return KindNumeric
	case "bool":
		return KindBool
	case "date", "time", "timetz", "timestamp", "timestamptz":
		return KindTime
	case "json":
		return KindJSON
	case "jsonb":
		return KindJSONB
	case "bytea":
		return KindBytes
	case "uuid":
		return KindUUID
	default:
		return KindOther
	}
}

// StructName mirrors sqlc's internal/codegen/golang/struct.go:StructName.
func StructName(name string, opts *Options) string {
	if opts != nil {
		if rename := opts.Rename[name]; rename != "" {
			return rename
		}
	}
	out := ""
	name = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '_'
	}, name)

	for _, p := range strings.Split(name, "_") {
		if p == "" {
			continue
		}
		if opts != nil {
			if _, found := opts.initialismsMap[strings.ToLower(p)]; found {
				out += strings.ToUpper(p)
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(p)
		out += string(unicode.ToUpper(r)) + p[size:]
	}

	if out == "" {
		return "_"
	}
	r, _ := utf8.DecodeRuneInString(out)
	if unicode.IsDigit(r) {
		return "_" + out
	}
	return out
}

func ColumnName(c *plugin.Column, pos int) string {
	if c != nil && c.GetName() != "" {
		return c.GetName()
	}
	return fmt.Sprintf("column_%d", pos+1)
}

func singularize(name string, exclusions []string) string {
	for _, ex := range exclusions {
		if strings.EqualFold(name, ex) {
			return name
		}
	}
	switch strings.ToLower(name) {
	case "campus", "meta", "metadata":
		return name
	case "calories":
		return "calorie"
	case "waves":
		return "wave"
	}
	return upstreamInflection.Singular(name)
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

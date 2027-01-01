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
	KindOpaque // PG types without equality/ordering operators (e.g. json[]); only NullOps if nullable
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

// CatalogIndex provides fast lookup over tables, enums, composite types, and sqlc model structs.
type CatalogIndex struct {
	DefaultSchema  string
	Tables         map[string]map[string]*plugin.Table // schema -> table -> Table
	Enums          map[string]map[string]*plugin.Enum  // schema -> enum -> Enum
	CompositeTypes map[string]map[string]struct{}      // schema -> composite type name
	Models         []ModelStruct
}

func BuildCatalogIndex(req *plugin.GenerateRequest, opts *Options) *CatalogIndex {
	cat := req.GetCatalog()
	defaultSchema := "public"
	if cat != nil && cat.GetDefaultSchema() != "" {
		defaultSchema = cat.GetDefaultSchema()
	}
	idx := &CatalogIndex{
		DefaultSchema:  defaultSchema,
		Tables:         map[string]map[string]*plugin.Table{},
		Enums:          map[string]map[string]*plugin.Enum{},
		CompositeTypes: map[string]map[string]struct{}{},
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
		if idx.CompositeTypes[schema.GetName()] == nil {
			idx.CompositeTypes[schema.GetName()] = map[string]struct{}{}
		}
		for _, enum := range schema.GetEnums() {
			idx.Enums[schema.GetName()][enum.GetName()] = enum
		}
		for _, ct := range schema.GetCompositeTypes() {
			idx.CompositeTypes[schema.GetName()][ct.GetName()] = struct{}{}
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
	_, t := idx.FindTableWithSchema(schema, name)
	return t
}

func (idx *CatalogIndex) FindTableWithSchema(schema, name string) (string, *plugin.Table) {
	explicitSchema := schema != ""
	lookupSchema := schema
	if lookupSchema == "" {
		lookupSchema = idx.DefaultSchema
	}
	if m, ok := idx.Tables[lookupSchema]; ok {
		if t, ok := m[name]; ok {
			return lookupSchema, t
		}
	}
	// Only fall back across schemas when no explicit schema was specified.
	if explicitSchema {
		return "", nil
	}
	schemas := make([]string, 0, len(idx.Tables))
	for s := range idx.Tables {
		schemas = append(schemas, s)
	}
	sort.Strings(schemas)
	for _, s := range schemas {
		if t, ok := idx.Tables[s][name]; ok {
			return s, t
		}
	}
	return "", nil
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
	elemPG := pgArrayElemType(col.GetType(), idx.DefaultSchema)

	// Check explicit overrides first.
	if ov, isColOverride, ok := matchOverride(col, idx.DefaultSchema, opts); ok {
		goTyp := formatOverrideGoType(ov.GoType)
		var imports []string
		var aliases map[string]string
		if ov.GoType.ImportPath != "" {
			imports = append(imports, ov.GoType.ImportPath)
			if ov.GoType.Package != "" && (ov.GoType.explicitPackage || ov.GoType.Package != defaultPackageName(ov.GoType.ImportPath)) {
				aliases = map[string]string{ov.GoType.ImportPath: ov.GoType.Package}
			}
		}
		isArr := col.GetIsArray()
		dims := int(col.GetArrayDims())
		if isArr && dims <= 0 {
			dims = 1
		}
		if isArr {
			var fieldGo, baseTyp, elemGo string
			var needsPQ bool
			if !isColOverride {
				// db_type override specifies the element Go type (matching sqlc's innerType);
				// wrap with array dimensions just like sqlc's valueType.
				elemGo = goTyp
				fieldGo = strings.Repeat("[]", dims) + elemGo
				baseTyp = fieldGo
				needsPQ = !opts.isPGX() && fieldGo != "[]byte"
			} else {
				// column override specifies the complete Go type for the column as a whole.
				fieldGo = goTyp
				baseTyp = goTyp
				if ov.Nullable && !col.GetNotNull() {
					baseTyp = strings.TrimPrefix(goTyp, "*")
				}
				sliceTyp := strings.TrimPrefix(goTyp, "*")
				isGoSlice := strings.HasPrefix(sliceTyp, "[]")
				needsPQ = !opts.isPGX() && isGoSlice && sliceTyp != "[]byte"
				if dims == 1 {
					if isGoSlice {
						elemGo = strings.TrimPrefix(sliceTyp, "[]")
					} else {
						// Custom named array type (e.g. entity.Parent or *coltypes.Tags implementing Valuer/Scanner):
						// preserve 1D element operators (Contains, ContainsAll, Overlap) using the PG element Go type.
						var elemImps []string
						elemGo, _, _, elemImps, _ = idx.resolveScalarType(col, rawPGType, normPG, opts)
						if elemGo != "" {
							imports = append(imports, elemImps...)
						}
					}
				}
			}
			if needsPQ {
				imports = append(imports, "github.com/lib/pq")
			}
			kind := KindOther
			if elemPG == "json" || isOpaquePGType(elemPG) {
				// PostgreSQL has no equality/containment operators for json[], xml[], point[], polygon[], etc.
				kind = KindOpaque
			} else if dims == 1 && elemGo != "" {
				kind = KindArray
			}
			return TypeInfo{
				FieldGoType:   fieldGo,
				BaseGoType:    baseTyp,
				ElemGoType:    elemGo,
				ElemPGType:    elemPG,
				PGType:        elemPG + "[]",
				Kind:          kind,
				Nullable:      !col.GetNotNull(),
				IsArray:       true,
				ArrayDims:     dims,
				NeedsPQArray:  needsPQ,
				Imports:       dedupeStrings(imports),
				ImportAliases: aliases,
			}
		}
		baseTyp := goTyp
		if ov.Nullable && !col.GetNotNull() {
			baseTyp = strings.TrimPrefix(goTyp, "*")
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
		if elemPG == "json" || isOpaquePGType(elemPG) {
			// PostgreSQL has no equality/containment operators for json[], xml[], point[], polygon[], etc.
			arrKind = KindOpaque
		} else if dims > 1 {
			// Multi-dimensional arrays do not support 1D ARRAY[$1] / @> element operators.
			arrKind = KindOther
		}
		return TypeInfo{
			FieldGoType:  fieldGo,
			BaseGoType:   fieldGo,
			ElemGoType:   elemGo,
			ElemPGType:   elemPG,
			PGType:       elemPG + "[]",
			Kind:         arrKind,
			Nullable:     !col.GetNotNull(),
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

	case "numeric", "pg_catalog.numeric":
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

	case "money":
		// PostgreSQL money does not support pgtype.Numeric codec or money + numeric arithmetic.
		kind = KindOther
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

	case "pg_catalog.time", "time", "time without time zone":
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

	case "pg_catalog.timetz", "timetz", "time with time zone":
		// Matches sqlc's gotype/postgresql.go mapping for timetz across both pgx/v5 and stdlib.
		kind = KindTime
		baseGo = "time.Time"
		baseImps = []string{"time"}
		if emitPtr {
			nullGo = "*time.Time"
		} else {
			nullGo = "sql.NullTime"
			nullImps = []string{"database/sql"}
		}

	case "pg_catalog.timestamp", "timestamp", "timestamp without time zone":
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

	case "pg_catalog.timestamptz", "timestamptz", "timestamp with time zone":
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

	case "text", "pg_catalog.varchar", "varchar", "character varying", "pg_catalog.bpchar", "bpchar", "char", "character", "string", "citext", "name":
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

	case "ltree", "lquery", "ltxtquery":
		// ltree/lquery/ltxtquery do not support LIKE/ILIKE/LOWER or generic < > on lquery/ltxtquery.
		baseGo = "string"
		kind = KindOther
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

	case "inet":
		kind = KindOther
		if pgx5 {
			baseGo = "netip.Addr"
			nullGo = "*netip.Addr"
			baseImps = []string{"net/netip"}
		} else {
			baseGo = "pqtype.Inet"
			nullGo = "pqtype.Inet"
			baseImps = []string{"github.com/sqlc-dev/pqtype"}
		}

	case "cidr":
		kind = KindOther
		if pgx5 {
			baseGo = "netip.Prefix"
			nullGo = "*netip.Prefix"
			baseImps = []string{"net/netip"}
		} else {
			baseGo = "pqtype.CIDR"
			nullGo = "pqtype.CIDR"
			baseImps = []string{"github.com/sqlc-dev/pqtype"}
		}

	case "macaddr", "macaddr8":
		kind = KindOther
		if pgx5 {
			baseGo = "net.HardwareAddr"
			nullGo = "net.HardwareAddr"
			baseImps = []string{"net"}
		} else {
			baseGo = "pqtype.Macaddr"
			nullGo = "pqtype.Macaddr"
			baseImps = []string{"github.com/sqlc-dev/pqtype"}
		}

	case "interval", "pg_catalog.interval":
		// interval under database/sql maps to int64 which cannot be compared/added to PG interval.
		kind = KindOther
		if pgx5 {
			baseGo = "pgtype.Interval"
			nullGo = "pgtype.Interval"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo = "int64"
			nullGo = "sql.NullInt64"
			nullImps = []string{"database/sql"}
		}

	case "daterange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Range[pgtype.Date]", "pgtype.Range[pgtype.Date]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "datemultirange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Multirange[pgtype.Range[pgtype.Date]]", "pgtype.Multirange[pgtype.Range[pgtype.Date]]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "tsrange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Range[pgtype.Timestamp]", "pgtype.Range[pgtype.Timestamp]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "tsmultirange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Multirange[pgtype.Range[pgtype.Timestamp]]", "pgtype.Multirange[pgtype.Range[pgtype.Timestamp]]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "tstzrange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Range[pgtype.Timestamptz]", "pgtype.Range[pgtype.Timestamptz]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "tstzmultirange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Multirange[pgtype.Range[pgtype.Timestamptz]]", "pgtype.Multirange[pgtype.Range[pgtype.Timestamptz]]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "numrange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Range[pgtype.Numeric]", "pgtype.Range[pgtype.Numeric]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "nummultirange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Multirange[pgtype.Range[pgtype.Numeric]]", "pgtype.Multirange[pgtype.Range[pgtype.Numeric]]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "int4range":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Range[pgtype.Int4]", "pgtype.Range[pgtype.Int4]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "int4multirange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Multirange[pgtype.Range[pgtype.Int4]]", "pgtype.Multirange[pgtype.Range[pgtype.Int4]]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "int8range":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Range[pgtype.Int8]", "pgtype.Range[pgtype.Int8]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "int8multirange":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Multirange[pgtype.Range[pgtype.Int8]]", "pgtype.Multirange[pgtype.Range[pgtype.Int8]]"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "hstore":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Hstore", "pgtype.Hstore"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "bit", "varbit", "bit varying", "pg_catalog.bit", "pg_catalog.varbit":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Bits", "pgtype.Bits"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "cid", "oid", "xid":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Uint32", "pgtype.Uint32"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "xid8":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Uint64", "pgtype.Uint64"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "tid":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.TID", "pgtype.TID"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "box":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Box", "pgtype.Box"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "circle":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Circle", "pgtype.Circle"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "xml", "pg_catalog.xml":
		// PostgreSQL xml has no = or < operators; expose only NullOps when nullable.
		baseGo, nullGo = "interface{}", "interface{}"
		kind = KindOpaque
	case "line":
		kind = KindOpaque
		if pgx5 {
			baseGo, nullGo = "pgtype.Line", "pgtype.Line"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "lseg":
		kind = KindOther
		if pgx5 {
			baseGo, nullGo = "pgtype.Lseg", "pgtype.Lseg"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "path":
		kind = KindOpaque
		if pgx5 {
			baseGo, nullGo = "pgtype.Path", "pgtype.Path"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "point":
		kind = KindOpaque
		if pgx5 {
			baseGo, nullGo = "pgtype.Point", "pgtype.Point"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "polygon":
		kind = KindOpaque
		if pgx5 {
			baseGo, nullGo = "pgtype.Polygon", "pgtype.Polygon"
			baseImps = []string{"github.com/jackc/pgx/v5/pgtype"}
		} else {
			baseGo, nullGo = "any", "any"
		}
	case "vector":
		kind = KindOther
		if pgx5 {
			baseGo = "pgvector.Vector"
			if emitPtr {
				nullGo = "*pgvector.Vector"
			} else {
				nullGo = "pgvector.Vector"
			}
			baseImps = []string{"github.com/pgvector/pgvector-go"}
		} else {
			baseGo, nullGo = "any", "any"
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
		// Check catalog composite types (sqlc maps them to string / *string / sql.NullString).
		if idx.matchCompositeType(col.GetType()) {
			baseGo = "string"
			kind = KindOther
			if emitPtr {
				nullGo = "*string"
			} else {
				nullGo = "sql.NullString"
				nullImps = []string{"database/sql"}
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
	name := id.GetName()
	if schema == "" && strings.Contains(name, ".") {
		parts := strings.Split(name, ".")
		schema = parts[len(parts)-2]
		name = parts[len(parts)-1]
	}
	if schema == "" {
		schema = idx.DefaultSchema
	}
	if m, ok := idx.Enums[schema]; ok {
		if _, exists := m[name]; exists {
			goBase := name
			if schema != idx.DefaultSchema {
				goBase = schema + "_" + name
			}
			return StructName(goBase, opts), true
		}
	}
	return "", false
}

func (idx *CatalogIndex) matchCompositeType(id *plugin.Identifier) bool {
	if id == nil {
		return false
	}
	schema := id.GetSchema()
	name := id.GetName()
	if schema == "" && strings.Contains(name, ".") {
		parts := strings.Split(name, ".")
		schema = parts[len(parts)-2]
		name = parts[len(parts)-1]
	}
	if schema == "" {
		schema = idx.DefaultSchema
	}
	if m, ok := idx.CompositeTypes[schema]; ok {
		_, exists := m[name]
		return exists
	}
	return false
}

func matchWildcard(pattern, s string) bool {
	if pattern == "*" {
		return true
	}
	if !strings.Contains(pattern, "*") {
		return pattern == s
	}
	pi, si := 0, 0
	starIdx, matchIdx := -1, 0
	for si < len(s) {
		if pi < len(pattern) && pattern[pi] == s[si] {
			pi++
			si++
		} else if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = si
			pi++
		} else if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			si = matchIdx
		} else {
			return false
		}
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

func matchOverride(col *plugin.Column, defaultSchema string, opts *Options) (Override, bool, bool) {
	// Prefer specific column overrides over general db_type overrides (matching sqlc valueType).
	if col.GetTable() != nil {
		colSchema := col.GetTable().GetSchema()
		if colSchema == "" {
			colSchema = defaultSchema
		}
		tblName := col.GetTable().GetName()
		colName := col.GetOriginalName()
		if colName == "" {
			colName = col.GetName()
		}
		for _, ov := range opts.Overrides {
			if ov.Column == "" || ov.GoType.TypeName == "" {
				continue
			}
			if ov.Engine != "" && !strings.EqualFold(ov.Engine, "postgresql") {
				continue
			}
			parts := strings.Split(ov.Column, ".")
			switch len(parts) {
			case 2:
				if colSchema == defaultSchema && matchWildcard(parts[0], tblName) && matchWildcard(parts[1], colName) {
					return ov, true, true
				}
			case 3:
				if matchWildcard(parts[0], colSchema) && matchWildcard(parts[1], tblName) && matchWildcard(parts[2], colName) {
					return ov, true, true
				}
			case 4:
				if matchWildcard(parts[0], col.GetTable().GetCatalog()) && matchWildcard(parts[1], colSchema) && matchWildcard(parts[2], tblName) && matchWildcard(parts[3], colName) {
					return ov, true, true
				}
			}
		}
	}

	// Match db_type overrides exactly against sdk.DataType(col.Type), matching sqlc's MatchesColumn.
	colType := sdk.DataType(col.GetType())
	notNull := col.GetNotNull() || col.GetIsArray()
	for _, ov := range opts.Overrides {
		if ov.DBType == "" || ov.GoType.TypeName == "" {
			continue
		}
		if ov.Engine != "" && !strings.EqualFold(ov.Engine, "postgresql") {
			continue
		}
		if ov.DBType == colType && ov.Nullable != notNull && ov.Unsigned == col.GetUnsigned() {
			return ov, false, true
		}
	}
	return Override{}, false, false
}

// pgArrayElemType returns the PostgreSQL array element type name for ARRAY[...]::T[]
// casts, preserving distinct types like varchar and bpchar (unlike normalizePGType which
// collapses them to text for operator classification) and quoting mixed-case/reserved identifiers.
func pgArrayElemType(id *plugin.Identifier, defaultSchema string) string {
	if id == nil {
		return ""
	}
	raw := strings.TrimPrefix(sdk.DataType(id), "pg_catalog.")
	switch raw {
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
	case "varchar", "character varying":
		return "varchar"
	case "bpchar", "character", "char":
		return "bpchar"
	case "timestamptz", "timestamp with time zone":
		return "timestamptz"
	case "timestamp", "timestamp without time zone":
		return "timestamp"
	case "text", "uuid", "json", "jsonb", "bytea", "numeric", "date", "time", "timetz", "interval", "inet", "cidr", "macaddr", "macaddr8", "citext", "ltree":
		return raw
	default:
		schema := id.GetSchema()
		name := raw
		if strings.Contains(raw, ".") {
			parts := strings.Split(raw, ".")
			schema = parts[len(parts)-2]
			name = parts[len(parts)-1]
		}
		if schema != "" && schema != "pg_catalog" && schema != defaultSchema {
			return quotePGIdent(schema) + "." + quotePGIdent(name)
		}
		return quotePGIdent(name)
	}
}

func formatOverrideGoType(g GoTypeSpec) string {
	typ := g.TypeName
	if g.Package != "" {
		typ = g.Package + "." + typ
	}
	dims := g.SliceDims
	if g.Slice && dims == 0 {
		dims = 1
	}
	prefix := strings.Repeat("[]", dims)
	if g.pointerOuter {
		typ = prefix + typ
		if g.Pointer {
			typ = "*" + typ
		}
		return typ
	}
	if g.Pointer {
		typ = "*" + typ
	}
	if dims > 0 {
		typ = prefix + typ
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

func isOpaquePGType(raw string) bool {
	base := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), "[]"), "pg_catalog.")
	switch base {
	case "xml", "point", "polygon", "line", "path":
		return true
	}
	return false
}

func supportsOrderBy(ti TypeInfo) bool {
	if ti.Kind == KindJSON || ti.Kind == KindOpaque {
		return false
	}
	base := strings.TrimPrefix(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(ti.PGType)), "[]"), "pg_catalog.")
	switch base {
	case "json", "xml", "point", "polygon", "line", "lseg", "box", "path", "circle", "xid", "cid":
		return false
	}
	return true
}

func classifyPGType(raw string, isArray bool) ColumnKind {
	norm := normalizePGType(raw)
	if isArray {
		if norm == "json" || isOpaquePGType(norm) {
			return KindOpaque
		}
		return KindArray
	}
	if isOpaquePGType(norm) {
		return KindOpaque
	}
	switch norm {
	case "text", "citext", "name":
		return KindText
	case "int2", "int4", "int8":
		return KindInt
	case "float4", "float8":
		return KindFloat
	case "numeric":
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
			if _, found := opts.initialismsMap[p]; found {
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

package dyn_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sqlc-dev/plugin-sdk-go/plugin"

	"github.com/srikrsna/sqlc/dyn"
)

func TestParseDirectives(t *testing.T) {
	tests := []struct {
		name      string
		comments  []string
		defPrefix string
		want      dyn.Directives
		wantErr   string
	}{
		{
			name:      "no directives",
			comments:  []string{" regular doc comment"},
			defPrefix: "__",
			want:      dyn.Directives{FilterPrefix: "__"},
		},
		{
			name:      "select order filter_prefix",
			comments:  []string{" dynamic: select, order, filter_prefix=_f_"},
			defPrefix: "__",
			want: dyn.Directives{
				Select:          true,
				Order:           true,
				FilterPrefix:    "_f_",
				HasCustomPrefix: true,
				HasAnyDirective: true,
			},
		},
		{
			name:      "update all and select across multiple lines",
			comments:  []string{" DYNAMIC: update(*)", " dynamic: select"},
			defPrefix: "__",
			want: dyn.Directives{
				Select:          true,
				Update:          true,
				UpdateAll:       true,
				FilterPrefix:    "__",
				HasAnyDirective: true,
			},
		},
		{
			name:      "update scoped",
			comments:  []string{" dynamic: update"},
			defPrefix: "__",
			want: dyn.Directives{
				Update:          true,
				FilterPrefix:    "__",
				HasAnyDirective: true,
			},
		},
		{
			name:      "empty directive error",
			comments:  []string{" dynamic:   "},
			defPrefix: "__",
			wantErr:   "empty dynamic directive",
		},
		{
			name:      "empty filter_prefix error",
			comments:  []string{" dynamic: filter_prefix="},
			defPrefix: "__",
			wantErr:   "filter_prefix cannot be empty",
		},
		{
			name:      "unknown token error",
			comments:  []string{" dynamic: select, bogus"},
			defPrefix: "__",
			wantErr:   "unknown dynamic directive",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := dyn.ParseDirectives("TestQuery", tc.comments, tc.defPrefix)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseOptions(t *testing.T) {
	globalOpts := `{"sql_package":"pgx/v5","emit_pointers_for_null_types":true,"inflection_exclude_table_names":["campus"],"overrides":[{"db_type":"uuid","nullable":false,"go_type":"github.com/google/uuid.UUID"}]}`
	pluginOpts := `{"package":"mydb","filter_prefix":"_q_","inflection_exclude_table_names":["status"],"rename":{"org_id":"OrgID"},"overrides":[{"column":"users.meta","nullable":true,"go_type":{"import":"encoding/json","type":"RawMessage","pointer":true}}]}`

	req := &plugin.GenerateRequest{
		GlobalOptions: []byte(globalOpts),
		PluginOptions: []byte(pluginOpts),
	}
	opts, err := dyn.ParseOptions(req)
	if err != nil {
		t.Fatalf("ParseOptions failed: %v", err)
	}
	if opts.Package != "mydb" || opts.SQLPackage != "pgx/v5" || opts.FilterPrefix != "_q_" {
		t.Fatalf("unexpected opts: %+v", opts)
	}
	if !opts.EmitPointersForNullTypes {
		t.Fatal("expected EmitPointersForNullTypes=true from global options")
	}
	// Global overrides precede plugin overrides, matching sqlc's opts.Parse.
	if len(opts.Overrides) != 2 || opts.Overrides[0].DBType != "uuid" || opts.Overrides[1].Column != "users.meta" {
		t.Fatalf("expected merged overrides (global first, plugin second), got: %+v", opts.Overrides)
	}
	if len(opts.InflectionExcludeTableNames) != 2 {
		t.Fatalf("expected merged inflection_exclude_table_names, got: %+v", opts.InflectionExcludeTableNames)
	}

	// Default package from settings.codegen.out
	req2 := &plugin.GenerateRequest{
		Settings: &plugin.Settings{
			Codegen: &plugin.Codegen{Out: "internal/gen/sqlc"},
		},
	}
	opts2, err := dyn.ParseOptions(req2)
	if err != nil {
		t.Fatalf("ParseOptions default failed: %v", err)
	}
	if opts2.Package != "sqlc" || opts2.FilterPrefix != "__" {
		t.Fatalf("unexpected default opts: %+v", opts2)
	}

	// Unsupported sql_package errors (including dropped pgx/v4).
	for _, pkg := range []string{"pgx/v4", "pgx/v3", "unknown"} {
		_, err := dyn.ParseOptions(&plugin.GenerateRequest{PluginOptions: []byte(`{"sql_package":"` + pkg + `"}`)})
		if err == nil || !strings.Contains(err.Error(), "unsupported sql_package") {
			t.Fatalf("expected unsupported sql_package error for %q, got %v", pkg, err)
		}
	}

	// Invalid JSON errors
	if _, err := dyn.ParseOptions(&plugin.GenerateRequest{GlobalOptions: []byte("{bad")}); err == nil {
		t.Fatal("expected error for invalid global_options")
	}
	if _, err := dyn.ParseOptions(&plugin.GenerateRequest{PluginOptions: []byte("{bad")}); err == nil {
		t.Fatal("expected error for invalid plugin_options")
	}
}

func TestTypeResolutionAndModelMatching(t *testing.T) {
	cat := &plugin.Catalog{
		DefaultSchema: "public",
		Schemas: []*plugin.Schema{
			{
				Name: "public",
				Enums: []*plugin.Enum{
					{Name: "account_status", Vals: []string{"active", "disabled"}},
				},
				Tables: []*plugin.Table{
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "widgets"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "parent", NotNull: true, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "text"}},
							{Name: "matrix", NotNull: true, IsArray: true, ArrayDims: 2, Type: &plugin.Identifier{Name: "text"}},
							{Name: "count", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "small_num", NotNull: false, Type: &plugin.Identifier{Name: "int2"}},
							{Name: "mid_num", NotNull: false, Type: &plugin.Identifier{Name: "int4"}},
							{Name: "ratio", NotNull: false, Type: &plugin.Identifier{Name: "float8"}},
							{Name: "f32", NotNull: true, Type: &plugin.Identifier{Name: "float4"}},
							{Name: "price", NotNull: false, Type: &plugin.Identifier{Name: "numeric"}},
							{Name: "active", NotNull: false, Type: &plugin.Identifier{Name: "bool"}},
							{Name: "raw_json", NotNull: false, Type: &plugin.Identifier{Name: "json"}},
							{Name: "payload", NotNull: false, Type: &plugin.Identifier{Name: "jsonb"}},
							{Name: "raw_bytes", NotNull: true, Type: &plugin.Identifier{Name: "bytea"}},
							{Name: "created_at", NotNull: true, Type: &plugin.Identifier{Name: "timestamptz"}},
							{Name: "timestamps", NotNull: true, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "timestamptz"}},
							{Name: "deleted_at", NotNull: false, Type: &plugin.Identifier{Name: "timestamp"}},
							{Name: "due_date", NotNull: false, Type: &plugin.Identifier{Name: "date"}},
							{Name: "wall_time", NotNull: false, Type: &plugin.Identifier{Name: "timetz"}},
							{Name: "uid", NotNull: false, Type: &plugin.Identifier{Name: "uuid"}},
							{Name: "dur", NotNull: false, Type: &plugin.Identifier{Name: "interval"}},
							{Name: "status", NotNull: false, Type: &plugin.Identifier{Schema: "public", Name: "account_status"}},
						},
					},
				},
			},
		},
	}

	// Test database/sql types
	optsStd, _ := dyn.ParseOptions(&plugin.GenerateRequest{Catalog: cat})
	idxStd := dyn.BuildCatalogIndex(&plugin.GenerateRequest{Catalog: cat}, optsStd)
	tbl := idxStd.FindTable("public", "widgets")
	if tbl == nil {
		t.Fatal("expected widgets table")
	}
	// Explicit non-existent schema must NOT fall back to public.
	if got := idxStd.FindTable("missing_schema", "widgets"); got != nil {
		t.Fatalf("expected nil for explicit missing_schema.widgets, got %v", got)
	}

	wantStd := map[string]struct {
		field string
		base  string
		kind  dyn.ColumnKind
		null  bool
	}{
		"id":         {"string", "string", dyn.KindText, false},
		"parent":     {"[]string", "[]string", dyn.KindArray, false},
		"matrix":     {"[][]string", "[][]string", dyn.KindOther, false},
		"count":      {"int64", "int64", dyn.KindInt, false},
		"small_num":  {"sql.NullInt16", "int16", dyn.KindInt, true},
		"mid_num":    {"sql.NullInt32", "int32", dyn.KindInt, true},
		"ratio":      {"sql.NullFloat64", "float64", dyn.KindFloat, true},
		"f32":        {"float32", "float32", dyn.KindFloat, false},
		"price":      {"sql.NullString", "string", dyn.KindNumeric, true},
		"active":     {"sql.NullBool", "bool", dyn.KindBool, true},
		"raw_json":   {"pqtype.NullRawMessage", "json.RawMessage", dyn.KindJSON, true},
		"payload":    {"pqtype.NullRawMessage", "json.RawMessage", dyn.KindJSONB, true},
		"raw_bytes":  {"[]byte", "[]byte", dyn.KindBytes, false},
		"created_at": {"time.Time", "time.Time", dyn.KindTime, false},
		"timestamps": {"[]time.Time", "[]time.Time", dyn.KindArray, false},
		"deleted_at": {"sql.NullTime", "time.Time", dyn.KindTime, true},
		"due_date":   {"sql.NullTime", "time.Time", dyn.KindTime, true},
		"wall_time":  {"sql.NullTime", "time.Time", dyn.KindTime, true},
		"uid":        {"uuid.NullUUID", "uuid.UUID", dyn.KindUUID, true},
		"dur":        {"sql.NullInt64", "int64", dyn.KindOther, true},
		"status":     {"NullAccountStatus", "AccountStatus", dyn.KindEnum, true},
	}
	for _, col := range tbl.Columns {
		ti := idxStd.ResolveColumnType(col, optsStd)
		w := wantStd[col.Name]
		if ti.FieldGoType != w.field || ti.BaseGoType != w.base || ti.Kind != w.kind || ti.Nullable != w.null {
			t.Errorf("col %s (stdlib): got %+v, want %+v", col.Name, ti, w)
		}
	}

	// Test pgx/v5 types with pointers for null
	optsPGX, _ := dyn.ParseOptions(&plugin.GenerateRequest{
		Catalog:       cat,
		PluginOptions: []byte(`{"sql_package":"pgx/v5","emit_pointers_for_null_types":true}`),
	})
	idxPGX := dyn.BuildCatalogIndex(&plugin.GenerateRequest{Catalog: cat}, optsPGX)
	for _, col := range tbl.Columns {
		ti := idxPGX.ResolveColumnType(col, optsPGX)
		switch col.Name {
		case "parent":
			if ti.NeedsPQArray {
				t.Error("pgx/v5 should not set NeedsPQArray")
			}
		case "mid_num":
			if ti.FieldGoType != "*int32" {
				t.Errorf("pgx/v5 pointer null mid_num: got %s, want *int32", ti.FieldGoType)
			}
		case "status":
			if ti.FieldGoType != "*AccountStatus" {
				t.Errorf("pgx/v5 pointer null status: got %s, want *AccountStatus", ti.FieldGoType)
			}
		case "timestamps":
			if ti.FieldGoType != "[]pgtype.Timestamptz" || ti.ElemGoType != "pgtype.Timestamptz" {
				t.Errorf("pgx/v5 timestamptz[]: got %+v, want []pgtype.Timestamptz", ti)
			}
		case "wall_time":
			if ti.FieldGoType != "*time.Time" || ti.Kind != dyn.KindTime {
				t.Errorf("pgx/v5 timetz: got %+v, want *time.Time (KindTime)", ti)
			}
		}
	}

	// Test override edge cases: *[]T vs []*T, integer normalization, custom named array override (e.g. entity.Parent),
	// nullable db_type pointer stripping vs inherent column pointer preservation (issue #1).
	optsOv, err := dyn.ParseOptions(&plugin.GenerateRequest{
		Catalog: cat,
		PluginOptions: []byte(`{
			"overrides": [
				{"db_type":"integer","nullable":false,"go_type":"int"},
				{"db_type":"timestamptz","nullable":true,"go_type":{"import":"time","type":"Time","pointer":true}},
				{"column":"widgets.parent","nullable":false,"go_type":"*[]string"},
				{"column":"widgets.opt_parent","nullable":true,"go_type":"*[]string"},
				{"column":"widgets.matrix","nullable":false,"go_type":"[]*string"},
				{"column":"widgets.tags","nullable":false,"go_type":"github.com/calipy/app/entity.Parent"},
				{"column":"widgets.ptr_tags","go_type":{"import":"github.com/example/coltypes","package":"coltypes","type":"TagList","pointer":true}},
				{"column":"widgets.address","go_type":{"import":"github.com/example/coltypes","package":"coltypes","type":"PostalAddress","pointer":true}},
				{"column":"widgets.expires_in","go_type":{"import":"github.com/example/coltypes","package":"coltypes","type":"CalendarDuration","pointer":true}}
			]
		}`),
	})
	if err != nil {
		t.Fatalf("ParseOptions override test failed: %v", err)
	}
	idxOv := dyn.BuildCatalogIndex(&plugin.GenerateRequest{Catalog: cat}, optsOv)
	intCol := &plugin.Column{Name: "n", NotNull: true, Type: &plugin.Identifier{Name: "integer"}}
	if ti := idxOv.ResolveColumnType(intCol, optsOv); ti.FieldGoType != "int" || ti.Kind != dyn.KindInt {
		t.Errorf("integer override: got %+v, want int/KindInt", ti)
	}
	// db_type override with nullable: true + pointer: true strips * for BaseGoType.
	nullTsCol := &plugin.Column{Name: "verified_at", NotNull: false, Type: &plugin.Identifier{Name: "timestamptz"}}
	if ti := idxOv.ResolveColumnType(nullTsCol, optsOv); ti.FieldGoType != "*time.Time" || ti.BaseGoType != "time.Time" || !ti.Nullable {
		t.Errorf("nullable db_type pointer override: got %+v, want FieldGoType=*time.Time BaseGoType=time.Time Nullable=true", ti)
	}
	// Inherent pointer column overrides preserve * in BaseGoType for both NOT NULL and nullable columns.
	addrCol := &plugin.Column{Name: "address", NotNull: true, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "jsonb"}}
	if ti := idxOv.ResolveColumnType(addrCol, optsOv); ti.FieldGoType != "*coltypes.PostalAddress" || ti.BaseGoType != "*coltypes.PostalAddress" || ti.Nullable || ti.Kind != dyn.KindJSONB {
		t.Errorf("NOT NULL inherent pointer override: got %+v, want *coltypes.PostalAddress (preserved) KindJSONB", ti)
	}
	expCol := &plugin.Column{Name: "expires_in", NotNull: false, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "jsonb"}}
	if ti := idxOv.ResolveColumnType(expCol, optsOv); ti.FieldGoType != "*coltypes.CalendarDuration" || ti.BaseGoType != "*coltypes.CalendarDuration" || !ti.Nullable || ti.Kind != dyn.KindJSONB {
		t.Errorf("nullable inherent pointer override: got %+v, want *coltypes.CalendarDuration (preserved) Nullable=true KindJSONB", ti)
	}
	parentCol := &plugin.Column{Name: "parent", NotNull: true, IsArray: true, ArrayDims: 1, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "text"}}
	if ti := idxOv.ResolveColumnType(parentCol, optsOv); ti.FieldGoType != "*[]string" || ti.BaseGoType != "*[]string" || ti.ElemGoType != "string" || ti.Kind != dyn.KindArray || !ti.NeedsPQArray {
		t.Errorf("parent *[]string override: got %+v, want FieldGoType=*[]string BaseGoType=*[]string ElemGoType=string KindArray NeedsPQArray=true", ti)
	}
	optParentCol := &plugin.Column{Name: "opt_parent", NotNull: false, IsArray: true, ArrayDims: 1, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "text"}}
	if ti := idxOv.ResolveColumnType(optParentCol, optsOv); ti.FieldGoType != "*[]string" || ti.BaseGoType != "[]string" || ti.ElemGoType != "string" || ti.Kind != dyn.KindArray || !ti.NeedsPQArray {
		t.Errorf("nullable opt_parent *[]string override: got %+v, want FieldGoType=*[]string BaseGoType=[]string ElemGoType=string KindArray NeedsPQArray=true", ti)
	}
	tagsCol := &plugin.Column{Name: "tags", NotNull: true, IsArray: true, ArrayDims: 1, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "text"}}
	if ti := idxOv.ResolveColumnType(tagsCol, optsOv); ti.FieldGoType != "entity.Parent" || ti.BaseGoType != "entity.Parent" || ti.ElemGoType != "string" || ti.Kind != dyn.KindArray || ti.NeedsPQArray {
		t.Errorf("tags entity.Parent override: got %+v, want FieldGoType=entity.Parent ElemGoType=string KindArray NeedsPQArray=false", ti)
	}
	ptrTagsCol := &plugin.Column{Name: "ptr_tags", NotNull: true, IsArray: true, ArrayDims: 1, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "text"}}
	if ti := idxOv.ResolveColumnType(ptrTagsCol, optsOv); ti.FieldGoType != "*coltypes.TagList" || ti.BaseGoType != "*coltypes.TagList" || ti.ElemGoType != "string" || ti.Kind != dyn.KindArray || ti.NeedsPQArray {
		t.Errorf("ptr_tags *coltypes.TagList override: got %+v, want FieldGoType=*coltypes.TagList BaseGoType=*coltypes.TagList ElemGoType=string KindArray NeedsPQArray=false", ti)
	}
	matrixCol := &plugin.Column{Name: "matrix", NotNull: true, IsArray: true, ArrayDims: 2, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "text"}}
	if ti := idxOv.ResolveColumnType(matrixCol, optsOv); ti.FieldGoType != "[]*string" {
		t.Errorf("matrix []*string override: got %+v, want FieldGoType=[]*string", ti)
	}
}

func TestAnalyzerErrorCases(t *testing.T) {
	cat := &plugin.Catalog{
		DefaultSchema: "public",
		Schemas: []*plugin.Schema{{
			Name: "public",
			Tables: []*plugin.Table{{
				Rel: &plugin.Identifier{Schema: "public", Name: "items"},
				Columns: []*plugin.Column{
					{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
					{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				},
			}},
		}},
	}

	tests := []struct {
		name    string
		query   *plugin.Query
		wantErr string
	}{
		{
			name: "select on exec query",
			query: &plugin.Query{
				Name:     "BadSelect",
				Cmd:      ":exec",
				Text:     "DELETE FROM items WHERE id = $1",
				Comments: []string{" dynamic: select"},
			},
			wantErr: "-- dynamic: select requires a row-returning query",
		},
		{
			name: "select on UNION query",
			query: &plugin.Query{
				Name:     "BadUnionSelect",
				Cmd:      ":many",
				Text:     "SELECT id, name FROM items UNION SELECT id, name FROM items",
				Comments: []string{" dynamic: select"},
				Columns: []*plugin.Column{
					{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
					{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				},
			},
			wantErr: "UNION/INTERSECT/EXCEPT",
		},
		{
			name: "sqlc.slice in dynamic query",
			query: &plugin.Query{
				Name:     "BadSlice",
				Cmd:      ":many",
				Text:     "SELECT id FROM items WHERE id = ANY($1) AND $2",
				Comments: []string{" dynamic: order"},
				Columns: []*plugin.Column{
					{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				},
				Params: []*plugin.Parameter{
					{Number: 1, Column: &plugin.Column{Name: "ids", IsSqlcSlice: true, Type: &plugin.Identifier{Name: "text"}}},
					{Number: 2, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
				},
			},
			wantErr: "sqlc.slice",
		},
		{
			name: "order on update query",
			query: &plugin.Query{
				Name:     "BadOrder",
				Cmd:      ":exec",
				Text:     "UPDATE items SET name = $1 WHERE id = $2",
				Comments: []string{" dynamic: order"},
			},
			wantErr: "-- dynamic: order is only supported on SELECT",
		},
		{
			name: "update on select query",
			query: &plugin.Query{
				Name:     "BadUpdate",
				Cmd:      ":many",
				Text:     "SELECT id FROM items",
				Comments: []string{" dynamic: update"},
			},
			wantErr: "-- dynamic: update requires an UPDATE statement",
		},
		{
			name: "update without self assignment",
			query: &plugin.Query{
				Name:     "BadUpdateNoSelf",
				Cmd:      ":exec",
				Text:     "UPDATE items SET name = 'fixed' WHERE id = $1",
				Comments: []string{" dynamic: update"},
			},
			wantErr: "requires at least one 'col = col'",
		},
		{
			name: "empty filter name after prefix",
			query: &plugin.Query{
				Name: "BadEmptyFilterName",
				Cmd:  ":many",
				Text: "SELECT id FROM items WHERE $1",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}},
				}},
			},
			wantErr: "must have a name after prefix",
		},
		{
			name: "invalid SQL syntax",
			query: &plugin.Query{
				Name:     "BadSQL",
				Cmd:      ":many",
				Text:     "SELECT FROM WHERE ???",
				Comments: []string{" dynamic: select"},
			},
			wantErr: "parse SQL",
		},
		{
			name: "unsupported command batchexec",
			query: &plugin.Query{
				Name: "BadBatch",
				Cmd:  ":batchexec",
				Text: "DELETE FROM items WHERE $1",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: `do not support command ":batchexec"`,
		},
		{
			name: "negated filter under SQL NOT",
			query: &plugin.Query{
				Name: "BadNotFilter",
				Cmd:  ":execrows",
				Text: "DELETE FROM items WHERE NOT $1::bool",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__keep", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "cannot be negated in SQL",
		},
		{
			name: "negated filter under SQL IS FALSE",
			query: &plugin.Query{
				Name: "BadIsFalseFilter",
				Cmd:  ":execrows",
				Text: "DELETE FROM items WHERE $1 IS FALSE",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__keep", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "cannot be negated in SQL",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := &plugin.GenerateRequest{
				Catalog: cat,
				Queries: []*plugin.Query{tc.query},
			}
			_, err := dyn.Generate(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestGenerateSkipsStaticQueries(t *testing.T) {
	req := &plugin.GenerateRequest{
		Catalog: &plugin.Catalog{
			DefaultSchema: "public",
			Schemas: []*plugin.Schema{{
				Name: "public",
				Tables: []*plugin.Table{{
					Rel: &plugin.Identifier{Schema: "public", Name: "items"},
					Columns: []*plugin.Column{
						{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
					},
				}},
			}},
		},
		Queries: []*plugin.Query{
			{
				Name: "GetItem",
				Cmd:  ":one",
				Text: "SELECT id FROM items WHERE id = $1",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "id", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}},
				}},
			},
			{
				// Non-boolean-position __ param must be ignored (treated as static).
				Name: "GetItemByNonBoolDunder",
				Cmd:  ":one",
				Text: "SELECT id FROM items WHERE id = $1",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__id", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}},
				}},
			},
			{
				// Static query with sqlc.slice must still be skipped cleanly.
				Name: "StaticSliceQuery",
				Cmd:  ":many",
				Text: "SELECT id FROM items WHERE id IN (/*SLICE:ids*/?)",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "ids", IsSqlcSlice: true, Type: &plugin.Identifier{Name: "text"}},
				}},
			},
		},
	}
	resp, err := dyn.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resp.Files) != 0 {
		t.Fatalf("expected 0 generated files for static queries, got %d", len(resp.Files))
	}
}

func TestJSONRoundTripOptions(t *testing.T) {
	var spec dyn.GoTypeSpec
	if err := json.Unmarshal([]byte(`"*[]github.com/foo/bar.Baz"`), &spec); err != nil {
		t.Fatal(err)
	}
	if !spec.Pointer || !spec.Slice || spec.ImportPath != "github.com/foo/bar" || spec.Package != "bar" || spec.TypeName != "Baz" {
		t.Fatalf("unexpected GoTypeSpec: %+v", spec)
	}

	var v5spec dyn.GoTypeSpec
	if err := json.Unmarshal([]byte(`"github.com/gofrs/uuid/v5.UUID"`), &v5spec); err != nil {
		t.Fatal(err)
	}
	if v5spec.ImportPath != "github.com/gofrs/uuid/v5" || v5spec.Package != "uuid" || v5spec.TypeName != "UUID" {
		t.Fatalf("unexpected versioned GoTypeSpec: %+v", v5spec)
	}
}

func TestTrailingCommentOrderInsertPosition(t *testing.T) {
	cat := &plugin.Catalog{
		DefaultSchema: "public",
		Schemas: []*plugin.Schema{{
			Name: "public",
			Tables: []*plugin.Table{{
				Rel: &plugin.Identifier{Schema: "public", Name: "items"},
				Columns: []*plugin.Column{
					{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				},
			}},
		}},
	}
	q := &plugin.Query{
		Name:     "ListItemsComment",
		Cmd:      ":many",
		Text:     "SELECT id FROM items WHERE $1 -- trailing comment without newline",
		Comments: []string{" dynamic: order"},
		Columns:  []*plugin.Column{{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}}},
		Params: []*plugin.Parameter{{
			Number: 1,
			Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}},
		}},
	}
	opts, err := dyn.ParseOptions(&plugin.GenerateRequest{Catalog: cat})
	if err != nil {
		t.Fatal(err)
	}
	idx := dyn.BuildCatalogIndex(&plugin.GenerateRequest{Catalog: cat}, opts)
	aq, err := dyn.AnalyzeQuery(q, idx, opts)
	if err != nil {
		t.Fatalf("AnalyzeQuery failed: %v", err)
	}
	// The SegOrder must appear BEFORE the trailing `-- comment` text segment.
	ordSegIdx, cmtSegIdx := -1, -1
	for i, seg := range aq.Segments {
		if seg.Kind == dyn.SegOrder {
			ordSegIdx = i
		}
		if seg.Kind == dyn.SegText && strings.Contains(seg.Text, "-- trailing comment") {
			cmtSegIdx = i
		}
	}
	if ordSegIdx == -1 || cmtSegIdx == -1 || ordSegIdx > cmtSegIdx {
		t.Fatalf("expected SegOrder (%d) before trailing comment SegText (%d), segments=%+v", ordSegIdx, cmtSegIdx, aq.Segments)
	}
}

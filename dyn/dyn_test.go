package dyn_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
	// Plugin overrides should take precedence while preserving global overrides.
	if len(opts.Overrides) != 2 || opts.Overrides[0].Column != "users.meta" || opts.Overrides[1].DBType != "uuid" {
		t.Fatalf("expected merged overrides (plugin first, global second), got: %+v", opts.Overrides)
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
		"dur":        {"sql.NullInt64", "int64", dyn.KindInt, true},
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
			if ti.FieldGoType != "interface{}" || ti.Kind != dyn.KindOther {
				t.Errorf("pgx/v5 timetz: got %+v, want interface{} (KindOther)", ti)
			}
		}
	}

	// Test override edge cases: *[]T vs []*T, integer normalization, custom named array override (e.g. entity.Parent).
	optsOv, err := dyn.ParseOptions(&plugin.GenerateRequest{
		Catalog: cat,
		PluginOptions: []byte(`{
			"overrides": [
				{"db_type":"integer","nullable":false,"go_type":"int"},
				{"column":"widgets.parent","nullable":false,"go_type":"*[]string"},
				{"column":"widgets.matrix","nullable":false,"go_type":"[]*string"},
				{"column":"widgets.tags","nullable":false,"go_type":"github.com/calipy/app/entity.Parent"}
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
	parentCol := &plugin.Column{Name: "parent", NotNull: true, IsArray: true, ArrayDims: 1, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "text"}}
	if ti := idxOv.ResolveColumnType(parentCol, optsOv); ti.FieldGoType != "*[]string" || ti.ElemGoType != "string" || ti.Kind != dyn.KindArray || !ti.NeedsPQArray {
		t.Errorf("parent *[]string override: got %+v, want FieldGoType=*[]string ElemGoType=string KindArray NeedsPQArray=true", ti)
	}
	tagsCol := &plugin.Column{Name: "tags", NotNull: true, IsArray: true, ArrayDims: 1, Table: &plugin.Identifier{Name: "widgets"}, Type: &plugin.Identifier{Name: "text"}}
	if ti := idxOv.ResolveColumnType(tagsCol, optsOv); ti.FieldGoType != "entity.Parent" || ti.BaseGoType != "entity.Parent" || ti.ElemGoType != "string" || ti.Kind != dyn.KindArray || ti.NeedsPQArray {
		t.Errorf("tags entity.Parent override: got %+v, want FieldGoType=entity.Parent ElemGoType=string KindArray NeedsPQArray=false", ti)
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

// TestEndToEndSqlcGenerate builds the real sqlc-gen-dyn binary, runs real `sqlc generate`
// alongside built-in `gen.go` in the same Go package, and compiles + runs a Go test suite
// exercising every generated dynamic API across database/sql, pgx/v5, and pgx/v5 with all flags.
func TestEndToEndSqlcGenerate(t *testing.T) {
	sqlcBin, err := exec.LookPath("sqlc")
	if err != nil {
		home, _ := os.UserHomeDir()
		candidate := filepath.Join(home, "go", "bin", "sqlc")
		if _, statErr := os.Stat(candidate); statErr == nil {
			sqlcBin = candidate
		} else {
			t.Skip("sqlc binary not found on PATH or ~/go/bin")
		}
	}

	tmpDir := t.TempDir()

	// Build our companion plugin binary.
	pluginBin := filepath.Join(tmpDir, "sqlc-gen-dyn")
	buildCmd := exec.Command("go", "build", "-o", pluginBin, "../cmd/sqlc-gen-dyn")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build sqlc-gen-dyn failed: %v\n%s", err, out)
	}

	t.Run("stdlib_database_sql", func(t *testing.T) {
		runE2ECase(t, sqlcBin, pluginBin, "database/sql", false, false)
	})
	t.Run("pgx_v5", func(t *testing.T) {
		runE2ECase(t, sqlcBin, pluginBin, "pgx/v5", true, false)
	})
	t.Run("pgx_v5_all_flags", func(t *testing.T) {
		runE2ECase(t, sqlcBin, pluginBin, "pgx/v5", true, true)
	})
}

func runE2ECase(t *testing.T, sqlcBin, pluginBin, sqlPackage string, isPGX, allFlags bool) {
	t.Helper()
	projDir := t.TempDir()

	schemaSQL := `
CREATE TYPE account_status AS ENUM ('active', 'suspended');

CREATE TABLE accounts (
	id TEXT PRIMARY KEY,
	parent TEXT[] NOT NULL DEFAULT '{}',
	org_name TEXT NOT NULL,
	email TEXT NOT NULL,
	status account_status NOT NULL DEFAULT 'active',
	address JSONB,
	legacy_meta JSON,
	entitlements INTEGER NOT NULL DEFAULT 0,
	last_verify_time TIMESTAMPTZ,
	audit_times TIMESTAMPTZ[] NOT NULL DEFAULT '{}',
	update_time TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE credentials (
	id TEXT PRIMARY KEY,
	parent TEXT[] NOT NULL DEFAULT '{}',
	account_id TEXT NOT NULL REFERENCES accounts(id),
	recipient_name TEXT NOT NULL,
	recipient_email TEXT NOT NULL,
	published BOOLEAN NOT NULL DEFAULT false,
	void BOOLEAN NOT NULL DEFAULT false,
	view_count BIGINT NOT NULL DEFAULT 0,
	publish_time TIMESTAMPTZ,
	expire_time TIMESTAMPTZ,
	attributes JSONB NOT NULL DEFAULT '{}'::jsonb,
	successor TEXT NOT NULL DEFAULT ''
);
`

	staticQueriesSQL := `
-- name: GetAccountStatic :one
SELECT * FROM accounts WHERE id = $1;
`

	dynQueriesSQL := `
-- name: ListAccountsFull :many
-- dynamic: select, order
SELECT id, parent, org_name, email, status, address, legacy_meta, entitlements, last_verify_time, audit_times, update_time
FROM accounts
WHERE sqlc.arg('__filter') -- trailing comment
;

-- name: ListCredentials :many
-- dynamic: select, order
SELECT c.id, c.parent, c.recipient_name, c.recipient_email, c.published, c.void,
       c.view_count, c.publish_time, c.expire_time, c.attributes
FROM credentials c
WHERE c.published = sqlc.arg('published')
  AND sqlc.arg('__filter')::bool
ORDER BY c.publish_time DESC, c.id ASC
LIMIT sqlc.arg('limit');

-- name: ListCredentialsWithAccount :many
-- dynamic: select, order
SELECT c.id, c.recipient_email, a.org_name AS account_org_name, a.status
FROM credentials c
JOIN accounts a ON a.id = c.account_id
WHERE sqlc.arg('__filter')
LIMIT sqlc.arg('limit');

-- name: GetCredentialOne :one
-- dynamic: select
SELECT id, recipient_email, parent, expire_time
FROM credentials
WHERE sqlc.arg('__filter')
LIMIT 1;

-- name: ListRecipientStats :many
-- dynamic: select, order
WITH base AS (
  SELECT id, recipient_email, recipient_name, parent, published, void, publish_time
  FROM credentials
  WHERE sqlc.arg('__creds')
)
SELECT recipient_email,
       count(*) AS credential_count,
       max(publish_time) AS latest_publish
FROM base
GROUP BY recipient_email
HAVING sqlc.arg('__agg')
ORDER BY recipient_email ASC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: ListAccountsCustomPrefix :many
-- dynamic: select, filter_prefix=_f_
SELECT id, org_name, email, status, address, entitlements, last_verify_time
FROM accounts
WHERE sqlc.arg('_f_filter');

-- name: UpdateAccount :one
-- dynamic: update, select
UPDATE accounts
SET update_time = now(), org_name = org_name, email = email,
    entitlements = entitlements, last_verify_time = last_verify_time, address = address
WHERE id = sqlc.arg('id') AND sqlc.arg('__filter')
RETURNING id, org_name, email, entitlements, last_verify_time;

-- name: UpdateAccountAllOverridable :execrows
-- dynamic: update(*)
UPDATE accounts
SET update_time = sqlc.arg('update_time'), parent = ARRAY['default', 'root']
WHERE id = sqlc.arg('id');

-- name: UpdateCredentialAll :execrows
-- dynamic: update(*)
UPDATE credentials
SET id = id
WHERE id = sqlc.arg('id');

-- name: DeleteCredentials :execrows
DELETE FROM credentials
WHERE sqlc.arg('__filter');
`

	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	pkgName := "db"
	if allFlags {
		// Also verify generating into `package sqlc` works cleanly alongside `import "github.com/srikrsna/sqlc"`.
		pkgName = "sqlc"
	}

	goModContent := "module example.com/e2etest\n\ngo 1.24\n\nrequire (\n\tgithub.com/srikrsna/sqlc v0.0.0\n"
	if isPGX {
		goModContent += "\tgithub.com/jackc/pgx/v5 v5.9.2\n"
	} else {
		goModContent += "\tgithub.com/lib/pq v1.12.3\n\tgithub.com/sqlc-dev/pqtype v0.3.0\n"
	}
	goModContent += ")\n\nreplace github.com/srikrsna/sqlc => " + repoRoot + "\n"

	extraFlagsYAML := ""
	if allFlags {
		extraFlagsYAML = "        emit_pointers_for_null_types: true\n        emit_params_struct_pointers: true\n        emit_result_struct_pointers: true\n        emit_methods_with_db_argument: true\n        emit_empty_slices: true\n"
	}
	extraPluginYAML := ""
	if allFlags {
		extraPluginYAML = "          emit_pointers_for_null_types: true\n          emit_params_struct_pointers: true\n          emit_result_struct_pointers: true\n          emit_methods_with_db_argument: true\n          emit_empty_slices: true\n          wrap_errors: true\n"
	}

	sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n  - engine: postgresql\n    schema: schema.sql\n    queries: static\n    gen:\n      go:\n        package: " + pkgName + "\n        out: db\n        sql_package: " + sqlPackage + "\n" + extraFlagsYAML
	if !isPGX {
		sqlcYAML += "        emit_prepared_queries: true\n"
	}
	sqlcYAML += "  - engine: postgresql\n    schema: schema.sql\n    queries: dynamic\n    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: " + pkgName + "\n          sql_package: " + sqlPackage + "\n" + extraPluginYAML

	if err := os.MkdirAll(filepath.Join(projDir, "static"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(projDir, "dynamic"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "go.mod"), []byte(goModContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "schema.sql"), []byte(schemaSQL), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "static", "queries.sql"), []byte(staticQueriesSQL), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "dynamic", "queries.sql"), []byte(dynQueriesSQL), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "sqlc.yaml"), []byte(sqlcYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	// Run real sqlc generate!
	genCmd := exec.Command(sqlcBin, "generate")
	genCmd.Dir = projDir
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlc generate failed: %v\n%s", err, out)
	}

	// Verify generated files exist (and no dyn_helpers.sql.go is emitted).
	for _, fn := range []string{"db/db.go", "db/models.go", "db/queries.sql.go", "db/queries_dyn.sql.go"} {
		if _, err := os.Stat(filepath.Join(projDir, fn)); err != nil {
			t.Fatalf("expected generated file %s: %v", fn, err)
		}
	}
	if _, err := os.Stat(filepath.Join(projDir, "db/dyn_helpers.sql.go")); !os.IsNotExist(err) {
		t.Fatalf("did not expect db/dyn_helpers.sql.go to be generated")
	}

	// Write a Go test inside the generated package that exercises generated SQL AND runs methods against a fake DBTX.
	testCode := generatedPackageTestCode(pkgName, isPGX, allFlags)
	if err := os.WriteFile(filepath.Join(projDir, "db", "dyn_generated_test.go"), []byte(testCode), 0o644); err != nil {
		t.Fatal(err)
	}

	// Tidy & run go test on the generated package!
	tidyCmd := exec.Command("go", "mod", "tidy")
	tidyCmd.Dir = projDir
	if out, err := tidyCmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy failed: %v\n%s", err, out)
	}

	testCmd := exec.Command("go", "test", "-v", "./...")
	testCmd.Dir = projDir
	if out, err := testCmd.CombinedOutput(); err != nil {
		genSrc, _ := os.ReadFile(filepath.Join(projDir, "db", "queries_dyn.sql.go"))
		t.Fatalf("go test on generated package failed: %v\n%s\n--- queries_dyn.sql.go ---\n%s", err, out, genSrc)
	}
}

func generatedPackageTestCode(pkgName string, isPGX, allFlags bool) string {
	var rawJSONExpr, extraImports, runtimeExecTest string
	if isPGX {
		rawJSONExpr = `[]byte("{\"k\":\"v\"}")`
		extraImports = "\t\"github.com/jackc/pgx/v5\"\n\t\"github.com/jackc/pgx/v5/pgconn\"\n\t\"github.com/jackc/pgx/v5/pgtype\"\n\t\"github.com/srikrsna/sqlc\"\n"
	} else {
		rawJSONExpr = `json.RawMessage("{\"k\":\"v\"}")`
		extraImports = "\t\"database/sql\"\n\t\"encoding/json\"\n\n\t\"github.com/srikrsna/sqlc\"\n"
	}

	if allFlags {
		// pgx/v5 with emit_methods_with_db_argument + emit_params_struct_pointers + wrap_errors
		runtimeExecTest = `
type fakePGXRow struct{ vals []any }
func (r fakePGXRow) Scan(dest ...any) error {
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = r.vals[i].(string)
		case *[]string:
			*d = r.vals[i].([]string)
		}
	}
	return nil
}

type fakePGXRows struct {
	pgx.Rows
	data [][]any
	idx  int
}
func (r *fakePGXRows) Close() {}
func (r *fakePGXRows) Err() error { return nil }
func (r *fakePGXRows) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}
func (r *fakePGXRows) Scan(dest ...any) error {
	row := r.data[r.idx-1]
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = row[i].(string)
		case *[]string:
			*d = row[i].([]string)
		}
	}
	return nil
}

type fakePGXDB struct {
	lastSQL  string
	lastArgs []any
	execErr  error
	rows     [][]any
}
func (f *fakePGXDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.lastSQL, f.lastArgs = sql, args
	if f.execErr != nil {
		return pgconn.CommandTag{}, f.execErr
	}
	return pgconn.NewCommandTag("DELETE 3"), nil
}
func (f *fakePGXDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.lastSQL, f.lastArgs = sql, args
	return &fakePGXRows{data: f.rows}, nil
}
func (f *fakePGXDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	f.lastSQL, f.lastArgs = sql, args
	return fakePGXRow{vals: f.rows[0]}
}

func TestRuntimeExecutionAndAllFlags(t *testing.T) {
	q := New()
	db := &fakePGXDB{rows: [][]any{{"c1", "alice@example.com"}}}

	// Nil params pointer must NOT panic and must fail closed to FALSE.
	n, err := q.DeleteCredentials(context.Background(), db, nil)
	if err != nil || n != 3 || !strings.Contains(db.lastSQL, "WHERE FALSE") {
		t.Fatalf("nil params DeleteCredentials: n=%d err=%v sql=%s", n, err, db.lastSQL)
	}

	// WrapErrors wraps Exec error.
	db.execErr = errors.New("boom")
	if _, err := q.DeleteCredentials(context.Background(), db, nil); err == nil || !strings.Contains(err.Error(), "query DeleteCredentials:") {
		t.Fatalf("expected wrapped error, got %v", err)
	}
	db.execErr = nil

	// Runtime :many partial select + scan into []*ListCredentialsRow.
	f := ListCredentialsFields
	rows, err := q.ListCredentials(context.Background(), db, &ListCredentialsParams{
		Published: true,
		Limit:     5,
		Select:    []ListCredentialsColumn{f.ID, f.RecipientEmail},
		Filter:    f.True(),
	})
	if err != nil || len(rows) != 1 || rows[0].ID != "c1" || rows[0].RecipientEmail != "alice@example.com" {
		t.Fatalf("unexpected ListCredentials result: rows=%#v err=%v", rows, err)
	}

	// Runtime single-col generic helper (:many and :one).
	db.rows = [][]any{{"alice@example.com"}}
	emails, err := ListCredentialsCol(context.Background(), q, db, &ListCredentialsParams{Published: true, Limit: 5, Filter: f.True()}, f.RecipientEmail)
	if err != nil || len(emails) != 1 || emails[0] != "alice@example.com" {
		t.Fatalf("unexpected ListCredentialsCol result: %#v err=%v", emails, err)
	}
	db.rows = [][]any{{[]string{"p1", "p2"}}}
	parent, err := GetCredentialOneCol(context.Background(), q, db, &GetCredentialOneParams{Filter: GetCredentialOneFields.True()}, GetCredentialOneFields.Parent)
	if err != nil || len(parent) != 2 || parent[0] != "p1" {
		t.Fatalf("unexpected GetCredentialOneCol result: %#v err=%v", parent, err)
	}
}
`
	} else if isPGX {
		runtimeExecTest = `
type fakePGXRow struct{ vals []any }
func (r fakePGXRow) Scan(dest ...any) error {
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = r.vals[i].(string)
		case *[]string:
			*d = r.vals[i].([]string)
		}
	}
	return nil
}
type fakePGXRows struct {
	pgx.Rows
	data [][]any
	idx  int
}
func (r *fakePGXRows) Close() {}
func (r *fakePGXRows) Err() error { return nil }
func (r *fakePGXRows) Next() bool {
	if r.idx >= len(r.data) {
		return false
	}
	r.idx++
	return true
}
func (r *fakePGXRows) Scan(dest ...any) error {
	row := r.data[r.idx-1]
	for i := range dest {
		switch d := dest[i].(type) {
		case *string:
			*d = row[i].(string)
		case *[]string:
			*d = row[i].([]string)
		}
	}
	return nil
}
type fakePGXDB struct {
	lastSQL  string
	lastArgs []any
	rows     [][]any
}
func (f *fakePGXDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	f.lastSQL, f.lastArgs = sql, args
	return pgconn.NewCommandTag("DELETE 2"), nil
}
func (f *fakePGXDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.lastSQL, f.lastArgs = sql, args
	return &fakePGXRows{data: f.rows}, nil
}
func (f *fakePGXDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	f.lastSQL, f.lastArgs = sql, args
	return fakePGXRow{vals: f.rows[0]}
}

func TestRuntimeExecution(t *testing.T) {
	db := &fakePGXDB{rows: [][]any{{"c1", "bob@example.com"}}}
	q := New(db)
	f := ListCredentialsFields
	rows, err := q.ListCredentials(context.Background(), ListCredentialsParams{
		Published: true,
		Limit:     5,
		Select:    []ListCredentialsColumn{f.ID, f.RecipientEmail},
		Filter:    f.True(),
	})
	if err != nil || len(rows) != 1 || rows[0].ID != "c1" || rows[0].RecipientEmail != "bob@example.com" {
		t.Fatalf("unexpected ListCredentials: %#v err=%v", rows, err)
	}
	// Verify ListAccountsFull reuses Account model struct (including []pgtype.Timestamptz).
	var _ func(context.Context, ListAccountsFullParams) ([]Account, error) = q.ListAccountsFull
	var _ []pgtype.Timestamptz = Account{}.AuditTimes
}
`
	} else {
		runtimeExecTest = `
type fakeResult int64
func (f fakeResult) LastInsertId() (int64, error) { return 0, nil }
func (f fakeResult) RowsAffected() (int64, error) { return int64(f), nil }

type fakeStdDB struct {
	lastSQL  string
	lastArgs []any
}
func (f *fakeStdDB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	f.lastSQL, f.lastArgs = query, args
	return fakeResult(4), nil
}
func (f *fakeStdDB) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) { return nil, nil }
func (f *fakeStdDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) { return nil, nil }
func (f *fakeStdDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row { return nil }

func TestRuntimeExecution(t *testing.T) {
	db := &fakeStdDB{}
	q := New(db)
	n, err := q.DeleteCredentials(context.Background(), DeleteCredentialsParams{})
	if err != nil || n != 4 || !strings.Contains(db.lastSQL, "WHERE FALSE") {
		t.Fatalf("unexpected DeleteCredentials: n=%d err=%v sql=%s", n, err, db.lastSQL)
	}
	// Verify ListAccountsFull reuses Account model struct.
	var _ func(context.Context, ListAccountsFullParams) ([]Account, error) = q.ListAccountsFull
}
`
	}

	var colChecks string
	if !allFlags {
		colChecks = `
	// 9. Compile-time verification of generic single-column helpers (type inference check!).
	var _ func(context.Context, *Queries, ListCredentialsParams) ([]string, error) = func(ctx context.Context, q *Queries, p ListCredentialsParams) ([]string, error) {
		return ListCredentialsCol(ctx, q, p, ListCredentialsFields.RecipientEmail)
	}
	var _ func(context.Context, *Queries, GetCredentialOneParams) ([]string, error) = func(ctx context.Context, q *Queries, p GetCredentialOneParams) ([]string, error) {
		return GetCredentialOneCol(ctx, q, p, GetCredentialOneFields.Parent)
	}
`
	}

	var updateTimeVal string
	if isPGX {
		updateTimeVal = `pgtype.Timestamptz{Time: now, Valid: true}`
	} else {
		updateTimeVal = `now`
	}

	return `package ` + pkgName + `

import (
	"context"
` + extraImports + `	"errors"
	"strings"
	"testing"
	"time"
)

func TestGeneratedDynamicSQL(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// 1. Fail-closed default: empty Filter emits FALSE, and static params are compacted ($1, $2).
	{
		qStr, args, selCols, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     25,
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(selCols) != 0 {
			t.Fatalf("expected empty selCols, got %v", selCols)
		}
		if !strings.Contains(qStr, "c.published = $1") || !strings.Contains(qStr, "AND FALSE") || !strings.Contains(qStr, "LIMIT $2") {
			t.Fatalf("unexpected fail-closed SQL:\n%s", qStr)
		}
		if !strings.Contains(qStr, "ORDER BY c.publish_time DESC, c.id ASC") {
			t.Fatalf("expected fallback ORDER BY in SQL:\n%s", qStr)
		}
		if len(args) != 2 || args[0] != true || args[1] != int32(25) {
			t.Fatalf("unexpected args: %#v", args)
		}
	}

	// 2. Full dynamic SELECT + complex Filter + custom OrderBy + LIKE escaping + array + JSONB + nullable.
	{
		f := ListCredentialsFields
		qStr, args, selCols, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     10,
			Select:    []ListCredentialsColumn{f.ID, f.RecipientEmail, f.Parent},
			Filter: f.And(
				f.Parent.Contains("acc_123"),
				f.Or(
					f.RecipientEmail.ContainsFold("100%_test\\x"),
					f.RecipientName.HasPrefix("Al"),
				),
				f.Or(
					f.ExpireTime.IsNull(),
					f.ExpireTime.Gte(now),
				),
				f.Not(f.Void.Eq(true)),
				f.ViewCount.In(1, 2, 3),
				f.Attributes.HasKey("badge"),
				f.Attributes.PathNotNull("a", "b"),
				f.Attributes.ContainsString("v"),
			),
			OrderBy: []ListCredentialsOrder{
				f.ViewCount.DescNullsLast(),
				f.ID.Asc(),
			},
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if len(selCols) != 3 {
			t.Fatalf("expected 3 selCols, got %d", len(selCols))
		}
		if !strings.HasPrefix(strings.TrimSpace(qStr), "SELECT c.id, c.recipient_email, c.parent\nFROM credentials c") {
			t.Fatalf("unexpected dynamic SELECT SQL:\n%s", qStr)
		}
		if !strings.Contains(qStr, "ORDER BY c.view_count DESC NULLS LAST, c.id ASC") {
			t.Fatalf("expected overridden ORDER BY in SQL:\n%s", qStr)
		}
		if strings.Contains(qStr, "ORDER BY c.publish_time DESC") {
			t.Fatalf("fallback ORDER BY should have been replaced:\n%s", qStr)
		}
		if !strings.Contains(qStr, "c.parent @> ARRAY[$3]::text[]") {
			t.Fatalf("expected array contains predicate:\n%s", qStr)
		}
		if !strings.Contains(qStr, "ILIKE $4 ESCAPE '\\'") {
			t.Fatalf("expected escaped ILIKE predicate:\n%s", qStr)
		}
		if args[3] != "%100\\%\\_test\\\\x%" {
			t.Fatalf("expected escaped LIKE arg, got %#v", args[3])
		}
	}

	// 2b. Plain json column (json_extract_path_text) + trailing comment ORDER BY placement + non-nil empty array Eq([]string{}).
	{
		f := ListAccountsFullFields
		qStr, args, _, err := buildListAccountsFullSQL(ListAccountsFullParams{
			Filter: f.And(
				f.LegacyMeta.PathEq("v1", "schema"),
				f.Parent.Eq([]string{}),
			),
			OrderBy: []ListAccountsFullOrder{f.ID.Asc()},
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "json_extract_path_text(legacy_meta, $1) = $2") {
			t.Fatalf("expected json_extract_path_text for plain json column:\n%s", qStr)
		}
		// Verify ORDER BY is emitted cleanly and not swallowed by any trailing comment.
		if !strings.Contains(qStr, "ORDER BY id ASC") {
			t.Fatalf("expected ORDER BY id ASC:\n%s", qStr)
		}
		if cmtIdx := strings.Index(qStr, "-- trailing comment"); cmtIdx != -1 {
			ordIdx := strings.Index(qStr, "ORDER BY id ASC")
			if ordIdx > cmtIdx {
				t.Fatalf("ORDER BY must precede trailing comment:\n%s", qStr)
			}
		}
		if len(args) != 3 {
			t.Fatalf("expected 3 args, got %d: %#v", len(args), args)
		}
		// Ensure empty non-nil slice was NOT turned into nil (which encodes as SQL NULL).
		if s, ok := args[2].([]string); ok && s == nil {
			t.Fatalf("expected non-nil empty []string arg, got nil")
		}
	}

	// 3. Joined multi-table query: grouped fields f.C / f.A + top-level aliased SELECT col.
	{
		f := ListCredentialsWithAccountFields
		qStr, args, _, err := buildListCredentialsWithAccountSQL(ListCredentialsWithAccountParams{
			Limit:  5,
			Select: []ListCredentialsWithAccountColumn{f.C.ID, f.AccountOrgName, f.A.Status},
			Filter: f.And(
				f.A.Status.Eq(AccountStatusActive),
				f.C.RecipientEmail.EqualFold("USER@EXAMPLE.COM"),
			),
			OrderBy: []ListCredentialsWithAccountOrder{f.A.OrgName.Asc()},
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "SELECT c.id, a.org_name AS account_org_name, a.status") {
			t.Fatalf("unexpected join SELECT:\n%s", qStr)
		}
		if !strings.Contains(qStr, "a.status = $2") || !strings.Contains(qStr, "ORDER BY a.org_name ASC") {
			t.Fatalf("unexpected join filter/order:\n%s", qStr)
		}
		if len(args) != 3 {
			t.Fatalf("expected 3 args, got %d: %#v", len(args), args)
		}
	}

	// 4. Multi-slot CTE + HAVING filters (including max(publish_time) inferred as time.Time).
	{
		cf := ListRecipientStatsCredsFields
		af := ListRecipientStatsAggFields
		sf := ListRecipientStatsFields
		qStr, args, _, err := buildListRecipientStatsSQL(ListRecipientStatsParams{
			Limit:  20,
			Offset: 10,
			Select: []ListRecipientStatsColumn{sf.RecipientEmail, sf.CredentialCount},
			Creds:  cf.And(cf.Parent.Contains("acc_1"), cf.Published.Eq(true)),
			Agg:    af.And(af.CredentialCount.Gte(2), af.LatestPublish.Gte(now)),
			OrderBy: []ListRecipientStatsOrder{
				sf.CredentialCount.Desc(),
			},
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "parent @> ARRAY[$3]::text[]") {
			t.Fatalf("expected CTE filter:\n%s", qStr)
		}
		if !strings.Contains(qStr, "count(*) >= $5") || !strings.Contains(qStr, "max(publish_time) >= $6") {
			t.Fatalf("expected HAVING aggregate filters:\n%s", qStr)
		}
		if len(args) != 6 {
			t.Fatalf("expected 6 args, got %d: %#v", len(args), args)
		}
	}

	// 5. Custom filter_prefix (_f_).
	{
		f := ListAccountsCustomPrefixFields
		qStr, args, _, err := buildListAccountsCustomPrefixSQL(ListAccountsCustomPrefixParams{
			Filter: f.True(),
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "WHERE (TRUE)") || len(args) != 0 {
			t.Fatalf("unexpected custom prefix SQL: %s, args=%v", qStr, args)
		}
	}

	// 6. Dynamic UPDATE: fixed assignment + dynamic Set/Clear/Add/RemoveKey + RETURNING select + ErrEmptyUpdate.
	{
		f := UpdateAccountFields
		if _, _, _, err := buildUpdateAccountSQL(UpdateAccountParams{ID: "acc_1", Filter: f.True()}, nil); !errors.Is(err, sqlcx.ErrEmptyUpdate) {
			t.Fatalf("expected ErrEmptyUpdate, got %v", err)
		}
		qStr, args, _, err := buildUpdateAccountSQL(UpdateAccountParams{
			ID:     "acc_1",
			Filter: f.Email.Neq("blocked@x.com"),
			Select: []UpdateAccountColumn{f.ID, f.OrgName},
			Set: []UpdateAccountSet{
				f.OrgName.Set("Acme"),
				f.Entitlements.Add(5),
				f.LastVerifyTime.Clear(),
				f.Address.RemoveKey("legacy"),
			},
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "SET update_time = now(), org_name = $2, entitlements = entitlements + $3, last_verify_time = NULL, address = address - $4::text") {
			t.Fatalf("unexpected UPDATE SET SQL:\n%s", qStr)
		}
		if !strings.Contains(qStr, "RETURNING id, org_name") {
			t.Fatalf("unexpected RETURNING SQL:\n%s", qStr)
		}
		if len(args) != 5 || args[0] != "acc_1" || args[1] != "Acme" || args[2] != int32(5) || args[3] != "legacy" || args[4] != "blocked@x.com" {
			t.Fatalf("unexpected update args: %#v", args)
		}
	}

	// 6b. Dynamic UPDATE deduplicates repeated SET on same column.
	{
		f := UpdateAccountFields
		qStr, args, _, err := buildUpdateAccountSQL(UpdateAccountParams{
			ID:     "acc_1",
			Filter: f.True(),
			Set: []UpdateAccountSet{
				f.OrgName.Set("First"),
				f.OrgName.Set("Second"),
			},
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "SET update_time = now(), org_name = $2") || strings.Contains(qStr, "First") || len(args) != 2 || args[1] != "Second" {
			t.Fatalf("expected last-write-wins SET dedupe, got SQL=%s args=%#v", qStr, args)
		}
	}

	// 6c. Overriding a fixed SET with a static param must NOT leave an orphaned $N parameter!
	{
		f := UpdateAccountAllOverridableFields
		customTs := now.Add(time.Hour)
		// Not overridden: fixed update_time = $2 is kept, dynamic org_name = $3.
		qStr, args, err := buildUpdateAccountAllOverridableSQL(UpdateAccountAllOverridableParams{
			ID:         "acc_1",
			UpdateTime: ` + updateTimeVal + `,
			Set:        []UpdateAccountAllOverridableSet{f.OrgName.Set("Acme")},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "SET update_time = $2, parent = ARRAY['default', 'root'], org_name = $3") || !strings.Contains(qStr, "WHERE id = $1") || len(args) != 3 {
			t.Fatalf("unexpected non-overridden fixed param SQL=%s args=%#v", qStr, args)
		}

		// Overridden: fixed update_time param is NOT bound at all; SQL uses contiguous $1 and $2!
		qStr2, args2, err := buildUpdateAccountAllOverridableSQL(UpdateAccountAllOverridableParams{
			ID:         "acc_1",
			UpdateTime: ` + updateTimeVal + `,
			Set:        []UpdateAccountAllOverridableSet{f.UpdateTime.Set(customTs)},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr2, "SET parent = ARRAY['default', 'root'], update_time = $2") || !strings.Contains(qStr2, "WHERE id = $1") || len(args2) != 2 {
			t.Fatalf("expected no orphaned param when overriding fixed SET: SQL=%s args=%#v", qStr2, args2)
		}
	}

	// 7. Dynamic update(*) allows setting JSONB/any column.
	{
		f := UpdateCredentialAllFields
		qStr, args, err := buildUpdateCredentialAllSQL(UpdateCredentialAllParams{
			ID: "crd_1",
			Set: []UpdateCredentialAllSet{
				f.Attributes.Set(` + rawJSONExpr + `),
				f.ViewCount.Add(1),
			},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "SET attributes = $2, view_count = view_count + $3") || len(args) != 3 {
			t.Fatalf("unexpected update(*) SQL: %s, args=%v", qStr, args)
		}
	}

	// 8. Dynamic DELETE fails closed (FALSE) when Filter omitted.
	{
		qStr, args, err := buildDeleteCredentialsSQL(DeleteCredentialsParams{})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "WHERE FALSE") || len(args) != 0 {
			t.Fatalf("expected fail-closed DELETE WHERE FALSE, got: %s", qStr)
		}
	}
` + colChecks + `
	// 10. Empty In / NotIn and fail-closed empty Or() inside And().
	{
		f := ListCredentialsFields
		qStr, args, _, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     1,
			Filter:    f.And(f.ID.In(), f.RecipientEmail.NotIn(), f.Or()),
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "(FALSE) AND (TRUE) AND (FALSE)") || len(args) != 2 {
			t.Fatalf("unexpected empty In/NotIn/Or SQL: %s, args=%v", qStr, args)
		}
	}

	// 11. Functions accepting query-specific and cross-query generic filters + nil column guard.
	{
		withEmail := func(base ListCredentialsFilter, email string) ListCredentialsFilter {
			f := ListCredentialsFields
			return f.And(base, f.RecipientEmail.Eq(email))
		}
		combineAnd := func(base ListCredentialsFilter, extra ListCredentialsFilter) ListCredentialsFilter {
			return sqlcx.And(base, extra)
		}
		f := ListCredentialsFields
		flt := combineAnd(withEmail(f.Published.Eq(true), "a@b.com"), sqlcx.Not(f.Void.Eq(true)))
		qStr, args, _, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     1,
			Filter:    flt,
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "c.recipient_email = $4") || !strings.Contains(qStr, "NOT (c.void = $5)") || len(args) != 5 {
			t.Fatalf("unexpected composed filter SQL=%s args=%#v", qStr, args)
		}

		// Nil column in Select must return an error, not panic.
		if _, _, _, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     1,
			Select:    []ListCredentialsColumn{nil},
			Filter:    f.True(),
		}, nil); err == nil {
			t.Fatalf("expected error for nil column in Select")
		}
	}
}

func combineGenericFilter[S any](base sqlcx.Filter[S], extra ...sqlcx.Filter[S]) sqlcx.Filter[S] {
	all := append([]sqlcx.Filter[S]{base}, extra...)
	return sqlcx.And(all...)
}

type orderedPageField[S, T any] interface {
	Eq(T) sqlcx.Filter[S]
	Gt(T) sqlcx.Filter[S]
	Lt(T) sqlcx.Filter[S]
	Bind(T) sqlcx.TupleValue[S]
}

type testPageToken[S any] struct {
	bound sqlcx.TupleValue[S]
	eq    sqlcx.Filter[S]
	after sqlcx.Filter[S]
	desc  bool
}

func newTestPageToken[S, T any](col orderedPageField[S, T], v T) testPageToken[S] {
	return testPageToken[S]{bound: col.Bind(v), eq: col.Eq(v), after: col.Gt(v)}
}

func newTestPageTokenDesc[S, T any](col orderedPageField[S, T], v T) testPageToken[S] {
	return testPageToken[S]{bound: col.Bind(v), eq: col.Eq(v), after: col.Lt(v), desc: true}
}

func testPaginationPredicate[S any](tokens ...testPageToken[S]) sqlcx.Filter[S] {
	if len(tokens) == 0 {
		return sqlcx.True[S]()
	}
	asc, desc := 0, 0
	for _, t := range tokens {
		if t.desc {
			desc++
		} else {
			asc++
		}
	}
	if asc == 0 || desc == 0 {
		vals := make([]sqlcx.TupleValue[S], len(tokens))
		for i, t := range tokens {
			vals[i] = t.bound
		}
		if asc > 0 {
			return sqlcx.TupleGt(vals...)
		}
		return sqlcx.TupleLt(vals...)
	}
	var branches []sqlcx.Filter[S]
	var prev []sqlcx.Filter[S]
	for _, t := range tokens {
		if len(prev) == 0 {
			branches = append(branches, t.after)
		} else {
			branches = append(branches, sqlcx.And(append(append([]sqlcx.Filter[S](nil), prev...), t.after)...))
		}
		prev = append(prev, t.eq)
	}
	return sqlcx.Or(branches...)
}

func TestGenericFilterHelper(t *testing.T) {
	f := ListCredentialsFields
	flt := combineGenericFilter(f.Published.Eq(true), sqlcx.Or(f.Void.Eq(false), f.RecipientEmail.Eq("x@y.com")))
	qStr, args, _, err := buildListCredentialsSQL(ListCredentialsParams{
		Published: true,
		Limit:     1,
		Filter:    flt,
	}, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(qStr, "c.published = $3") || !strings.Contains(qStr, "c.recipient_email = $5") || len(args) != 5 {
		t.Fatalf("unexpected generic filter helper SQL=%s args=%#v", qStr, args)
	}

	// Uniform ASC cursor uses PostgreSQL tuple comparison: (c.view_count, c.id) > ($3, $4).
	qAsc, argsAsc, _, err := buildListCredentialsSQL(ListCredentialsParams{
		Published: true,
		Limit:     10,
		Filter: testPaginationPredicate(
			newTestPageToken(f.ViewCount, int64(42)),
			newTestPageToken(f.ID, "crd_1"),
		),
	}, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(qAsc, "(c.view_count, c.id) > ($3, $4)") || len(argsAsc) != 4 || argsAsc[2] != int64(42) || argsAsc[3] != "crd_1" {
		t.Fatalf("unexpected ASC tuple pagination SQL=%s args=%#v", qAsc, argsAsc)
	}

	// Mixed DESC + ASC cursor uses OR/AND expansion on joined table alias fields too.
	jf := ListCredentialsWithAccountFields
	qMixed, argsMixed, _, err := buildListCredentialsWithAccountSQL(ListCredentialsWithAccountParams{
		Limit: 10,
		Filter: testPaginationPredicate(
			newTestPageTokenDesc(jf.A.OrgName, "Acme"),
			newTestPageToken(jf.C.ID, "crd_9"),
		),
	}, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(qMixed, "(a.org_name < $2) OR ((a.org_name = $3) AND (c.id > $4))") || len(argsMixed) != 4 {
		t.Fatalf("unexpected mixed cursor SQL=%s args=%#v", qMixed, argsMixed)
	}

	// Built-in Paginate with OrderDir, mixed directions, and handle-level PageAsc/PageDesc/Page.
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	qBuiltIn, argsBuiltIn, _, err := buildListCredentialsSQL(ListCredentialsParams{
		Published: true,
		Limit:     10,
		Filter:    f.Paginate(f.ExpireTime.Page(&now, sqlcx.Asc), f.ID.PageAsc("crd_5")),
		OrderBy:   []ListCredentialsOrder{f.ExpireTime.Order(sqlcx.Asc), f.ID.Order(sqlcx.Asc)},
	}, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(qBuiltIn, "(((c.expire_time > $3) OR (c.expire_time IS NULL)) OR ((c.expire_time = $4) AND (c.id > $5)))") ||
		!strings.Contains(qBuiltIn, "ORDER BY c.expire_time ASC, c.id ASC") || len(argsBuiltIn) != 5 {
		t.Fatalf("unexpected built-in Paginate SQL=%s args=%#v", qBuiltIn, argsBuiltIn)
	}

	// Direct f.TupleLt without generic helper.
	qDirect, argsDirect, _, err := buildListCredentialsSQL(ListCredentialsParams{
		Published: true,
		Limit:     10,
		Filter:    f.TupleLt(f.ViewCount.Bind(7), f.ID.Bind("crd_2")),
	}, nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(qDirect, "(c.view_count, c.id) < ($3, $4)") || len(argsDirect) != 4 {
		t.Fatalf("unexpected direct TupleLt SQL=%s args=%#v", qDirect, argsDirect)
	}
}
` + runtimeExecTest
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

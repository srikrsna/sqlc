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
	globalOpts := `{"sql_package":"pgx/v5","emit_pointers_for_null_types":true,"overrides":[{"db_type":"uuid","nullable":false,"go_type":"github.com/google/uuid.UUID"}]}`
	pluginOpts := `{"package":"mydb","method_suffix":"Dynamic","filter_prefix":"_q_","rename":{"org_id":"OrgID"},"overrides":[{"column":"users.meta","nullable":true,"go_type":{"import":"encoding/json","type":"RawMessage","pointer":true}}]}`

	req := &plugin.GenerateRequest{
		GlobalOptions: []byte(globalOpts),
		PluginOptions: []byte(pluginOpts),
	}
	opts, err := dyn.ParseOptions(req)
	if err != nil {
		t.Fatalf("ParseOptions failed: %v", err)
	}
	if opts.Package != "mydb" || opts.SQLPackage != "pgx/v5" || opts.MethodSuffix != "Dynamic" || opts.FilterPrefix != "_q_" {
		t.Fatalf("unexpected opts: %+v", opts)
	}
	if !opts.EmitPointersForNullTypes {
		t.Fatal("expected EmitPointersForNullTypes=true from global options")
	}
	if len(opts.Overrides) != 1 || opts.Overrides[0].GoType.ImportPath != "encoding/json" || !opts.Overrides[0].GoType.Pointer {
		t.Fatalf("unexpected overrides: %+v", opts.Overrides)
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
	if opts2.Package != "sqlc" || opts2.MethodSuffix != "Dyn" || opts2.FilterPrefix != "__" {
		t.Fatalf("unexpected default opts: %+v", opts2)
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
							{Name: "count", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "small_num", NotNull: false, Type: &plugin.Identifier{Name: "int2"}},
							{Name: "mid_num", NotNull: false, Type: &plugin.Identifier{Name: "int4"}},
							{Name: "ratio", NotNull: false, Type: &plugin.Identifier{Name: "float8"}},
							{Name: "f32", NotNull: true, Type: &plugin.Identifier{Name: "float4"}},
							{Name: "price", NotNull: false, Type: &plugin.Identifier{Name: "numeric"}},
							{Name: "active", NotNull: false, Type: &plugin.Identifier{Name: "bool"}},
							{Name: "payload", NotNull: false, Type: &plugin.Identifier{Name: "jsonb"}},
							{Name: "raw_bytes", NotNull: true, Type: &plugin.Identifier{Name: "bytea"}},
							{Name: "created_at", NotNull: true, Type: &plugin.Identifier{Name: "timestamptz"}},
							{Name: "deleted_at", NotNull: false, Type: &plugin.Identifier{Name: "timestamp"}},
							{Name: "due_date", NotNull: false, Type: &plugin.Identifier{Name: "date"}},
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

	wantStd := map[string]struct {
		field string
		base  string
		kind  dyn.ColumnKind
		null  bool
	}{
		"id":         {"string", "string", dyn.KindText, false},
		"parent":     {"[]string", "[]string", dyn.KindArray, false},
		"count":      {"int64", "int64", dyn.KindInt, false},
		"small_num":  {"sql.NullInt16", "int16", dyn.KindInt, true},
		"mid_num":    {"sql.NullInt32", "int32", dyn.KindInt, true},
		"ratio":      {"sql.NullFloat64", "float64", dyn.KindFloat, true},
		"f32":        {"float32", "float32", dyn.KindFloat, false},
		"price":      {"sql.NullString", "string", dyn.KindNumeric, true},
		"active":     {"sql.NullBool", "bool", dyn.KindBool, true},
		"payload":    {"pqtype.NullRawMessage", "json.RawMessage", dyn.KindJSON, true},
		"raw_bytes":  {"[]byte", "[]byte", dyn.KindBytes, false},
		"created_at": {"time.Time", "time.Time", dyn.KindTime, false},
		"deleted_at": {"sql.NullTime", "time.Time", dyn.KindTime, true},
		"due_date":   {"sql.NullTime", "time.Time", dyn.KindTime, true},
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
		if col.Name == "parent" && ti.NeedsPQArray {
			t.Error("pgx/v5 should not set NeedsPQArray")
		}
		if col.Name == "mid_num" && ti.FieldGoType != "*int32" {
			t.Errorf("pgx/v5 pointer null mid_num: got %s, want *int32", ti.FieldGoType)
		}
		if col.Name == "status" && ti.FieldGoType != "*AccountStatus" {
			t.Errorf("pgx/v5 pointer null status: got %s, want *AccountStatus", ti.FieldGoType)
		}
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
// exercising every generated dynamic API (SELECT, WHERE, CTEs, JOINs, ORDER BY, UPDATE, DELETE,
// single-column generic SelectCol, fail-closed FALSE default, parameter renumbering, LIKE escaping,
// arrays, JSONB, enums, custom filter_prefix, and pgx/v5 mode).
func TestEndToEndSqlcGenerate(t *testing.T) {
	sqlcBin, err := exec.LookPath("sqlc")
	if err != nil {
		// Check ~/go/bin/sqlc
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
		runE2ECase(t, sqlcBin, pluginBin, "database/sql", false)
	})
	t.Run("pgx_v5", func(t *testing.T) {
		runE2ECase(t, sqlcBin, pluginBin, "pgx/v5", true)
	})
}

func runE2ECase(t *testing.T, sqlcBin, pluginBin, sqlPackage string, isPGX bool) {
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
	entitlements INTEGER NOT NULL DEFAULT 0,
	last_verify_time TIMESTAMPTZ,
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

	queriesSQL := `
-- name: GetAccountStatic :one
SELECT * FROM accounts WHERE id = $1;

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
  SELECT id, recipient_email, recipient_name, parent, published, void
  FROM credentials
  WHERE sqlc.arg('__creds')
)
SELECT recipient_email,
       count(*) AS credential_count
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

-- name: UpdateCredentialAll :execrows
-- dynamic: update(*)
UPDATE credentials
SET id = id
WHERE id = sqlc.arg('id');

-- name: DeleteCredentials :execrows
DELETE FROM credentials
WHERE sqlc.arg('__filter');
`

	// Read local go.mod to discover cached versions for the temp project.
	goModContent := "module example.com/e2etest\n\ngo 1.24\n\nrequire (\n"
	if isPGX {
		goModContent += "\tgithub.com/jackc/pgx/v5 v5.9.2\n"
	} else {
		goModContent += "\tgithub.com/lib/pq v1.12.3\n\tgithub.com/sqlc-dev/pqtype v0.3.0\n"
	}
	goModContent += ")\n"

	sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n  - engine: postgresql\n    schema: schema.sql\n    queries: queries.sql\n    gen:\n      go:\n        package: db\n        out: db\n        sql_package: " + sqlPackage + "\n"
	if !isPGX {
		sqlcYAML += "        emit_prepared_queries: true\n"
	}
	sqlcYAML += "    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: db\n          sql_package: " + sqlPackage + "\n"

	if err := os.WriteFile(filepath.Join(projDir, "go.mod"), []byte(goModContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "schema.sql"), []byte(schemaSQL), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "queries.sql"), []byte(queriesSQL), 0o644); err != nil {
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

	// Verify generated files exist.
	for _, fn := range []string{"db/db.go", "db/models.go", "db/queries.sql.go", "db/dyn_helpers.sql.go", "db/queries_dyn.sql.go"} {
		if _, err := os.Stat(filepath.Join(projDir, fn)); err != nil {
			t.Fatalf("expected generated file %s: %v", fn, err)
		}
	}

	// Write a real Go test inside the generated `db` package that exercises all generated SQL,
	// parameter renumbering, operators, fail-closed FALSE, partial SELECT, single-col generic helper,
	// CTE multi-slot filters, joined filters, dynamic ORDER BY, dynamic UPDATE & ErrEmptyUpdate, and DELETE!
	testCode := generatedPackageTestCode(isPGX)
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

func generatedPackageTestCode(isPGX bool) string {
	var rawJSONExpr, nullJSONImport string
	if isPGX {
		rawJSONExpr = `[]byte("{\"k\":\"v\"}")`
	} else {
		rawJSONExpr = `json.RawMessage("{\"k\":\"v\"}")`
		nullJSONImport = "\t\"encoding/json\"\n"
	}
	return `package db

import (
	"context"
` + nullJSONImport + `	"errors"
	"strings"
	"testing"
	"time"
)

func TestGeneratedDynamicSQL(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// 1. Fail-closed default: empty Filter emits FALSE, and static params are compacted ($1, $2).
	{
		qStr, args, selCols, err := buildListCredentialsDynSQL(ListCredentialsDynParams{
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
		qStr, args, selCols, err := buildListCredentialsDynSQL(ListCredentialsDynParams{
			Published: true,
			Limit:     10,
			Select:    []ListCredentialsColumn{f.ID.Col(), f.RecipientEmail.Col(), f.Parent.Col()},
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
		// Check escaped LIKE arg
		if args[3] != "%100\\%\\_test\\\\x%" {
			t.Fatalf("expected escaped LIKE arg, got %#v", args[3])
		}
	}

	// 3. Joined multi-table query: grouped fields f.C / f.A + top-level aliased SELECT col.
	{
		f := ListCredentialsWithAccountFields
		qStr, args, _, err := buildListCredentialsWithAccountDynSQL(ListCredentialsWithAccountDynParams{
			Limit:  5,
			Select: []ListCredentialsWithAccountColumn{f.C.ID.Col(), f.AccountOrgName.Col(), f.A.Status.Col()},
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

	// 4. Multi-slot CTE + HAVING filters.
	{
		cf := ListRecipientStatsCredsFields
		af := ListRecipientStatsAggFields
		sf := ListRecipientStatsFields
		qStr, args, _, err := buildListRecipientStatsDynSQL(ListRecipientStatsDynParams{
			Limit:  20,
			Offset: 10,
			Select: []ListRecipientStatsColumn{sf.RecipientEmail.Col(), sf.CredentialCount.Col()},
			Creds:  cf.And(cf.Parent.Contains("acc_1"), cf.Published.Eq(true)),
			Agg:    af.CredentialCount.Gte(2),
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
		if !strings.Contains(qStr, "count(*) >= $5") {
			t.Fatalf("expected HAVING aggregate filter:\n%s", qStr)
		}
		if len(args) != 5 {
			t.Fatalf("expected 5 args, got %d: %#v", len(args), args)
		}
	}

	// 5. Custom filter_prefix (_f_).
	{
		f := ListAccountsCustomPrefixFields
		qStr, args, _, err := buildListAccountsCustomPrefixDynSQL(ListAccountsCustomPrefixDynParams{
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
		if _, _, _, err := buildUpdateAccountDynSQL(UpdateAccountDynParams{ID: "acc_1", Filter: f.True()}, nil); !errors.Is(err, ErrEmptyUpdate) {
			t.Fatalf("expected ErrEmptyUpdate, got %v", err)
		}
		qStr, args, _, err := buildUpdateAccountDynSQL(UpdateAccountDynParams{
			ID:     "acc_1",
			Filter: f.Email.Neq("blocked@x.com"),
			Select: []UpdateAccountColumn{f.ID.Col(), f.OrgName.Col()},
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

	// 6b. Dynamic UPDATE deduplicates repeated SET on same column and overrides fixed SET on same column.
	{
		f := UpdateAccountFields
		qStr, args, _, err := buildUpdateAccountDynSQL(UpdateAccountDynParams{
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

	// 7. Dynamic update(*) allows setting JSONB/any column.
	{
		f := UpdateCredentialAllFields
		qStr, args, err := buildUpdateCredentialAllDynSQL(UpdateCredentialAllDynParams{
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
		qStr, args, err := buildDeleteCredentialsDynSQL(DeleteCredentialsDynParams{})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "WHERE FALSE") || len(args) != 0 {
			t.Fatalf("expected fail-closed DELETE WHERE FALSE, got: %s", qStr)
		}
	}

	// 9. Compile-time verification of generic single-column helpers (type inference check!).
	var _ func(context.Context, *Queries, ListCredentialsDynParams) ([]string, error) = func(ctx context.Context, q *Queries, p ListCredentialsDynParams) ([]string, error) {
		return ListCredentialsCol(ctx, q, p, ListCredentialsFields.RecipientEmail)
	}
	var _ func(context.Context, *Queries, GetCredentialOneDynParams) ([]string, error) = func(ctx context.Context, q *Queries, p GetCredentialOneDynParams) ([]string, error) {
		return GetCredentialOneCol(ctx, q, p, GetCredentialOneFields.Parent)
	}

	// 10. Empty In / NotIn semantics.
	{
		f := ListCredentialsFields
		qStr, args, _, err := buildListCredentialsDynSQL(ListCredentialsDynParams{
			Published: true,
			Limit:     1,
			Filter:    f.And(f.ID.In(), f.RecipientEmail.NotIn()),
		}, nil)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "(FALSE) AND (TRUE)") || len(args) != 2 {
			t.Fatalf("unexpected empty In/NotIn SQL: %s, args=%v", qStr, args)
		}
	}
}
`
}

func TestJSONRoundTripOptions(t *testing.T) {
	var spec dyn.GoTypeSpec
	if err := json.Unmarshal([]byte(`"*[]github.com/foo/bar.Baz"`), &spec); err != nil {
		t.Fatal(err)
	}
	if !spec.Pointer || !spec.Slice || spec.ImportPath != "github.com/foo/bar" || spec.Package != "bar" || spec.TypeName != "Baz" {
		t.Fatalf("unexpected GoTypeSpec: %+v", spec)
	}
}

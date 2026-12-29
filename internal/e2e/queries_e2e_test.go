package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestEndToEndSqlcGenerate compiles and runs real `sqlc generate` with our
// sqlc-gen-dyn plugin across database/sql (lib/pq + pqtype), pgx/v5, and
// pgx/v5 with all flags enabled, then executes EVERY generated query against
// a real PostgreSQL 16 testcontainer.
func TestEndToEndSqlcGenerate(t *testing.T) {
	t.Run("stdlib_database_sql", func(t *testing.T) {
		runQueriesE2ECase(t, "queries_stdlib", "database/sql", false, false)
	})
	t.Run("pgx_v5", func(t *testing.T) {
		runQueriesE2ECase(t, "queries_pgx", "pgx/v5", true, false)
	})
	t.Run("pgx_v5_all_flags", func(t *testing.T) {
		runQueriesE2ECase(t, "queries_pgx_flags", "pgx/v5", true, true)
	})
}

func runQueriesE2ECase(t *testing.T, dbPrefix, sqlPackage string, isPGX, allFlags bool) {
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

	dsn := createTestDatabase(t, dbPrefix, schemaSQL)

	pkgName := "db"
	if allFlags {
		// Verify generating into `package sqlc` compiles alongside `import sqlcx "github.com/srikrsna/sqlc"`.
		pkgName = "sqlc"
	}

	goModContent := "module example.com/e2etest\n\ngo 1.27.0\n\nrequire (\n\tgithub.com/srikrsna/sqlc v0.0.0\n"
	if isPGX {
		goModContent += "\tgithub.com/jackc/pgx/v5 v5.9.2\n"
	} else {
		goModContent += "\tgithub.com/lib/pq v1.12.3\n\tgithub.com/sqlc-dev/pqtype v0.3.0\n"
	}
	goModContent += ")\n\nreplace github.com/srikrsna/sqlc => " + repoRoot + "\n"

	extraFlagsYAML := ""
	extraPluginYAML := ""
	if allFlags {
		extraFlagsYAML = "        emit_pointers_for_null_types: true\n        emit_params_struct_pointers: true\n        emit_result_struct_pointers: true\n        emit_methods_with_db_argument: true\n        emit_empty_slices: true\n"
		extraPluginYAML = "          emit_pointers_for_null_types: true\n          emit_params_struct_pointers: true\n          emit_result_struct_pointers: true\n          emit_methods_with_db_argument: true\n          emit_empty_slices: true\n          wrap_errors: true\n"
	}

	sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n  - engine: postgresql\n    schema: schema.sql\n    queries: static\n    gen:\n      go:\n        package: " + pkgName + "\n        out: db\n        sql_package: " + sqlPackage + "\n" + extraFlagsYAML
	if !isPGX {
		sqlcYAML += "        emit_prepared_queries: true\n"
	}
	sqlcYAML += "  - engine: postgresql\n    schema: schema.sql\n    queries: dynamic\n    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: " + pkgName + "\n          sql_package: " + sqlPackage + "\n" + extraPluginYAML

	for _, dir := range []string{"static", "dynamic"} {
		if err := os.MkdirAll(filepath.Join(projDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"go.mod":              goModContent,
		"schema.sql":          schemaSQL,
		"static/queries.sql":  staticQueriesSQL,
		"dynamic/queries.sql": dynQueriesSQL,
		"sqlc.yaml":           sqlcYAML,
	} {
		if err := os.WriteFile(filepath.Join(projDir, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	genCmd := exec.Command(sqlcBin, "generate")
	genCmd.Dir = projDir
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Fatalf("sqlc generate failed: %v\n%s", err, out)
	}

	for _, fn := range []string{"db/db.go", "db/models.go", "db/queries.sql.go", "db/queries_dyn.sql.go"} {
		if _, err := os.Stat(filepath.Join(projDir, fn)); err != nil {
			t.Fatalf("expected generated file %s: %v", fn, err)
		}
	}
	if _, err := os.Stat(filepath.Join(projDir, "db/dyn_helpers.sql.go")); !os.IsNotExist(err) {
		t.Fatalf("did not expect db/dyn_helpers.sql.go to be generated")
	}

	testCode := queriesGeneratedTestCode(pkgName, isPGX, allFlags)
	if err := os.WriteFile(filepath.Join(projDir, "db", "dyn_generated_test.go"), []byte(testCode), 0o644); err != nil {
		t.Fatal(err)
	}

	runGeneratedPackageTests(t, projDir, dsn)
}

func queriesGeneratedTestCode(pkgName string, isPGX, allFlags bool) string {
	var rawJSONExpr, extraImports, updateTimeVal, pgRuntimeTests string
	if isPGX {
		rawJSONExpr = `[]byte("{\"k\":\"v\"}")`
		extraImports = "\t\"github.com/jackc/pgx/v5\"\n\t\"github.com/jackc/pgx/v5/pgtype\"\n\tsqlcx \"github.com/srikrsna/sqlc\"\n"
		updateTimeVal = `pgtype.Timestamptz{Time: now, Valid: true}`
	} else {
		rawJSONExpr = `json.RawMessage("{\"k\":\"v\"}")`
		extraImports = "\t\"database/sql\"\n\t\"encoding/json\"\n\n\t_ \"github.com/lib/pq\"\n\tsqlcx \"github.com/srikrsna/sqlc\"\n"
		updateTimeVal = `now`
	}

	if allFlags {
		pgRuntimeTests = `
func openTestConn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func seedData(t *testing.T, conn *pgx.Conn, now time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{` + "`TRUNCATE credentials, accounts CASCADE`" + `, nil},
		{` + "`INSERT INTO accounts (id, parent, org_name, email, status, address, legacy_meta, entitlements, last_verify_time, audit_times) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`" + `,
			[]any{"acc_1", []string{}, "Acme Corp", "ops@acme.com", "active", ` + "`{\"legacy\":\"old\",\"city\":\"NY\"}`" + `, ` + "`{\"schema\":\"v1\"}`" + `, int32(10), now, []time.Time{now}}},
		{` + "`INSERT INTO accounts (id, parent, org_name, email, status, address, legacy_meta, entitlements) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`" + `,
			[]any{"acc_2", []string{"root"}, "Beta Inc", "blocked@x.com", "suspended", ` + "`{}`" + `, ` + "`{\"schema\":\"v2\"}`" + `, int32(1)}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`" + `,
			[]any{"crd_1", []string{"acc_1"}, "acc_1", "Alice", "100%_test\\x@example.com", true, false, int64(2), now, now.Add(time.Hour), ` + "`{\"badge\":\"gold\",\"a\":{\"b\":\"v\"}}`" + `}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`" + `,
			[]any{"crd_2", []string{"acc_1"}, "acc_1", "Bob", "bob@example.com", true, false, int64(10), now.Add(time.Minute), nil, ` + "`{\"badge\":\"silver\"}`" + `}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`" + `,
			[]any{"crd_3", []string{"acc_1"}, "acc_1", "Alice Two", "100%_test\\x@example.com", true, false, int64(3), now.Add(2 * time.Minute), now.Add(2 * time.Hour), ` + "`{}`" + `}},
	} {
		if _, err := conn.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %s: %v", q.sql, err)
		}
	}
}

func TestPostgresExecutionAllFlags(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	conn := openTestConn(t)
	seedData(t, conn, now)
	q := New()

	// 1. Nil params pointer must NOT panic and must fail closed (WHERE FALSE -> 0 rows deleted).
	n, err := q.DeleteCredentials(ctx, conn, nil)
	if err != nil || n != 0 {
		t.Fatalf("nil params DeleteCredentials: n=%d err=%v", n, err)
	}

	// 2. WrapErrors wraps real Postgres/context errors.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := q.DeleteCredentials(canceledCtx, conn, nil); err == nil || !strings.Contains(err.Error(), "query DeleteCredentials:") {
		t.Fatalf("expected wrapped error, got %v", err)
	}

	// 3. EmitEmptySlices: non-matching filter returns non-nil empty slice.
	f := ListCredentialsFields
	empty, err := q.ListCredentials(ctx, conn, &ListCredentialsParams{Published: true, Limit: 10})
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice on fail-closed filter, got %#v err=%v", empty, err)
	}

	// 4. Partial select + rich filter + tuple pagination on real Postgres.
	rows, err := q.ListCredentials(ctx, conn, &ListCredentialsParams{
		Published: true,
		Limit:     5,
		Select:    []ListCredentialsColumn{f.ID, f.RecipientEmail},
		Filter: f.And(
			f.Parent.Contains("acc_1"),
			f.RecipientEmail.ContainsFold("100%_test\\x"),
			f.Attributes.HasKey("badge"),
			f.Attributes.PathNotNull("a", "b"),
		),
	})
	if err != nil || len(rows) != 1 || rows[0].ID != "crd_1" || rows[0].RecipientEmail != "100%_test\\x@example.com" {
		t.Fatalf("unexpected ListCredentials result: %#v err=%v", rows, err)
	}

	// 5. Dynamic UPDATE + fixed SET + Add + Clear + RemoveKey + RETURNING partial select.
	uf := UpdateAccountFields
	upd, err := q.UpdateAccount(ctx, conn, &UpdateAccountParams{
		ID:     "acc_1",
		Filter: uf.Email.Neq("blocked@x.com"),
		Select: []UpdateAccountColumn{uf.ID, uf.OrgName, uf.Entitlements, uf.LastVerifyTime},
		Set: []UpdateAccountSet{
			uf.OrgName.Set("Ignored"),
			uf.OrgName.Set("Acme Updated"),
			uf.Entitlements.Add(5),
			uf.LastVerifyTime.Clear(),
			uf.Address.RemoveKey("legacy"),
		},
	})
	if err != nil || upd.OrgName != "Acme Updated" || upd.Entitlements != 15 || upd.LastVerifyTime.Valid {
		t.Fatalf("unexpected UpdateAccount result: %#v err=%v", upd, err)
	}

	// 6. Real DeleteCredentials deletes exact matching row.
	df := DeleteCredentialsFields
	deleted, err := q.DeleteCredentials(ctx, conn, &DeleteCredentialsParams{Filter: df.ID.Eq("crd_2")})
	if err != nil || deleted != 1 {
		t.Fatalf("expected 1 deleted row, got n=%d err=%v", deleted, err)
	}
}
`
	} else if isPGX {
		pgRuntimeTests = `
func openTestConn(t *testing.T) *pgx.Conn {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

func seedData(t *testing.T, conn *pgx.Conn, now time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{` + "`TRUNCATE credentials, accounts CASCADE`" + `, nil},
		{` + "`INSERT INTO accounts (id, parent, org_name, email, status, address, legacy_meta, entitlements, last_verify_time, audit_times) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`" + `,
			[]any{"acc_1", []string{}, "Acme Corp", "ops@acme.com", "active", ` + "`{\"legacy\":\"old\",\"city\":\"NY\"}`" + `, ` + "`{\"schema\":\"v1\"}`" + `, int32(10), now, []time.Time{now}}},
		{` + "`INSERT INTO accounts (id, parent, org_name, email, status, address, legacy_meta, entitlements) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`" + `,
			[]any{"acc_2", []string{"root"}, "Beta Inc", "blocked@x.com", "suspended", ` + "`{}`" + `, ` + "`{\"schema\":\"v2\"}`" + `, int32(1)}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`" + `,
			[]any{"crd_1", []string{"acc_1"}, "acc_1", "Alice", "100%_test\\x@example.com", true, false, int64(2), now, now.Add(time.Hour), ` + "`{\"badge\":\"gold\",\"a\":{\"b\":\"v\"}}`" + `}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`" + `,
			[]any{"crd_2", []string{"acc_1"}, "acc_1", "Bob", "bob@example.com", true, false, int64(10), now.Add(time.Minute), nil, ` + "`{\"badge\":\"silver\"}`" + `}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`" + `,
			[]any{"crd_3", []string{"acc_1"}, "acc_1", "Alice Two", "100%_test\\x@example.com", true, false, int64(3), now.Add(2 * time.Minute), now.Add(2 * time.Hour), ` + "`{}`" + `}},
	} {
		if _, err := conn.Exec(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %s: %v", q.sql, err)
		}
	}
}

func TestPostgresExecutionPGX(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	conn := openTestConn(t)
	seedData(t, conn, now)
	q := New(conn)

	// Verify ListAccountsFull reuses Account model struct (including []pgtype.Timestamptz).
	var _ func(context.Context, ListAccountsFullParams) ([]Account, error) = q.ListAccountsFull
	var _ []pgtype.Timestamptz = Account{}.AuditTimes

	// 1. Plain json PathEq + non-nil empty []string Eq + trailing comment ORDER BY.
	af := ListAccountsFullFields
	accs, err := q.ListAccountsFull(ctx, ListAccountsFullParams{
		Filter:  af.And(af.LegacyMeta.PathEq("v1", "schema"), af.Parent.Eq([]string{})),
		OrderBy: []ListAccountsFullOrder{af.ID.Asc()},
	})
	if err != nil || len(accs) != 1 || accs[0].ID != "acc_1" || len(accs[0].AuditTimes) != 1 {
		t.Fatalf("unexpected ListAccountsFull: %#v err=%v", accs, err)
	}

	// 2. Partial select + tuple pagination (uniform ASC) + nullable pagination.
	cf := ListCredentialsFields
	rows, err := q.ListCredentials(ctx, ListCredentialsParams{
		Published: true,
		Limit:     10,
		Select:    []ListCredentialsColumn{cf.ID, cf.ViewCount},
		Filter:    cf.Paginate(cf.ViewCount.PageAsc(2), cf.ID.PageAsc("crd_1")),
		OrderBy:   []ListCredentialsOrder{cf.ViewCount.Asc(), cf.ID.Asc()},
	})
	if err != nil || len(rows) != 2 || rows[0].ID != "crd_3" || rows[1].ID != "crd_2" {
		t.Fatalf("unexpected tuple-paginated ListCredentials: %#v err=%v", rows, err)
	}

	// 3. Joined query with aliased select column & enum filter.
	jf := ListCredentialsWithAccountFields
	joined, err := q.ListCredentialsWithAccount(ctx, ListCredentialsWithAccountParams{
		Limit:  5,
		Select: []ListCredentialsWithAccountColumn{jf.C.ID, jf.AccountOrgName, jf.A.Status},
		Filter: jf.And(jf.A.Status.Eq(AccountStatusActive), jf.C.RecipientEmail.EqualFold("BOB@EXAMPLE.COM")),
	})
	if err != nil || len(joined) != 1 || joined[0].ID != "crd_2" || joined[0].AccountOrgName != "Acme Corp" {
		t.Fatalf("unexpected ListCredentialsWithAccount: %#v err=%v", joined, err)
	}

	// 4. Multi-slot CTE + HAVING aggregate filter.
	scf := ListRecipientStatsCredsFields
	saf := ListRecipientStatsAggFields
	sf := ListRecipientStatsFields
	stats, err := q.ListRecipientStats(ctx, ListRecipientStatsParams{
		Limit:   10,
		Offset:  0,
		Select:  []ListRecipientStatsColumn{sf.RecipientEmail, sf.CredentialCount},
		Creds:   scf.And(scf.Parent.Contains("acc_1"), scf.Published.Eq(true)),
		Agg:     saf.And(saf.CredentialCount.Gte(2), saf.LatestPublish.Gte(now)),
		OrderBy: []ListRecipientStatsOrder{sf.CredentialCount.Desc()},
	})
	if err != nil || len(stats) != 1 || stats[0].CredentialCount != 2 {
		t.Fatalf("unexpected ListRecipientStats: %#v err=%v", stats, err)
	}

	// 5. Custom filter_prefix (_f_).
	cpf := ListAccountsCustomPrefixFields
	custom, err := q.ListAccountsCustomPrefix(ctx, ListAccountsCustomPrefixParams{Filter: cpf.ID.Eq("acc_2")})
	if err != nil || len(custom) != 1 || custom[0].ID != "acc_2" {
		t.Fatalf("unexpected ListAccountsCustomPrefix: %#v err=%v", custom, err)
	}

	// 6. Overridable fixed SET (non-overridden + overridden without orphaned $N param).
	of := UpdateAccountAllOverridableFields
	n1, err := q.UpdateAccountAllOverridable(ctx, UpdateAccountAllOverridableParams{
		ID:         "acc_1",
		UpdateTime: pgtype.Timestamptz{Time: now, Valid: true},
		Set:        []UpdateAccountAllOverridableSet{of.OrgName.Set("Acme 2")},
	})
	if err != nil || n1 != 1 {
		t.Fatalf("non-overridden UpdateAccountAllOverridable: n=%d err=%v", n1, err)
	}
	n2, err := q.UpdateAccountAllOverridable(ctx, UpdateAccountAllOverridableParams{
		ID:         "acc_1",
		UpdateTime: pgtype.Timestamptz{Time: now, Valid: true},
		Set:        []UpdateAccountAllOverridableSet{of.UpdateTime.Set(now.Add(time.Hour))},
	})
	if err != nil || n2 != 1 {
		t.Fatalf("overridden UpdateAccountAllOverridable: n=%d err=%v", n2, err)
	}

	// 7. update(*) setting JSONB + Add.
	ucf := UpdateCredentialAllFields
	n3, err := q.UpdateCredentialAll(ctx, UpdateCredentialAllParams{
		ID:  "crd_1",
		Set: []UpdateCredentialAllSet{ucf.Attributes.Set([]byte(` + "`{\"k\":\"v\"}`" + `)), ucf.ViewCount.Add(1)},
	})
	if err != nil || n3 != 1 {
		t.Fatalf("UpdateCredentialAll: n=%d err=%v", n3, err)
	}

	// 8. Static query coexistence + fail-closed DELETE.
	staticAcc, err := q.GetAccountStatic(ctx, "acc_1")
	if err != nil || staticAcc.OrgName != "Acme 2" {
		t.Fatalf("GetAccountStatic: %#v err=%v", staticAcc, err)
	}
	delZero, err := q.DeleteCredentials(ctx, DeleteCredentialsParams{})
	if err != nil || delZero != 0 {
		t.Fatalf("fail-closed DeleteCredentials: n=%d err=%v", delZero, err)
	}
}
`
	} else {
		pgRuntimeTests = `
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedData(t *testing.T, db *sql.DB, now time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{` + "`TRUNCATE credentials, accounts CASCADE`" + `, nil},
		{` + "`INSERT INTO accounts (id, parent, org_name, email, status, address, legacy_meta, entitlements, last_verify_time, audit_times) VALUES ($1, '{}', $2, $3, $4, $5, $6, $7, $8, '{}')`" + `,
			[]any{"acc_1", "Acme Corp", "ops@acme.com", "active", ` + "`{\"legacy\":\"old\",\"city\":\"NY\"}`" + `, ` + "`{\"schema\":\"v1\"}`" + `, int32(10), now}},
		{` + "`INSERT INTO accounts (id, parent, org_name, email, status, address, legacy_meta, entitlements) VALUES ($1, ARRAY['root'], $2, $3, $4, $5, $6, $7)`" + `,
			[]any{"acc_2", "Beta Inc", "blocked@x.com", "suspended", ` + "`{}`" + `, ` + "`{\"schema\":\"v2\"}`" + `, int32(1)}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, ARRAY['acc_1'], $2, $3, $4, $5, $6, $7, $8, $9, $10)`" + `,
			[]any{"crd_1", "acc_1", "Alice", "100%_test\\x@example.com", true, false, int64(2), now, now.Add(time.Hour), ` + "`{\"badge\":\"gold\",\"a\":{\"b\":\"v\"}}`" + `}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, ARRAY['acc_1'], $2, $3, $4, $5, $6, $7, $8, $9, $10)`" + `,
			[]any{"crd_2", "acc_1", "Bob", "bob@example.com", true, false, int64(10), now.Add(time.Minute), nil, ` + "`{\"badge\":\"silver\"}`" + `}},
		{` + "`INSERT INTO credentials (id, parent, account_id, recipient_name, recipient_email, published, void, view_count, publish_time, expire_time, attributes) VALUES ($1, ARRAY['acc_1'], $2, $3, $4, $5, $6, $7, $8, $9, $10)`" + `,
			[]any{"crd_3", "acc_1", "Alice Two", "100%_test\\x@example.com", true, false, int64(3), now.Add(2 * time.Minute), now.Add(2 * time.Hour), ` + "`{}`" + `}},
	} {
		if _, err := db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %s: %v", q.sql, err)
		}
	}
}

func TestPostgresExecutionStdlib(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	db := openTestDB(t)
	seedData(t, db, now)
	q := New(db)

	// Verify ListAccountsFull reuses Account model struct.
	var _ func(context.Context, ListAccountsFullParams) ([]Account, error) = q.ListAccountsFull

	// 1. Plain json PathEq + non-nil empty []string Eq (via pq.Array) + trailing comment ORDER BY.
	af := ListAccountsFullFields
	accs, err := q.ListAccountsFull(ctx, ListAccountsFullParams{
		Filter:  af.And(af.LegacyMeta.PathEq("v1", "schema"), af.Parent.Eq([]string{})),
		OrderBy: []ListAccountsFullOrder{af.ID.Asc()},
	})
	if err != nil || len(accs) != 1 || accs[0].ID != "acc_1" {
		t.Fatalf("unexpected ListAccountsFull: %#v err=%v", accs, err)
	}

	// 2. Partial select with pq.Array column + complex filter + LIKE escaping + tuple pagination.
	cf := ListCredentialsFields
	rows, err := q.ListCredentials(ctx, ListCredentialsParams{
		Published: true,
		Limit:     10,
		Select:    []ListCredentialsColumn{cf.ID, cf.RecipientEmail, cf.Parent},
		Filter: cf.And(
			cf.Parent.Contains("acc_1"),
			cf.RecipientEmail.ContainsFold("100%_test\\x"),
			cf.Attributes.HasKey("badge"),
			cf.Attributes.PathNotNull("a", "b"),
		),
	})
	if err != nil || len(rows) != 1 || rows[0].ID != "crd_1" || len(rows[0].Parent) != 1 || rows[0].Parent[0] != "acc_1" {
		t.Fatalf("unexpected ListCredentials: %#v err=%v", rows, err)
	}

	// 3. :one with dynamic Select scanning pq.Array column.
	gf := GetCredentialOneFields
	one, err := q.GetCredentialOne(ctx, GetCredentialOneParams{
		Select: []GetCredentialOneColumn{gf.ID, gf.Parent},
		Filter: gf.ID.Eq("crd_1"),
	})
	if err != nil || one.ID != "crd_1" || len(one.Parent) != 1 || one.Parent[0] != "acc_1" {
		t.Fatalf("unexpected GetCredentialOne: %#v err=%v", one, err)
	}

	// 4. Multi-slot CTE + HAVING.
	scf := ListRecipientStatsCredsFields
	saf := ListRecipientStatsAggFields
	sf := ListRecipientStatsFields
	stats, err := q.ListRecipientStats(ctx, ListRecipientStatsParams{
		Limit:   10,
		Offset:  0,
		Select:  []ListRecipientStatsColumn{sf.RecipientEmail, sf.CredentialCount},
		Creds:   scf.And(scf.Parent.Contains("acc_1"), scf.Published.Eq(true)),
		Agg:     saf.And(saf.CredentialCount.Gte(2), saf.LatestPublish.Gte(now)),
		OrderBy: []ListRecipientStatsOrder{sf.CredentialCount.Desc()},
	})
	if err != nil || len(stats) != 1 || stats[0].CredentialCount != 2 {
		t.Fatalf("unexpected ListRecipientStats: %#v err=%v", stats, err)
	}

	// 5. Dynamic UPDATE with fixed now() + Set/Add/Clear/RemoveKey + RETURNING partial select.
	uf := UpdateAccountFields
	upd, err := q.UpdateAccount(ctx, UpdateAccountParams{
		ID:     "acc_1",
		Filter: uf.Email.Neq("blocked@x.com"),
		Select: []UpdateAccountColumn{uf.ID, uf.OrgName, uf.Entitlements, uf.LastVerifyTime},
		Set: []UpdateAccountSet{
			uf.OrgName.Set("Acme Updated"),
			uf.Entitlements.Add(5),
			uf.LastVerifyTime.Clear(),
			uf.Address.RemoveKey("legacy"),
		},
	})
	if err != nil || upd.OrgName != "Acme Updated" || upd.Entitlements != 15 || upd.LastVerifyTime.Valid {
		t.Fatalf("unexpected UpdateAccount: %#v err=%v", upd, err)
	}

	// 6. Fail-closed DELETE deletes 0 rows; targeted DELETE deletes 1 row.
	n0, err := q.DeleteCredentials(ctx, DeleteCredentialsParams{})
	if err != nil || n0 != 0 {
		t.Fatalf("fail-closed DeleteCredentials: n=%d err=%v", n0, err)
	}
	df := DeleteCredentialsFields
	n1, err := q.DeleteCredentials(ctx, DeleteCredentialsParams{Filter: df.ID.Eq("crd_2")})
	if err != nil || n1 != 1 {
		t.Fatalf("targeted DeleteCredentials: n=%d err=%v", n1, err)
	}
}
`
	}

	return `package ` + pkgName + `

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

` + extraImports + `)

func TestGeneratedDynamicSQL(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	// 1. Fail-closed default: empty Filter emits FALSE, and static params are compacted ($1, $2).
	{
		qStr, args, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     25,
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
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
		qStr, args, err := buildListCredentialsSQL(ListCredentialsParams{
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
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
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
		qStr, args, err := buildListAccountsFullSQL(ListAccountsFullParams{
			Filter: f.And(
				f.LegacyMeta.PathEq("v1", "schema"),
				f.Parent.Eq([]string{}),
			),
			OrderBy: []ListAccountsFullOrder{f.ID.Asc()},
		})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !strings.Contains(qStr, "json_extract_path_text(legacy_meta, $1) = $2") {
			t.Fatalf("expected json_extract_path_text for plain json column:\n%s", qStr)
		}
		if !strings.Contains(qStr, "ORDER BY id ASC") {
			t.Fatalf("expected ORDER BY id ASC:\n%s", qStr)
		}
		if cmtIdx := strings.Index(qStr, "-- trailing comment"); cmtIdx != -1 {
			ordIdx := strings.Index(qStr, "ORDER BY id ASC")
			if ordIdx > cmtIdx {
				t.Fatalf("ORDER BY must precede trailing comment:\n%s", qStr)
			}
		}
		if ` + func() string {
		if isPGX {
			return "true"
		}
		return "false"
	}() + ` {
			if len(args) != 3 {
				t.Fatalf("expected 3 args, got %d: %#v", len(args), args)
			}
			if s, ok := args[2].([]string); ok && s == nil {
				t.Fatalf("expected non-nil empty []string arg, got nil")
			}
		} else {
			if len(args) != 2 || !strings.Contains(qStr, "parent = '{}'::text[]") {
				t.Fatalf("expected 2 args and empty array literal on stdlib, got sql=%s args=%#v", qStr, args)
			}
		}
	}

	// 3. Overriding a fixed SET with a static param must NOT leave an orphaned $N parameter.
	{
		f := UpdateAccountAllOverridableFields
		customTs := now.Add(time.Hour)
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

	// 4. Empty update returns sqlcx.ErrEmptyUpdate, and nil column in Select returns error.
	{
		uf := UpdateAccountFields
		if _, _, err := buildUpdateAccountSQL(UpdateAccountParams{ID: "acc_1", Filter: uf.True()}); !errors.Is(err, sqlcx.ErrEmptyUpdate) {
			t.Fatalf("expected ErrEmptyUpdate, got %v", err)
		}
		cf := ListCredentialsFields
		if _, _, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     1,
			Select:    []ListCredentialsColumn{nil},
			Filter:    cf.True(),
		}); err == nil {
			t.Fatalf("expected error for nil column in Select")
		}
	}

	// 5. Keyset pagination SQL shapes: uniform ASC/DESC emit tuple comparisons; mixed/nullable emit OR/AND.
	{
		f := ListCredentialsFields
		qAsc, argsAsc, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     10,
			Filter:    f.Paginate(f.ViewCount.PageAsc(42), f.ID.PageAsc("crd_1")),
		})
		if err != nil || !strings.Contains(qAsc, "(c.view_count, c.id) > ($3, $4)") || len(argsAsc) != 4 {
			t.Fatalf("unexpected ASC tuple pagination SQL=%s args=%#v err=%v", qAsc, argsAsc, err)
		}
		qDesc, argsDesc, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     10,
			Filter:    f.Paginate(f.ViewCount.PageDesc(7), f.ID.PageDesc("crd_2")),
		})
		if err != nil || !strings.Contains(qDesc, "(c.view_count, c.id) < ($3, $4)") || len(argsDesc) != 4 {
			t.Fatalf("unexpected DESC tuple pagination SQL=%s args=%#v err=%v", qDesc, argsDesc, err)
		}
		jf := ListCredentialsWithAccountFields
		qMixed, argsMixed, err := buildListCredentialsWithAccountSQL(ListCredentialsWithAccountParams{
			Limit:  10,
			Filter: jf.Paginate(jf.A.OrgName.PageDesc("Acme"), jf.C.ID.PageAsc("crd_9")),
		})
		if err != nil || !strings.Contains(qMixed, "(a.org_name < $2) OR ((a.org_name = $3) AND (c.id > $4))") || len(argsMixed) != 4 {
			t.Fatalf("unexpected mixed cursor SQL=%s args=%#v err=%v", qMixed, argsMixed, err)
		}
		qNull, argsNull, err := buildListCredentialsSQL(ListCredentialsParams{
			Published: true,
			Limit:     10,
			Filter:    f.Paginate(f.ExpireTime.Page(&now, sqlcx.Asc), f.ID.PageAsc("crd_5")),
			OrderBy:   []ListCredentialsOrder{f.ExpireTime.Order(sqlcx.Asc), f.ID.Order(sqlcx.Asc)},
		})
		if err != nil || !strings.Contains(qNull, "(((c.expire_time > $3) OR (c.expire_time IS NULL)) OR ((c.expire_time = $4) AND (c.id > $5)))") || len(argsNull) != 5 {
			t.Fatalf("unexpected nullable cursor SQL=%s args=%#v err=%v", qNull, argsNull, err)
		}
		_ = ` + rawJSONExpr + `
	}
}
` + pgRuntimeTests
}

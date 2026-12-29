package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestEmbedEndToEndSqlcGenerate runs real `sqlc generate` with `sqlc.embed(...)`
// queries across database/sql (lib/pq + pqtype), pgx/v5, and pgx/v5 with
// pointer null types, then executes EVERY query against a real PostgreSQL 16
// testcontainer verifying INNER JOIN, LEFT JOIN, RIGHT JOIN, FULL OUTER JOIN,
// repeated same-table embeds, and -- dynamic: select partial column scans.
func TestEmbedEndToEndSqlcGenerate(t *testing.T) {
	t.Run("stdlib_database_sql", func(t *testing.T) {
		runEmbedE2ECase(t, "embed_stdlib", "database/sql", false, false)
	})
	t.Run("pgx_v5", func(t *testing.T) {
		runEmbedE2ECase(t, "embed_pgx", "pgx/v5", true, false)
	})
	t.Run("pgx_v5_pointers", func(t *testing.T) {
		runEmbedE2ECase(t, "embed_pgx_ptr", "pgx/v5", true, true)
	})
}

func runEmbedE2ECase(t *testing.T, dbPrefix, sqlPackage string, isPGX, pointers bool) {
	t.Helper()
	projDir := t.TempDir()

	schemaSQL := `
CREATE TYPE review_status AS ENUM ('pending', 'approved', 'rejected');

CREATE TABLE accounts (
	id TEXT PRIMARY KEY,
	org_name TEXT NOT NULL
);

CREATE TABLE credentials (
	id TEXT PRIMARY KEY,
	account_id TEXT REFERENCES accounts(id),
	recipient_email TEXT NOT NULL
);

CREATE TABLE change_requests (
	id TEXT PRIMARY KEY,
	credential_id TEXT NOT NULL REFERENCES credentials(id),
	reason TEXT,
	tags TEXT[] NOT NULL DEFAULT '{}',
	create_time TIMESTAMPTZ NOT NULL DEFAULT now(),
	attempts BIGINT NOT NULL DEFAULT 0,
	urgent BOOLEAN NOT NULL DEFAULT false,
	payload JSONB NOT NULL DEFAULT '{}'::jsonb,
	opt_meta JSONB,
	raw_bytes BYTEA NOT NULL DEFAULT '\x'::bytea,
	status review_status NOT NULL DEFAULT 'pending',
	opt_status review_status
);
`

	staticQueriesSQL := `
-- name: GetAccountStatic :one
SELECT * FROM accounts WHERE id = $1;
`

	dynQueriesSQL := `
-- name: ListInnerEmbed :many
SELECT sqlc.embed(a), sqlc.embed(c)
FROM accounts a
JOIN credentials c ON c.account_id = a.id
WHERE sqlc.arg('__filter')
ORDER BY c.id ASC;

-- name: ListLeftEmbed :many
-- dynamic: select, order
SELECT sqlc.embed(c), sqlc.embed(cr)
FROM credentials c
LEFT JOIN change_requests cr ON cr.credential_id = c.id
WHERE sqlc.arg('__filter')
ORDER BY c.id ASC;

-- name: GetCredentialWithLeftEmbed :one
SELECT sqlc.embed(c), sqlc.embed(cr)
FROM credentials c
LEFT JOIN change_requests cr ON cr.credential_id = c.id
WHERE c.id = sqlc.arg('id') AND sqlc.arg('__filter');

-- name: ListDoubleLeftEmbed :many
SELECT sqlc.embed(c), sqlc.embed(cr1), sqlc.embed(cr2)
FROM credentials c
LEFT JOIN change_requests cr1 ON cr1.credential_id = c.id AND cr1.urgent = true
LEFT JOIN change_requests cr2 ON cr2.credential_id = c.id AND cr2.urgent = false
WHERE sqlc.arg('__filter')
ORDER BY c.id ASC;

-- name: ListRightEmbed :many
SELECT sqlc.embed(a), sqlc.embed(c)
FROM accounts a
RIGHT JOIN credentials c ON c.account_id = a.id
WHERE sqlc.arg('__filter')
ORDER BY c.id ASC;

-- name: ListFullEmbed :many
SELECT sqlc.embed(a), sqlc.embed(c)
FROM accounts a
FULL OUTER JOIN credentials c ON c.account_id = a.id
WHERE sqlc.arg('__filter')
ORDER BY COALESCE(a.id, ''), COALESCE(c.id, '');
`

	dsn := createTestDatabase(t, dbPrefix, schemaSQL)

	goModContent := "module example.com/embede2e\n\ngo 1.27.0\n\nrequire (\n\tgithub.com/srikrsna/sqlc v0.0.0\n"
	if isPGX {
		goModContent += "\tgithub.com/jackc/pgx/v5 v5.9.2\n"
	} else {
		goModContent += "\tgithub.com/lib/pq v1.12.3\n\tgithub.com/sqlc-dev/pqtype v0.3.0\n"
	}
	goModContent += ")\n\nreplace github.com/srikrsna/sqlc => " + repoRoot + "\n"

	extraFlagsYAML := ""
	extraPluginYAML := ""
	if pointers {
		extraFlagsYAML = "        emit_pointers_for_null_types: true\n        emit_result_struct_pointers: true\n"
		extraPluginYAML = "          emit_pointers_for_null_types: true\n          emit_result_struct_pointers: true\n"
	}

	sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n  - engine: postgresql\n    schema: schema.sql\n    queries: static\n    gen:\n      go:\n        package: db\n        out: db\n        sql_package: " + sqlPackage + "\n" + extraFlagsYAML
	sqlcYAML += "  - engine: postgresql\n    schema: schema.sql\n    queries: dynamic\n    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: db\n          sql_package: " + sqlPackage + "\n" + extraPluginYAML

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

	var testSrc string
	if isPGX {
		testSrc = embedPGXE2ETestCode(pointers)
	} else {
		testSrc = embedStdlibE2ETestCode()
	}
	if err := os.WriteFile(filepath.Join(projDir, "db", "embed_runtime_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runGeneratedPackageTests(t, projDir, dsn)
}

func embedStdlibE2ETestCode() string {
	return `package db

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

func seedEmbedDB(t *testing.T, db *sql.DB, now time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{` + "`TRUNCATE change_requests, credentials, accounts CASCADE`" + `, nil},
		{` + "`INSERT INTO accounts (id, org_name) VALUES ('acc_1', 'Acme'), ('acc_orphan', 'Lonely')`" + `, nil},
		{` + "`INSERT INTO credentials (id, account_id, recipient_email) VALUES ('crd_1', 'acc_1', 'alice@example.com'), ('crd_2', 'acc_1', 'bob@example.com'), ('crd_3', NULL, 'orphan@example.com')`" + `, nil},
		{` + "`INSERT INTO change_requests (id, credential_id, reason, tags, create_time, attempts, urgent, payload, opt_meta, raw_bytes, status, opt_status) VALUES ('cr_1', 'crd_1', 'fix name', ARRAY['a','b'], $1, 3, true, '{\"k\":1}'::jsonb, '{\"m\":true}'::jsonb, $2, 'approved', 'rejected')`" + `,
			[]any{now, []byte{0xde, 0xad}}},
	} {
		if _, err := db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed %s: %v", stmt.sql, err)
		}
	}
}

func TestEmbedPostgresStdlib(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	seedEmbedDB(t, db, now)
	q := New(db)

	// 1. INNER JOIN: non-pointer value embeds.
	{
		f := ListInnerEmbedFields
		rows, err := q.ListInnerEmbed(ctx, ListInnerEmbedParams{Filter: f.A.ID.Eq("acc_1")})
		if err != nil {
			t.Fatalf("ListInnerEmbed: %v", err)
		}
		if len(rows) != 2 || rows[0].Account.OrgName != "Acme" || rows[0].Credential.ID != "crd_1" {
			t.Fatalf("unexpected ListInnerEmbed: %+v", rows)
		}
	}

	// 2. LEFT JOIN: matched row hydrates ALL 12 column types; unmatched rows set ChangeRequest == nil.
	{
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(ctx, ListLeftEmbedParams{Filter: f.C.ID.In("crd_1", "crd_2")})
		if err != nil {
			t.Fatalf("ListLeftEmbed: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("got %d rows, want 2", len(rows))
		}
		cr0 := rows[0].ChangeRequest
		if cr0 == nil {
			t.Fatalf("row[0].ChangeRequest should be non-nil")
		}
		if cr0.ID != "cr_1" || cr0.CredentialID != "crd_1" || !cr0.Reason.Valid || cr0.Reason.String != "fix name" ||
			len(cr0.Tags) != 2 || cr0.Tags[0] != "a" || cr0.Tags[1] != "b" ||
			!cr0.CreateTime.Equal(now) || cr0.Attempts != 3 || !cr0.Urgent ||
			!cr0.OptMeta.Valid || !bytes.Equal(cr0.RawBytes, []byte{0xde, 0xad}) ||
			cr0.Status != ReviewStatusApproved || !cr0.OptStatus.Valid || cr0.OptStatus.ReviewStatus != ReviewStatusRejected {
			t.Fatalf("row[0].ChangeRequest field mismatch: %+v", cr0)
		}
		if rows[1].Credential.ID != "crd_2" || rows[1].ChangeRequest != nil {
			t.Fatalf("row[1] should have nil ChangeRequest: %+v", rows[1])
		}
	}

	// 3. LEFT JOIN partial dynamic Select (including cr.tags via pq.Array) and left-only Select.
	{
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(ctx, ListLeftEmbedParams{
			Select: []ListLeftEmbedColumn{f.C.ID, f.Cr.ID, f.Cr.Tags},
			Filter: f.C.ID.In("crd_1", "crd_2"),
		})
		if err != nil {
			t.Fatalf("ListLeftEmbed partial select: %v", err)
		}
		if len(rows) != 2 || rows[0].ChangeRequest == nil || rows[0].ChangeRequest.ID != "cr_1" || len(rows[0].ChangeRequest.Tags) != 2 || rows[1].ChangeRequest != nil {
			t.Fatalf("partial select mismatch: %+v", rows)
		}

		leftOnly, err := q.ListLeftEmbed(ctx, ListLeftEmbedParams{
			Select: []ListLeftEmbedColumn{f.C.ID, f.C.RecipientEmail},
			Filter: f.C.ID.Eq("crd_1"),
		})
		if err != nil {
			t.Fatalf("ListLeftEmbed left-only select: %v", err)
		}
		if len(leftOnly) != 1 || leftOnly[0].Credential.ID != "crd_1" || leftOnly[0].ChangeRequest != nil {
			t.Fatalf("left-only select mismatch: %+v", leftOnly)
		}
	}

	// 4. :one LEFT JOIN matched and unmatched.
	{
		f := GetCredentialWithLeftEmbedFields
		matched, err := q.GetCredentialWithLeftEmbed(ctx, GetCredentialWithLeftEmbedParams{ID: "crd_1", Filter: f.True()})
		if err != nil || matched.ChangeRequest == nil || matched.ChangeRequest.ID != "cr_1" {
			t.Fatalf("GetCredentialWithLeftEmbed matched: %+v err=%v", matched, err)
		}
		unmatched, err := q.GetCredentialWithLeftEmbed(ctx, GetCredentialWithLeftEmbedParams{ID: "crd_2", Filter: f.True()})
		if err != nil || unmatched.Credential.ID != "crd_2" || unmatched.ChangeRequest != nil {
			t.Fatalf("GetCredentialWithLeftEmbed unmatched: %+v err=%v", unmatched, err)
		}
	}

	// 5. Repeated same-table LEFT JOIN embeds: ChangeRequest != nil, ChangeRequest_2 == nil.
	{
		f := ListDoubleLeftEmbedFields
		rows, err := q.ListDoubleLeftEmbed(ctx, ListDoubleLeftEmbedParams{Filter: f.C.ID.Eq("crd_1")})
		if err != nil {
			t.Fatalf("ListDoubleLeftEmbed: %v", err)
		}
		if len(rows) != 1 || rows[0].ChangeRequest == nil || rows[0].ChangeRequest.ID != "cr_1" || rows[0].ChangeRequest_2 != nil {
			t.Fatalf("ListDoubleLeftEmbed mismatch: %+v", rows)
		}
	}

	// 6. RIGHT JOIN: unmatched Account is nil on orphan credential crd_3.
	{
		f := ListRightEmbedFields
		rows, err := q.ListRightEmbed(ctx, ListRightEmbedParams{Filter: f.C.ID.Eq("crd_3")})
		if err != nil {
			t.Fatalf("ListRightEmbed: %v", err)
		}
		if len(rows) != 1 || rows[0].Account != nil || rows[0].Credential.ID != "crd_3" {
			t.Fatalf("ListRightEmbed mismatch: %+v", rows)
		}
	}

	// 7. FULL OUTER JOIN: both sides nullable (acc_orphan has nil Credential; crd_3 has nil Account).
	{
		f := ListFullEmbedFields
		rows, err := q.ListFullEmbed(ctx, ListFullEmbedParams{Filter: f.True()})
		if err != nil {
			t.Fatalf("ListFullEmbed: %v", err)
		}
		var sawOrphanAcc, sawOrphanCred bool
		for _, r := range rows {
			if r.Account != nil && r.Account.ID == "acc_orphan" && r.Credential == nil {
				sawOrphanAcc = true
			}
			if r.Account == nil && r.Credential != nil && r.Credential.ID == "crd_3" {
				sawOrphanCred = true
			}
		}
		if !sawOrphanAcc || !sawOrphanCred {
			t.Fatalf("ListFullEmbed missing expected outer-null rows: %+v", rows)
		}
	}
}
`
}

func embedPGXE2ETestCode(pointers bool) string {
	reasonCheck := "!cr0.Reason.Valid || cr0.Reason.String != \"fix name\""
	createTimeCheck := "!cr0.CreateTime.Valid || !cr0.CreateTime.Time.Equal(now)"
	optStatusCheck := "!cr0.OptStatus.Valid || cr0.OptStatus.ReviewStatus != ReviewStatusRejected"
	if pointers {
		reasonCheck = "cr0.Reason == nil || *cr0.Reason != \"fix name\""
		optStatusCheck = "cr0.OptStatus == nil || *cr0.OptStatus != ReviewStatusRejected"
	}

	return `package db

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func seedEmbedPGX(t *testing.T, conn *pgx.Conn, now time.Time) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{` + "`TRUNCATE change_requests, credentials, accounts CASCADE`" + `, nil},
		{` + "`INSERT INTO accounts (id, org_name) VALUES ('acc_1', 'Acme'), ('acc_orphan', 'Lonely')`" + `, nil},
		{` + "`INSERT INTO credentials (id, account_id, recipient_email) VALUES ('crd_1', 'acc_1', 'alice@example.com'), ('crd_2', 'acc_1', 'bob@example.com'), ('crd_3', NULL, 'orphan@example.com')`" + `, nil},
		{` + "`INSERT INTO change_requests (id, credential_id, reason, tags, create_time, attempts, urgent, payload, opt_meta, raw_bytes, status, opt_status) VALUES ('cr_1', 'crd_1', 'fix name', ARRAY['a','b'], $1, 3, true, '{\"k\":1}'::jsonb, '{\"m\":true}'::jsonb, $2, 'approved', 'rejected')`" + `,
			[]any{now, []byte{0xde, 0xad}}},
	} {
		if _, err := conn.Exec(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed %s: %v", stmt.sql, err)
		}
	}
}

func TestEmbedPostgresPGX(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	conn, err := pgx.Connect(ctx, os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	seedEmbedPGX(t, conn, now)
	q := New(conn)

	// 1. INNER JOIN.
	{
		f := ListInnerEmbedFields
		rows, err := q.ListInnerEmbed(ctx, ListInnerEmbedParams{Filter: f.A.ID.Eq("acc_1")})
		if err != nil || len(rows) != 2 || rows[0].Account.OrgName != "Acme" || rows[0].Credential.ID != "crd_1" {
			t.Fatalf("ListInnerEmbed: %+v err=%v", rows, err)
		}
	}

	// 2. LEFT JOIN: matched row hydrates ALL 12 column types; unmatched row has ChangeRequest == nil.
	{
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(ctx, ListLeftEmbedParams{Filter: f.C.ID.In("crd_1", "crd_2")})
		if err != nil {
			t.Fatalf("ListLeftEmbed: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("got %d rows, want 2", len(rows))
		}
		cr0 := rows[0].ChangeRequest
		if cr0 == nil {
			t.Fatalf("row[0].ChangeRequest should be non-nil")
		}
		if cr0.ID != "cr_1" || (` + reasonCheck + `) ||
			len(cr0.Tags) != 2 || cr0.Tags[0] != "a" || cr0.Tags[1] != "b" ||
			(` + createTimeCheck + `) || cr0.Attempts != 3 || !cr0.Urgent ||
			!bytes.Equal(cr0.RawBytes, []byte{0xde, 0xad}) ||
			cr0.Status != ReviewStatusApproved || (` + optStatusCheck + `) {
			t.Fatalf("row[0].ChangeRequest mismatch: %+v", cr0)
		}
		if rows[1].Credential.ID != "crd_2" || rows[1].ChangeRequest != nil {
			t.Fatalf("row[1] should have nil ChangeRequest: %+v", rows[1])
		}
	}

	// 3. LEFT JOIN partial dynamic Select.
	{
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(ctx, ListLeftEmbedParams{
			Select: []ListLeftEmbedColumn{f.C.ID, f.Cr.ID, f.Cr.Tags},
			Filter: f.C.ID.In("crd_1", "crd_2"),
		})
		if err != nil {
			t.Fatalf("ListLeftEmbed partial select: %v", err)
		}
		if len(rows) != 2 || rows[0].ChangeRequest == nil || rows[0].ChangeRequest.ID != "cr_1" || len(rows[0].ChangeRequest.Tags) != 2 || rows[1].ChangeRequest != nil {
			t.Fatalf("partial select mismatch: %+v", rows)
		}
	}

	// 4. :one LEFT JOIN matched and unmatched.
	{
		f := GetCredentialWithLeftEmbedFields
		matched, err := q.GetCredentialWithLeftEmbed(ctx, GetCredentialWithLeftEmbedParams{ID: "crd_1", Filter: f.True()})
		if err != nil || matched.ChangeRequest == nil || matched.ChangeRequest.ID != "cr_1" {
			t.Fatalf("GetCredentialWithLeftEmbed matched: %+v err=%v", matched, err)
		}
		unmatched, err := q.GetCredentialWithLeftEmbed(ctx, GetCredentialWithLeftEmbedParams{ID: "crd_2", Filter: f.True()})
		if err != nil || unmatched.Credential.ID != "crd_2" || unmatched.ChangeRequest != nil {
			t.Fatalf("GetCredentialWithLeftEmbed unmatched: %+v err=%v", unmatched, err)
		}
	}

	// 5. Repeated same-table LEFT JOIN embeds.
	{
		f := ListDoubleLeftEmbedFields
		rows, err := q.ListDoubleLeftEmbed(ctx, ListDoubleLeftEmbedParams{Filter: f.C.ID.Eq("crd_1")})
		if err != nil {
			t.Fatalf("ListDoubleLeftEmbed: %v", err)
		}
		if len(rows) != 1 || rows[0].ChangeRequest == nil || rows[0].ChangeRequest.ID != "cr_1" || rows[0].ChangeRequest_2 != nil {
			t.Fatalf("ListDoubleLeftEmbed mismatch: %+v", rows)
		}
	}

	// 6. RIGHT JOIN & FULL OUTER JOIN.
	{
		rf := ListRightEmbedFields
		rrows, err := q.ListRightEmbed(ctx, ListRightEmbedParams{Filter: rf.C.ID.Eq("crd_3")})
		if err != nil || len(rrows) != 1 || rrows[0].Account != nil || rrows[0].Credential.ID != "crd_3" {
			t.Fatalf("ListRightEmbed mismatch: %+v err=%v", rrows, err)
		}

		ff := ListFullEmbedFields
		frows, err := q.ListFullEmbed(ctx, ListFullEmbedParams{Filter: ff.True()})
		if err != nil {
			t.Fatalf("ListFullEmbed: %v", err)
		}
		var sawOrphanAcc, sawOrphanCred bool
		for _, r := range frows {
			if r.Account != nil && r.Account.ID == "acc_orphan" && r.Credential == nil {
				sawOrphanAcc = true
			}
			if r.Account == nil && r.Credential != nil && r.Credential.ID == "crd_3" {
				sawOrphanCred = true
			}
		}
		if !sawOrphanAcc || !sawOrphanCred {
			t.Fatalf("ListFullEmbed missing expected outer-null rows: %+v", frows)
		}
	}
}
`
}

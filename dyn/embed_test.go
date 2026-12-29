package dyn_test

import (
	"context"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sqlc-dev/plugin-sdk-go/plugin"

	"github.com/srikrsna/sqlc/dyn"
)

func embedTestCatalog() *plugin.Catalog {
	accTbl := &plugin.Identifier{Schema: "public", Name: "accounts"}
	credTbl := &plugin.Identifier{Schema: "public", Name: "credentials"}
	crTbl := &plugin.Identifier{Schema: "public", Name: "change_requests"}
	statusEnum := &plugin.Identifier{Schema: "public", Name: "review_status"}

	return &plugin.Catalog{
		DefaultSchema: "public",
		Schemas: []*plugin.Schema{
			{Name: "pg_catalog"},
			{Name: "information_schema"},
			{
				Name: "public",
				Enums: []*plugin.Enum{
					{Name: "review_status", Vals: []string{"pending", "approved", "rejected"}},
				},
				Tables: []*plugin.Table{
					{
						Rel: accTbl,
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Table: accTbl, Type: &plugin.Identifier{Name: "text"}},
							{Name: "org_name", NotNull: true, Table: accTbl, Type: &plugin.Identifier{Name: "text"}},
						},
					},
					{
						Rel: credTbl,
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Table: credTbl, Type: &plugin.Identifier{Name: "text"}},
							{Name: "account_id", NotNull: true, Table: credTbl, Type: &plugin.Identifier{Name: "text"}},
							{Name: "recipient_email", NotNull: true, Table: credTbl, Type: &plugin.Identifier{Name: "text"}},
						},
					},
					{
						Rel: crTbl,
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Table: crTbl, Type: &plugin.Identifier{Name: "text"}},
							{Name: "credential_id", NotNull: true, Table: crTbl, Type: &plugin.Identifier{Name: "text"}},
							{Name: "reason", NotNull: false, Table: crTbl, Type: &plugin.Identifier{Name: "text"}},
							{Name: "tags", NotNull: true, IsArray: true, ArrayDims: 1, Table: crTbl, Type: &plugin.Identifier{Name: "text"}},
							{Name: "create_time", NotNull: true, Table: crTbl, Type: &plugin.Identifier{Name: "timestamptz"}},
							{Name: "attempts", NotNull: true, Table: crTbl, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "urgent", NotNull: true, Table: crTbl, Type: &plugin.Identifier{Name: "bool"}},
							{Name: "payload", NotNull: true, Table: crTbl, Type: &plugin.Identifier{Name: "jsonb"}},
							{Name: "opt_meta", NotNull: false, Table: crTbl, Type: &plugin.Identifier{Name: "jsonb"}},
							{Name: "raw_bytes", NotNull: true, Table: crTbl, Type: &plugin.Identifier{Name: "bytea"}},
							{Name: "status", NotNull: true, Table: crTbl, Type: statusEnum},
							{Name: "opt_status", NotNull: false, Table: crTbl, Type: statusEnum},
						},
					},
				},
			},
		},
	}
}

func makeEmbedCols(tbl *plugin.Table, forceNullable bool) []*plugin.Column {
	out := make([]*plugin.Column, 0, len(tbl.Columns))
	for _, c := range tbl.Columns {
		notNull := c.NotNull
		if forceNullable && !c.IsArray {
			notNull = false
		}
		out = append(out, &plugin.Column{
			Name:      c.Name,
			NotNull:   notNull,
			IsArray:   c.IsArray,
			ArrayDims: c.ArrayDims,
			Type:      c.Type,
			Table:     tbl.Rel,
			EmbedTable: &plugin.Identifier{
				Schema: tbl.Rel.Schema,
				Name:   tbl.Rel.Name,
			},
		})
	}
	return out
}

func TestEmbedInProcess(t *testing.T) {
	cat := embedTestCatalog()
	accTable := cat.Schemas[2].Tables[0]
	credTable := cat.Schemas[2].Tables[1]
	crTable := cat.Schemas[2].Tables[2]

	accCols := makeEmbedCols(accTable, false)
	accNullCols := makeEmbedCols(accTable, true)
	credCols := makeEmbedCols(credTable, false)
	credNullCols := makeEmbedCols(credTable, true)
	crCols := makeEmbedCols(crTable, false)
	// Simulate sqlc keeping NotNull=true on embed columns even on LEFT JOIN, as well as NotNull=false.
	crNullCols := makeEmbedCols(crTable, true)

	concatCols := func(groups ...[]*plugin.Column) []*plugin.Column {
		var out []*plugin.Column
		for _, g := range groups {
			out = append(out, g...)
		}
		return out
	}

	queries := []*plugin.Query{
		// 1. INNER JOIN embed -> value structs, direct scan.
		{
			Name:     "ListInnerEmbed",
			Cmd:      ":many",
			Filename: "inner.sql",
			Text: `SELECT a.id, a.org_name, c.id, c.account_id, c.recipient_email
FROM accounts a
JOIN credentials c ON c.account_id = a.id
WHERE $1`,
			Columns: concatCols(accCols, credCols),
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 2. LEFT JOIN embed with -- dynamic: select, order (sqlc preserves NotNull=true on cr cols -> AST detects LEFT JOIN).
		{
			Name:     "ListLeftEmbed",
			Cmd:      ":many",
			Filename: "left.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `SELECT c.id, c.account_id, c.recipient_email,
       cr.id, cr.credential_id, cr.reason, cr.tags, cr.create_time, cr.attempts, cr.urgent, cr.payload, cr.opt_meta, cr.raw_bytes, cr.status, cr.opt_status
FROM credentials c
LEFT JOIN change_requests cr ON cr.credential_id = c.id
WHERE $1`,
			Columns: concatCols(credCols, crCols),
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 3. Repeated embed: one non-null (left side) and one nullable (right side of LEFT JOIN).
		{
			Name:     "ListRepeatedMixedEmbed",
			Cmd:      ":many",
			Filename: "repeated.sql",
			Text: `SELECT cr1.id, cr1.credential_id, cr1.reason, cr1.tags, cr1.create_time, cr1.attempts, cr1.urgent, cr1.payload, cr1.opt_meta, cr1.raw_bytes, cr1.status, cr1.opt_status,
       cr2.id, cr2.credential_id, cr2.reason, cr2.tags, cr2.create_time, cr2.attempts, cr2.urgent, cr2.payload, cr2.opt_meta, cr2.raw_bytes, cr2.status, cr2.opt_status
FROM change_requests cr1
LEFT JOIN change_requests cr2 ON cr2.credential_id = cr1.credential_id
WHERE $1`,
			Columns: concatCols(crCols, crNullCols),
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 4. Double LEFT JOIN embed of the same table.
		{
			Name:     "ListRepeatedBothLeftEmbed",
			Cmd:      ":many",
			Filename: "repeated.sql",
			Comments: []string{" dynamic: select"},
			Text: `SELECT c.id, c.account_id, c.recipient_email,
       cr1.id, cr1.credential_id, cr1.reason, cr1.tags, cr1.create_time, cr1.attempts, cr1.urgent, cr1.payload, cr1.opt_meta, cr1.raw_bytes, cr1.status, cr1.opt_status,
       cr2.id, cr2.credential_id, cr2.reason, cr2.tags, cr2.create_time, cr2.attempts, cr2.urgent, cr2.payload, cr2.opt_meta, cr2.raw_bytes, cr2.status, cr2.opt_status
FROM credentials c
LEFT JOIN change_requests cr1 ON cr1.credential_id = c.id
LEFT JOIN change_requests cr2 ON cr2.credential_id = c.id
WHERE $1`,
			Columns: concatCols(credCols, crNullCols, crNullCols),
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 5. RIGHT JOIN and FULL OUTER JOIN embeds.
		{
			Name:     "ListRightEmbed",
			Cmd:      ":many",
			Filename: "outer.sql",
			Text: `SELECT a.id, a.org_name, c.id, c.account_id, c.recipient_email
FROM accounts a
RIGHT JOIN credentials c ON c.account_id = a.id
WHERE $1`,
			Columns: concatCols(accNullCols, credCols),
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		{
			Name:     "ListFullEmbed",
			Cmd:      ":many",
			Filename: "outer.sql",
			Text: `SELECT a.id, a.org_name, c.id, c.account_id, c.recipient_email
FROM accounts a
FULL OUTER JOIN credentials c ON c.account_id = a.id
WHERE $1`,
			Columns: concatCols(accNullCols, credNullCols),
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 6. Select-only LEFT JOIN embed (no __filter, no order) + :one variant.
		{
			Name:     "GetSelectOnlyLeftEmbed",
			Cmd:      ":one",
			Filename: "select_only.sql",
			Comments: []string{" dynamic: select"},
			Text: `SELECT c.id, c.account_id, c.recipient_email,
       cr.id, cr.credential_id, cr.reason, cr.tags, cr.create_time, cr.attempts, cr.urgent, cr.payload, cr.opt_meta, cr.raw_bytes, cr.status, cr.opt_status
FROM credentials c
LEFT JOIN change_requests cr ON cr.credential_id = c.id
WHERE c.id = $1`,
			Columns: concatCols(credCols, crCols),
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "id", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
			},
		},
		// 7. Column-nullability fallback: query.Columns marks catalog NOT NULL column as NotNull=false.
		{
			Name:     "ListNullColFallbackEmbed",
			Cmd:      ":many",
			Filename: "fallback.sql",
			Text: `SELECT c.id, c.account_id, c.recipient_email, a.id, a.org_name
FROM credentials c
JOIN accounts a ON a.id = c.account_id
WHERE $1`,
			Columns: concatCols(credCols, accNullCols),
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 8. Real sqlc single-placeholder EmbedTable entries mixed with standalone column.
		{
			Name:     "ListMixedPlaceholderEmbed",
			Cmd:      ":many",
			Filename: "mixed.sql",
			Comments: []string{" dynamic: select"},
			Text: `SELECT a.org_name AS account_org_name,
       c.id, c.account_id, c.recipient_email,
       cr.id, cr.credential_id, cr.reason, cr.tags, cr.create_time, cr.attempts, cr.urgent, cr.payload, cr.opt_meta, cr.raw_bytes, cr.status, cr.opt_status
FROM accounts a
JOIN credentials c ON c.account_id = a.id
LEFT JOIN change_requests cr ON cr.credential_id = c.id
WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "account_org_name", NotNull: true, Table: accTable.Rel, Type: &plugin.Identifier{Name: "text"}},
				{Name: "credentials", Type: &plugin.Identifier{}, EmbedTable: credTable.Rel},
				{Name: "change_requests", Type: &plugin.Identifier{}, EmbedTable: crTable.Rel},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
	}

	variants := []struct {
		name string
		opts string
	}{
		{
			name: "stdlib_default",
			opts: `{"package":"db","sql_package":"database/sql"}`,
		},
		{
			name: "pgx_v5_default",
			opts: `{"package":"db","sql_package":"pgx/v5"}`,
		},
		{
			name: "pgx_v5_pointers",
			opts: `{
				"package":"db",
				"sql_package":"pgx/v5",
				"emit_pointers_for_null_types":true,
				"emit_pointers_for_null_enum_types":true,
				"emit_result_struct_pointers":true
			}`,
		},
	}

	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			resp, err := dyn.Generate(context.Background(), &plugin.GenerateRequest{
				Catalog:       cat,
				Queries:       queries,
				PluginOptions: []byte(v.opts),
			})
			if err != nil {
				t.Fatalf("Generate(%s) failed: %v", v.name, err)
			}

			fileMap := map[string]string{}
			fset := token.NewFileSet()
			for _, f := range resp.Files {
				src := string(f.Contents)
				fileMap[f.Name] = src
				if _, err := parser.ParseFile(fset, f.Name, src, parser.AllErrors); err != nil {
					t.Fatalf("generated %s failed Go parse: %v\n%s", f.Name, err, src)
				}
			}

			// 1. INNER JOIN: value structs and direct scan.
			innerSrc := fileMap["inner_dyn.sql.go"]
			innerFlat := strings.Join(strings.Fields(innerSrc), " ")
			if !strings.Contains(innerFlat, "Account Account") || !strings.Contains(innerFlat, "Credential Credential") {
				t.Errorf("inner embed should emit value structs:\n%s", innerSrc)
			}
			if strings.Contains(innerSrc, "*Account") || strings.Contains(innerSrc, "*Credential") || strings.Contains(innerSrc, "_emb") {
				t.Errorf("inner embed should not emit pointer structs or nullable hydration:\n%s", innerSrc)
			}
			if !strings.Contains(innerSrc, "&i.Account.ID") || !strings.Contains(innerSrc, "&i.Credential.RecipientEmail") {
				t.Errorf("inner embed should scan directly into embedded fields:\n%s", innerSrc)
			}

			// 2. LEFT JOIN: pointer struct + safe nullable scan vars + hydration + SelectCol on f.C and f.Cr.
			leftSrc := fileMap["left_dyn.sql.go"]
			leftFlat := strings.Join(strings.Fields(leftSrc), " ")
			if !strings.Contains(leftFlat, "Credential Credential") || !strings.Contains(leftFlat, "ChangeRequest *ChangeRequest") {
				t.Errorf("left embed row should have value Credential and pointer *ChangeRequest:\n%s", leftSrc)
			}
			if !strings.Contains(leftSrc, "i.ChangeRequest = &_emb") {
				t.Errorf("left embed should hydrate i.ChangeRequest = &_embN:\n%s", leftSrc)
			}
			if !strings.Contains(leftSrc, "f.C.ID.") || !strings.Contains(leftSrc, "f.Cr.ID.") {
				t.Errorf("left embed with -- dynamic: select should bind SelectCol onto f.C and f.Cr:\n%s", leftSrc)
			}
			switch v.name {
			case "stdlib_default":
				if !strings.Contains(leftSrc, "pq.Array(&_e1c3)") {
					t.Errorf("stdlib left embed should use pq.Array for tags:\n%s", leftSrc)
				}
				if !strings.Contains(leftSrc, "var _e1c0 *string") || !strings.Contains(leftSrc, "var _e1c2 sql.NullString") || !strings.Contains(leftSrc, "var _e1c4 *time.Time") {
					t.Errorf("stdlib left embed scan var types mismatch:\n%s", leftSrc)
				}
				if !strings.Contains(leftSrc, "var _e1c7 []byte") || !strings.Contains(leftSrc, "var _e1c8 pqtype.NullRawMessage") {
					t.Errorf("stdlib left embed jsonb scan var types mismatch:\n%s", leftSrc)
				}
				if !strings.Contains(leftSrc, "var _e1c10 *ReviewStatus") || !strings.Contains(leftSrc, "var _e1c11 NullReviewStatus") {
					t.Errorf("stdlib left embed enum scan var types mismatch:\n%s", leftSrc)
				}
				if !strings.Contains(leftSrc, "runtime.SelectCol[listLeftEmbedScope, sql.NullString]") {
					t.Errorf("stdlib left embed SelectCol should use nullable type sql.NullString:\n%s", leftSrc)
				}
			case "pgx_v5_default":
				if strings.Contains(leftSrc, "pq.Array") {
					t.Errorf("pgx/v5 should not use pq.Array:\n%s", leftSrc)
				}
				if !strings.Contains(leftSrc, "var _e1c0 *string") || !strings.Contains(leftSrc, "var _e1c2 pgtype.Text") || !strings.Contains(leftSrc, "var _e1c4 pgtype.Timestamptz") {
					t.Errorf("pgx/v5 left embed scan var types mismatch:\n%s", leftSrc)
				}
				if !strings.Contains(leftSrc, "var _e1c10 *ReviewStatus") || !strings.Contains(leftSrc, "var _e1c11 NullReviewStatus") {
					t.Errorf("pgx/v5 left embed enum scan var types mismatch:\n%s", leftSrc)
				}
				if !strings.Contains(leftSrc, "runtime.SelectCol[listLeftEmbedScope, pgtype.Text]") {
					t.Errorf("pgx/v5 left embed SelectCol should use nullable pgtype.Text:\n%s", leftSrc)
				}
			case "pgx_v5_pointers":
				if !strings.Contains(leftSrc, "var _e1c0 *string") || !strings.Contains(leftSrc, "var _e1c2 *string") || !strings.Contains(leftSrc, "var _e1c11 *ReviewStatus") {
					t.Errorf("pgx/v5 pointers left embed scan var types mismatch:\n%s", leftSrc)
				}
				if !strings.Contains(leftSrc, "runtime.SelectCol[listLeftEmbedScope, *string]") {
					t.Errorf("pgx/v5 pointers left embed SelectCol should use *string:\n%s", leftSrc)
				}
			}

			// 3 & 4. Repeated embeds.
			repSrc := fileMap["repeated_dyn.sql.go"]
			repFlat := strings.Join(strings.Fields(repSrc), " ")
			if !strings.Contains(repFlat, "type ListRepeatedMixedEmbedRow struct { ChangeRequest ChangeRequest ChangeRequest_2 *ChangeRequest }") {
				t.Errorf("mixed repeated embed row struct mismatch:\n%s", repSrc)
			}
			if !strings.Contains(repFlat, "type ListRepeatedBothLeftEmbedRow struct { Credential Credential ChangeRequest *ChangeRequest ChangeRequest_2 *ChangeRequest }") {
				t.Errorf("double left repeated embed row struct mismatch:\n%s", repSrc)
			}
			if !strings.Contains(repSrc, "i.ChangeRequest = &_emb1") || !strings.Contains(repSrc, "i.ChangeRequest_2 = &_emb2") {
				t.Errorf("double left repeated embed should hydrate both ChangeRequest and ChangeRequest_2:\n%s", repSrc)
			}

			// 5. RIGHT JOIN and FULL OUTER JOIN.
			outerSrc := fileMap["outer_dyn.sql.go"]
			outerFlat := strings.Join(strings.Fields(outerSrc), " ")
			if !strings.Contains(outerFlat, "type ListRightEmbedRow struct { Account *Account Credential Credential }") {
				t.Errorf("right join embed row mismatch:\n%s", outerSrc)
			}
			if !strings.Contains(outerFlat, "type ListFullEmbedRow struct { Account *Account Credential *Credential }") {
				t.Errorf("full outer join embed row mismatch:\n%s", outerSrc)
			}

			// 6. Select-only LEFT JOIN embed: grouped f.C / f.Cr with no empty struct{}.
			selOnlySrc := fileMap["select_only_dyn.sql.go"]
			if !strings.Contains(selOnlySrc, "f.C.ID = runtime.NewSelect") || !strings.Contains(selOnlySrc, "f.Cr.ID = runtime.NewSelect") {
				t.Errorf("select-only embed should group fields under f.C and f.Cr:\n%s", selOnlySrc)
			}
			if strings.Contains(selOnlySrc, "struct{ }") || strings.Contains(selOnlySrc, "struct{}") {
				// Only phantom scope tag `type getSelectOnlyLeftEmbedScope struct{}` is expected.
				stripped := strings.ReplaceAll(selOnlySrc, "type getSelectOnlyLeftEmbedScope struct{}", "")
				if strings.Contains(stripped, "struct{}") || strings.Contains(stripped, "struct{ }") {
					t.Errorf("select-only embed emitted unexpected empty struct:\n%s", selOnlySrc)
				}
			}

			// 7. Column-nullability fallback.
			fbSrc := fileMap["fallback_dyn.sql.go"]
			fbFlat := strings.Join(strings.Fields(fbSrc), " ")
			if !strings.Contains(fbFlat, "type ListNullColFallbackEmbedRow struct { Credential Credential Account *Account }") {
				t.Errorf("column-nullability fallback embed row mismatch:\n%s", fbSrc)
			}

			// 8. Real sqlc single-placeholder embeds mixed with standalone column.
			mixedSrc := fileMap["mixed_dyn.sql.go"]
			mixedFlat := strings.Join(strings.Fields(mixedSrc), " ")
			if !strings.Contains(mixedFlat, "type ListMixedPlaceholderEmbedRow struct { AccountOrgName string Credential Credential ChangeRequest *ChangeRequest }") {
				t.Errorf("mixed placeholder embed row mismatch:\n%s", mixedSrc)
			}
			if !strings.Contains(mixedSrc, "f.AccountOrgName") || !strings.Contains(mixedSrc, "f.C.ID.") || !strings.Contains(mixedSrc, "f.Cr.ID.") {
				t.Errorf("mixed placeholder embed fields namespace mismatch:\n%s", mixedSrc)
			}
		})
	}
}

// TestEmbedEndToEndSqlcGenerate runs real `sqlc generate` with `sqlc.embed(...)` queries
// and executes runtime fake-DB scan tests (including Go's real database/sql driver pipeline
// for stdlib and fake pgx.Rows/Row for pgx/v5) verifying INNER JOIN, LEFT JOIN, RIGHT JOIN,
// repeated embeds, and -- dynamic: select partial column scans.
func TestEmbedEndToEndSqlcGenerate(t *testing.T) {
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
	pluginBin := filepath.Join(tmpDir, "sqlc-gen-dyn")
	buildCmd := exec.Command("go", "build", "-o", pluginBin, "../cmd/sqlc-gen-dyn")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build sqlc-gen-dyn failed: %v\n%s", err, out)
	}

	t.Run("stdlib_database_sql", func(t *testing.T) {
		runEmbedE2ECase(t, sqlcBin, pluginBin, "database/sql", false, false)
	})
	t.Run("pgx_v5", func(t *testing.T) {
		runEmbedE2ECase(t, sqlcBin, pluginBin, "pgx/v5", true, false)
	})
	t.Run("pgx_v5_pointers", func(t *testing.T) {
		runEmbedE2ECase(t, sqlcBin, pluginBin, "pgx/v5", true, true)
	})
}

func runEmbedE2ECase(t *testing.T, sqlcBin, pluginBin, sqlPackage string, isPGX, pointers bool) {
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
	account_id TEXT NOT NULL REFERENCES accounts(id),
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
WHERE sqlc.arg('__filter');

-- name: ListLeftEmbed :many
-- dynamic: select, order
SELECT sqlc.embed(c), sqlc.embed(cr)
FROM credentials c
LEFT JOIN change_requests cr ON cr.credential_id = c.id
WHERE sqlc.arg('__filter');

-- name: GetCredentialWithLeftEmbed :one
SELECT sqlc.embed(c), sqlc.embed(cr)
FROM credentials c
LEFT JOIN change_requests cr ON cr.credential_id = c.id
WHERE c.id = sqlc.arg('id') AND sqlc.arg('__filter');

-- name: ListDoubleLeftEmbed :many
SELECT sqlc.embed(c), sqlc.embed(cr1), sqlc.embed(cr2)
FROM credentials c
LEFT JOIN change_requests cr1 ON cr1.credential_id = c.id
LEFT JOIN change_requests cr2 ON cr2.credential_id = c.id
WHERE sqlc.arg('__filter');

-- name: ListRightEmbed :many
SELECT sqlc.embed(a), sqlc.embed(c)
FROM accounts a
RIGHT JOIN credentials c ON c.account_id = a.id
WHERE sqlc.arg('__filter');
`

	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	goModContent := "module example.com/embede2e\n\ngo 1.24\n\nrequire (\n\tgithub.com/srikrsna/sqlc v0.0.0\n"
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

	tidyCmd := exec.Command("go", "mod", "tidy")
	tidyCmd.Dir = projDir
	if out, err := tidyCmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy failed: %v\n%s", err, out)
	}

	testCmd := exec.Command("go", "test", "-v", "./...")
	testCmd.Dir = projDir
	if out, err := testCmd.CombinedOutput(); err != nil {
		genSrc, _ := os.ReadFile(filepath.Join(projDir, "db", "queries_dyn.sql.go"))
		t.Fatalf("go test on generated embed package failed: %v\n%s\n--- queries_dyn.sql.go ---\n%s", err, out, genSrc)
	}
}

func embedStdlibE2ETestCode() string {
	return `package db

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"io"
	"strings"
	"testing"
	"time"
)

// Minimal in-memory database/sql/driver so rows.Scan runs Go's real database/sql conversion pipeline
// (including pq.Array, sql.Null*, pqtype.NullRawMessage, **T pointers, enums, []byte, time.Time).
type fakeDriver struct {
	muLastSQL  string
	muLastArgs []driver.NamedValue
	nextRows   [][]driver.Value
}

func (d *fakeDriver) Open(name string) (driver.Conn, error) { return &fakeConn{d: d}, nil }

type fakeConn struct{ d *fakeDriver }

func (c *fakeConn) Prepare(query string) (driver.Stmt, error) { return nil, nil }
func (c *fakeConn) Close() error                              { return nil }
func (c *fakeConn) Begin() (driver.Tx, error)                 { return nil, nil }
func (c *fakeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.d.muLastSQL = query
	c.d.muLastArgs = args
	cols := 0
	if len(c.d.nextRows) > 0 {
		cols = len(c.d.nextRows[0])
	}
	colNames := make([]string, cols)
	for i := range colNames {
		colNames[i] = "c"
	}
	return &fakeDriverRows{cols: colNames, data: c.d.nextRows}, nil
}

type fakeDriverRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *fakeDriverRows) Columns() []string { return r.cols }
func (r *fakeDriverRows) Close() error      { return nil }
func (r *fakeDriverRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func openFakeDB(t *testing.T) (*sql.DB, *fakeDriver) {
	t.Helper()
	drv := &fakeDriver{}
	name := "fake_embed_" + strings.ReplaceAll(t.Name(), "/", "_")
	sql.Register(name, drv)
	db, err := sql.Open(name, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, drv
}

func TestEmbedStdlibRuntime(t *testing.T) {
	db, drv := openFakeDB(t)
	q := New(db)
	now := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	// 1. INNER JOIN: SELECT sqlc.embed(a), sqlc.embed(c) hydrates both structs.
	{
		drv.nextRows = [][]driver.Value{
			{"acc_1", "Acme Corp", "crd_1", "acc_1", "alice@example.com"},
		}
		f := ListInnerEmbedFields
		rows, err := q.ListInnerEmbed(context.Background(), ListInnerEmbedParams{
			Filter: f.A.ID.Eq("acc_1"),
		})
		if err != nil {
			t.Fatalf("ListInnerEmbed failed: %v", err)
		}
		if len(rows) != 1 || rows[0].Account.ID != "acc_1" || rows[0].Account.OrgName != "Acme Corp" ||
			rows[0].Credential.ID != "crd_1" || rows[0].Credential.RecipientEmail != "alice@example.com" {
			t.Fatalf("unexpected ListInnerEmbed rows: %+v", rows)
		}
	}

	// 2. LEFT JOIN full scan: matched row (with all values), matched row (with nullable cols NULL), AND unmatched row (all CR cols NULL -> nil!).
	{
		drv.nextRows = [][]driver.Value{
			// Matched with all columns populated
			{
				"crd_1", "acc_1", "alice@example.com",
				"cr_1", "crd_1", "fix name", "{urgent,v2}", now, int64(3), true,
				[]byte("{\"k\":\"v\"}"), []byte("{\"m\":1}"), []byte{0xde, 0xad}, "approved", "pending",
			},
			// Matched with nullable columns NULL (reason, opt_meta, opt_status = nil)
			{
				"crd_2", "acc_1", "bob@example.com",
				"cr_2", "crd_2", nil, "{}", now, int64(0), false,
				[]byte("{}"), nil, []byte{}, "pending", nil,
			},
			// Unmatched LEFT JOIN row: EVERY column of cr is SQL NULL!
			{
				"crd_3", "acc_1", "carol@example.com",
				nil, nil, nil, nil, nil, nil, nil,
				nil, nil, nil, nil, nil,
			},
		}
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(context.Background(), ListLeftEmbedParams{
			Filter:  f.True(),
			OrderBy: []ListLeftEmbedOrder{f.C.ID.Asc()},
		})
		if err != nil {
			t.Fatalf("ListLeftEmbed full scan failed: %v", err)
		}
		if len(rows) != 3 {
			t.Fatalf("expected 3 rows, got %d", len(rows))
		}

		// Row 0: fully hydrated ChangeRequest
		if rows[0].Credential.ID != "crd_1" || rows[0].ChangeRequest == nil {
			t.Fatalf("row 0 expected non-nil ChangeRequest: %+v", rows[0])
		}
		cr0 := rows[0].ChangeRequest
		if cr0.ID != "cr_1" || cr0.CredentialID != "crd_1" || !cr0.Reason.Valid || cr0.Reason.String != "fix name" ||
			len(cr0.Tags) != 2 || cr0.Tags[0] != "urgent" || cr0.Tags[1] != "v2" ||
			!cr0.CreateTime.Equal(now) || cr0.Attempts != 3 || !cr0.Urgent ||
			string(cr0.Payload) != "{\"k\":\"v\"}" || !cr0.OptMeta.Valid || string(cr0.OptMeta.RawMessage) != "{\"m\":1}" ||
			!bytes.Equal(cr0.RawBytes, []byte{0xde, 0xad}) || cr0.Status != ReviewStatusApproved ||
			!cr0.OptStatus.Valid || cr0.OptStatus.ReviewStatus != ReviewStatusPending {
			t.Fatalf("row 0 unexpected ChangeRequest: %+v", cr0)
		}

		// Row 1: matched row with nullable fields NULL
		if rows[1].Credential.ID != "crd_2" || rows[1].ChangeRequest == nil {
			t.Fatalf("row 1 expected non-nil ChangeRequest: %+v", rows[1])
		}
		cr1 := rows[1].ChangeRequest
		if cr1.ID != "cr_2" || cr1.Reason.Valid || cr1.OptMeta.Valid || cr1.OptStatus.Valid || cr1.Status != ReviewStatusPending {
			t.Fatalf("row 1 unexpected ChangeRequest: %+v", cr1)
		}

		// Row 2: unmatched LEFT JOIN row -> ChangeRequest MUST be nil!
		if rows[2].Credential.ID != "crd_3" || rows[2].Credential.RecipientEmail != "carol@example.com" {
			t.Fatalf("row 2 unexpected Credential: %+v", rows[2].Credential)
		}
		if rows[2].ChangeRequest != nil {
			t.Fatalf("row 2 expected nil ChangeRequest on unmatched LEFT JOIN, got %+v", rows[2].ChangeRequest)
		}
	}

	// 3. -- dynamic: select partial column scan with LEFT JOIN embed (subset of cr columns).
	{
		drv.nextRows = [][]driver.Value{
			{"crd_1", "cr_1", "{a,b}"},
			{"crd_2", nil, nil},
		}
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(context.Background(), ListLeftEmbedParams{
			Select: []ListLeftEmbedColumn{f.C.ID, f.Cr.ID, f.Cr.Tags},
			Filter: f.True(),
		})
		if err != nil {
			t.Fatalf("ListLeftEmbed partial select failed: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(drv.muLastSQL), "SELECT c.id, cr.id, cr.tags") {
			t.Fatalf("unexpected partial SELECT SQL:\n%s", drv.muLastSQL)
		}
		if len(rows) != 2 {
			t.Fatalf("expected 2 rows, got %d", len(rows))
		}
		if rows[0].Credential.ID != "crd_1" || rows[0].ChangeRequest == nil || rows[0].ChangeRequest.ID != "cr_1" || len(rows[0].ChangeRequest.Tags) != 2 {
			t.Fatalf("partial row 0 mismatch: %+v", rows[0])
		}
		if rows[1].Credential.ID != "crd_2" || rows[1].ChangeRequest != nil {
			t.Fatalf("partial row 1 expected nil ChangeRequest: %+v", rows[1])
		}
	}

	// 4. -- dynamic: select selecting ONLY left-table columns (no cr columns selected -> ChangeRequest stays nil).
	{
		drv.nextRows = [][]driver.Value{
			{"crd_1", "alice@example.com"},
		}
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(context.Background(), ListLeftEmbedParams{
			Select: []ListLeftEmbedColumn{f.C.ID, f.C.RecipientEmail},
			Filter: f.True(),
		})
		if err != nil {
			t.Fatalf("ListLeftEmbed left-only select failed: %v", err)
		}
		if len(rows) != 1 || rows[0].Credential.ID != "crd_1" || rows[0].Credential.RecipientEmail != "alice@example.com" || rows[0].ChangeRequest != nil {
			t.Fatalf("left-only select mismatch: %+v", rows)
		}
	}

	// 5. Generic single-column helper on LEFT JOIN embed columns (handles NULL cleanly, including text[] via pq.Array!).
	{
		drv.nextRows = [][]driver.Value{{"cr_1"}, {nil}}
		f := ListLeftEmbedFields
		ids, err := ListLeftEmbedCol(context.Background(), q, ListLeftEmbedParams{Filter: f.True()}, f.Cr.ID)
		if err != nil {
			t.Fatalf("ListLeftEmbedCol(f.Cr.ID) failed: %v", err)
		}
		if len(ids) != 2 || !ids[0].Valid || ids[0].String != "cr_1" || ids[1].Valid {
			t.Fatalf("unexpected ListLeftEmbedCol(f.Cr.ID): %+v", ids)
		}

		drv.nextRows = [][]driver.Value{{"{a,b}"}, {nil}}
		tags, err := ListLeftEmbedCol(context.Background(), q, ListLeftEmbedParams{Filter: f.True()}, f.Cr.Tags)
		if err != nil {
			t.Fatalf("ListLeftEmbedCol(f.Cr.Tags) failed: %v", err)
		}
		if len(tags) != 2 || len(tags[0]) != 2 || tags[0][0] != "a" || tags[1] != nil {
			t.Fatalf("unexpected ListLeftEmbedCol(f.Cr.Tags): %+v", tags)
		}
	}

	// 6. :one LEFT JOIN embed (matched vs unmatched).
	{
		f := GetCredentialWithLeftEmbedFields
		drv.nextRows = [][]driver.Value{
			{"crd_1", "acc_1", "a@b.com", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil},
		}
		row, err := q.GetCredentialWithLeftEmbed(context.Background(), GetCredentialWithLeftEmbedParams{
			ID:     "crd_1",
			Filter: f.True(),
		})
		if err != nil {
			t.Fatalf("GetCredentialWithLeftEmbed unmatched failed: %v", err)
		}
		if row.Credential.ID != "crd_1" || row.ChangeRequest != nil {
			t.Fatalf("expected nil ChangeRequest on :one unmatched, got %+v", row)
		}
	}

	// 7. Double LEFT JOIN repeated embed: one matched + one NULL, and vice-versa.
	{
		drv.nextRows = [][]driver.Value{
			{
				"crd_1", "acc_1", "a@b.com",
				"cr_first", "crd_1", nil, "{}", now, int64(1), false, []byte("{}"), nil, []byte{}, "pending", nil,
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			},
			{
				"crd_2", "acc_1", "b@b.com",
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
				"cr_second", "crd_2", nil, "{x}", now, int64(2), true, []byte("{}"), nil, []byte{}, "approved", nil,
			},
		}
		f := ListDoubleLeftEmbedFields
		rows, err := q.ListDoubleLeftEmbed(context.Background(), ListDoubleLeftEmbedParams{Filter: f.True()})
		if err != nil {
			t.Fatalf("ListDoubleLeftEmbed failed: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("expected 2 rows, got %d", len(rows))
		}
		if rows[0].ChangeRequest == nil || rows[0].ChangeRequest.ID != "cr_first" || rows[0].ChangeRequest_2 != nil {
			t.Fatalf("double embed row 0 mismatch: %+v", rows[0])
		}
		if rows[1].ChangeRequest != nil || rows[1].ChangeRequest_2 == nil || rows[1].ChangeRequest_2.ID != "cr_second" {
			t.Fatalf("double embed row 1 mismatch: %+v", rows[1])
		}
	}

	// 8. RIGHT JOIN embed: Account is *Account (nil when unmatched, populated when matched).
	{
		drv.nextRows = [][]driver.Value{
			{nil, nil, "crd_orphan", "acc_missing", "orphan@example.com"},
			{"acc_1", "Acme", "crd_1", "acc_1", "alice@example.com"},
		}
		f := ListRightEmbedFields
		rows, err := q.ListRightEmbed(context.Background(), ListRightEmbedParams{Filter: f.True()})
		if err != nil {
			t.Fatalf("ListRightEmbed failed: %v", err)
		}
		if len(rows) != 2 || rows[0].Account != nil || rows[0].Credential.ID != "crd_orphan" ||
			rows[1].Account == nil || rows[1].Account.OrgName != "Acme" {
			t.Fatalf("ListRightEmbed mismatch: %+v", rows)
		}
	}
}
`
}

func embedPGXE2ETestCode(pointers bool) string {
	reasonCheck := "!cr0.Reason.Valid || cr0.Reason.String != \"fix name\""
	reasonNullCheck := "cr1.Reason.Valid"
	colCheck := "!ids[0].Valid || ids[0].String != \"cr_1\" || ids[1].Valid"
	if pointers {
		reasonCheck = "cr0.Reason == nil || *cr0.Reason != \"fix name\""
		reasonNullCheck = "cr1.Reason != nil"
		colCheck = "ids[0] == nil || *ids[0] != \"cr_1\" || ids[1] != nil"
	}

	return `package db

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

func scanPGXValue(dst, src any) error {
	switch d := dst.(type) {
	case *string:
		if src == nil {
			return fmt.Errorf("cannot scan NULL into *string")
		}
		*d = src.(string)
	case **string:
		if src == nil {
			*d = nil
		} else {
			v := src.(string)
			*d = &v
		}
	case *int64:
		if src == nil {
			return fmt.Errorf("cannot scan NULL into *int64")
		}
		*d = src.(int64)
	case **int64:
		if src == nil {
			*d = nil
		} else {
			v := src.(int64)
			*d = &v
		}
	case *bool:
		if src == nil {
			return fmt.Errorf("cannot scan NULL into *bool")
		}
		*d = src.(bool)
	case **bool:
		if src == nil {
			*d = nil
		} else {
			v := src.(bool)
			*d = &v
		}
	case *[]string:
		if src == nil {
			*d = nil
		} else {
			*d = src.([]string)
		}
	case *[]byte:
		if src == nil {
			*d = nil
		} else {
			*d = src.([]byte)
		}
	case *pgtype.Text:
		if src == nil {
			*d = pgtype.Text{}
		} else {
			*d = pgtype.Text{String: src.(string), Valid: true}
		}
	case *pgtype.Timestamptz:
		if src == nil {
			*d = pgtype.Timestamptz{}
		} else {
			*d = pgtype.Timestamptz{Time: src.(time.Time), Valid: true}
		}
	case *ReviewStatus:
		if src == nil {
			return fmt.Errorf("cannot scan NULL into *ReviewStatus")
		}
		*d = ReviewStatus(src.(string))
	case **ReviewStatus:
		if src == nil {
			*d = nil
		} else {
			v := ReviewStatus(src.(string))
			*d = &v
		}
	case *NullReviewStatus:
		if src == nil {
			*d = NullReviewStatus{}
		} else {
			*d = NullReviewStatus{ReviewStatus: ReviewStatus(src.(string)), Valid: true}
		}
	default:
		return fmt.Errorf("unsupported fake pgx scan dest %T", dst)
	}
	return nil
}

type fakePGXRow struct{ vals []any }

func (r fakePGXRow) Scan(dest ...any) error {
	if len(dest) != len(r.vals) {
		return fmt.Errorf("scan dest len %d != row len %d", len(dest), len(r.vals))
	}
	for i := range dest {
		if err := scanPGXValue(dest[i], r.vals[i]); err != nil {
			return err
		}
	}
	return nil
}

type fakePGXRows struct {
	pgx.Rows
	data [][]any
	idx  int
}

func (r *fakePGXRows) Close()     {}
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
	if len(dest) != len(row) {
		return fmt.Errorf("scan dest len %d != row len %d", len(dest), len(row))
	}
	for i := range dest {
		if err := scanPGXValue(dest[i], row[i]); err != nil {
			return err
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
	return pgconn.CommandTag{}, nil
}
func (f *fakePGXDB) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	f.lastSQL, f.lastArgs = sql, args
	return &fakePGXRows{data: f.rows}, nil
}
func (f *fakePGXDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	f.lastSQL, f.lastArgs = sql, args
	return fakePGXRow{vals: f.rows[0]}
}

func TestEmbedPGXRuntime(t *testing.T) {
	db := &fakePGXDB{}
	q := New(db)
	now := time.Date(2026, 6, 15, 10, 30, 0, 0, time.UTC)

	// 1. INNER JOIN: SELECT sqlc.embed(a), sqlc.embed(c)
	{
		db.rows = [][]any{
			{"acc_1", "Acme Corp", "crd_1", "acc_1", "alice@example.com"},
		}
		f := ListInnerEmbedFields
		rows, err := q.ListInnerEmbed(context.Background(), ListInnerEmbedParams{
			Filter: f.A.ID.Eq("acc_1"),
		})
		if err != nil {
			t.Fatalf("ListInnerEmbed failed: %v", err)
		}
		if len(rows) != 1 || rows[0].Account.OrgName != "Acme Corp" || rows[0].Credential.RecipientEmail != "alice@example.com" {
			t.Fatalf("unexpected ListInnerEmbed rows: %+v", rows)
		}
	}

	// 2. LEFT JOIN full scan: matched + matched-with-nulls + unmatched (nil ChangeRequest).
	{
		db.rows = [][]any{
			{
				"crd_1", "acc_1", "alice@example.com",
				"cr_1", "crd_1", "fix name", []string{"urgent", "v2"}, now, int64(3), true,
				[]byte("{\"k\":\"v\"}"), []byte("{\"m\":1}"), []byte{0xde, 0xad}, "approved", "pending",
			},
			{
				"crd_2", "acc_1", "bob@example.com",
				"cr_2", "crd_2", nil, []string{}, now, int64(0), false,
				[]byte("{}"), nil, []byte{}, "pending", nil,
			},
			{
				"crd_3", "acc_1", "carol@example.com",
				nil, nil, nil, nil, nil, nil, nil,
				nil, nil, nil, nil, nil,
			},
		}
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(context.Background(), ListLeftEmbedParams{
			Filter:  f.True(),
			OrderBy: []ListLeftEmbedOrder{f.C.ID.Asc()},
		})
		if err != nil {
			t.Fatalf("ListLeftEmbed failed: %v", err)
		}
		if len(rows) != 3 {
			t.Fatalf("expected 3 rows, got %d", len(rows))
		}
		if rows[0].ChangeRequest == nil {
			t.Fatalf("row 0 expected non-nil ChangeRequest")
		}
		cr0 := rows[0].ChangeRequest
		if cr0.ID != "cr_1" || cr0.CredentialID != "crd_1" || ` + reasonCheck + ` ||
			len(cr0.Tags) != 2 || !cr0.CreateTime.Valid || !cr0.CreateTime.Time.Equal(now) ||
			cr0.Attempts != 3 || !cr0.Urgent || string(cr0.Payload) != "{\"k\":\"v\"}" ||
			!bytes.Equal(cr0.RawBytes, []byte{0xde, 0xad}) || cr0.Status != ReviewStatusApproved {
			t.Fatalf("row 0 unexpected ChangeRequest: %+v", cr0)
		}

		if rows[1].ChangeRequest == nil {
			t.Fatalf("row 1 expected non-nil ChangeRequest")
		}
		cr1 := rows[1].ChangeRequest
		if cr1.ID != "cr_2" || ` + reasonNullCheck + ` || cr1.OptMeta != nil {
			t.Fatalf("row 1 unexpected ChangeRequest: %+v", cr1)
		}

		if rows[2].Credential.ID != "crd_3" || rows[2].ChangeRequest != nil {
			t.Fatalf("row 2 expected nil ChangeRequest, got %+v", rows[2])
		}
	}

	// 3. -- dynamic: select partial scan with LEFT JOIN embed.
	{
		db.rows = [][]any{
			{"crd_1", "cr_1", []string{"a", "b"}},
			{"crd_2", nil, nil},
		}
		f := ListLeftEmbedFields
		rows, err := q.ListLeftEmbed(context.Background(), ListLeftEmbedParams{
			Select: []ListLeftEmbedColumn{f.C.ID, f.Cr.ID, f.Cr.Tags},
			Filter: f.True(),
		})
		if err != nil {
			t.Fatalf("ListLeftEmbed partial select failed: %v", err)
		}
		if !strings.HasPrefix(strings.TrimSpace(db.lastSQL), "SELECT c.id, cr.id, cr.tags") {
			t.Fatalf("unexpected partial SELECT SQL:\n%s", db.lastSQL)
		}
		if len(rows) != 2 || rows[0].ChangeRequest == nil || rows[0].ChangeRequest.ID != "cr_1" || len(rows[0].ChangeRequest.Tags) != 2 || rows[1].ChangeRequest != nil {
			t.Fatalf("partial select mismatch: %+v", rows)
		}
	}

	// 4. Single-column generic helper on nullable embed columns (scalar and array).
	{
		db.rows = [][]any{{"cr_1"}, {nil}}
		f := ListLeftEmbedFields
		ids, err := ListLeftEmbedCol(context.Background(), q, ListLeftEmbedParams{Filter: f.True()}, f.Cr.ID)
		if err != nil {
			t.Fatalf("ListLeftEmbedCol(f.Cr.ID) failed: %v", err)
		}
		if len(ids) != 2 || ` + colCheck + ` {
			t.Fatalf("unexpected ListLeftEmbedCol(f.Cr.ID): %+v", ids)
		}

		db.rows = [][]any{{[]string{"a", "b"}}, {nil}}
		tags, err := ListLeftEmbedCol(context.Background(), q, ListLeftEmbedParams{Filter: f.True()}, f.Cr.Tags)
		if err != nil {
			t.Fatalf("ListLeftEmbedCol(f.Cr.Tags) failed: %v", err)
		}
		if len(tags) != 2 || len(tags[0]) != 2 || tags[0][0] != "a" || tags[1] != nil {
			t.Fatalf("unexpected ListLeftEmbedCol(f.Cr.Tags): %+v", tags)
		}
	}

	// 5. :one LEFT JOIN embed unmatched -> ChangeRequest == nil.
	{
		db.rows = [][]any{
			{"crd_1", "acc_1", "a@b.com", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil},
		}
		row, err := q.GetCredentialWithLeftEmbed(context.Background(), GetCredentialWithLeftEmbedParams{
			ID:     "crd_1",
			Filter: GetCredentialWithLeftEmbedFields.True(),
		})
		if err != nil {
			t.Fatalf("GetCredentialWithLeftEmbed failed: %v", err)
		}
		if row.Credential.ID != "crd_1" || row.ChangeRequest != nil {
			t.Fatalf("expected nil ChangeRequest, got %+v", row)
		}
	}

	// 6. Double LEFT JOIN repeated embed.
	{
		db.rows = [][]any{
			{
				"crd_1", "acc_1", "a@b.com",
				"cr_first", "crd_1", nil, []string{}, now, int64(1), false, []byte("{}"), nil, []byte{}, "pending", nil,
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
			},
			{
				"crd_2", "acc_1", "b@b.com",
				nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil,
				"cr_second", "crd_2", nil, []string{"x"}, now, int64(2), true, []byte("{}"), nil, []byte{}, "approved", nil,
			},
		}
		rows, err := q.ListDoubleLeftEmbed(context.Background(), ListDoubleLeftEmbedParams{Filter: ListDoubleLeftEmbedFields.True()})
		if err != nil {
			t.Fatalf("ListDoubleLeftEmbed failed: %v", err)
		}
		if len(rows) != 2 || rows[0].ChangeRequest == nil || rows[0].ChangeRequest.ID != "cr_first" || rows[0].ChangeRequest_2 != nil ||
			rows[1].ChangeRequest != nil || rows[1].ChangeRequest_2 == nil || rows[1].ChangeRequest_2.ID != "cr_second" {
			t.Fatalf("double embed mismatch: %+v", rows)
		}
	}

	// 7. RIGHT JOIN embed.
	{
		db.rows = [][]any{
			{nil, nil, "crd_orphan", "acc_missing", "orphan@example.com"},
			{"acc_1", "Acme", "crd_1", "acc_1", "alice@example.com"},
		}
		rows, err := q.ListRightEmbed(context.Background(), ListRightEmbedParams{Filter: ListRightEmbedFields.True()})
		if err != nil {
			t.Fatalf("ListRightEmbed failed: %v", err)
		}
		if len(rows) != 2 || rows[0].Account != nil || rows[1].Account == nil || rows[1].Account.OrgName != "Acme" {
			t.Fatalf("ListRightEmbed mismatch: %+v", rows)
		}
	}
}
`
}

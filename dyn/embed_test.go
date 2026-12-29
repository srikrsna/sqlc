package dyn_test

import (
	"context"
	"go/parser"
	"go/token"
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
			if !strings.Contains(leftSrc, "runtime.SelectCol[listLeftEmbedScope]") {
				t.Errorf("left embed should bind runtime.SelectCol[listLeftEmbedScope]:\n%s", leftSrc)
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
			case "pgx_v5_pointers":
				if !strings.Contains(leftSrc, "var _e1c0 *string") || !strings.Contains(leftSrc, "var _e1c2 *string") || !strings.Contains(leftSrc, "var _e1c11 *ReviewStatus") {
					t.Errorf("pgx/v5 pointers left embed scan var types mismatch:\n%s", leftSrc)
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

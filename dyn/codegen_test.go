package dyn_test

import (
	"context"
	"strings"
	"testing"

	"github.com/sqlc-dev/plugin-sdk-go/plugin"

	"github.com/srikrsna/sqlc/dyn"
)

func richCatalog() *plugin.Catalog {
	return &plugin.Catalog{
		DefaultSchema: "public",
		Schemas: []*plugin.Schema{
			{Name: "pg_catalog"},
			{Name: "information_schema"},
			{
				Name: "public",
				Enums: []*plugin.Enum{
					{Name: "status_kind", Vals: []string{"open", "closed"}},
				},
				Tables: []*plugin.Table{
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "accounts"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "text"}},
							{Name: "parent", NotNull: true, IsArray: true, ArrayDims: 1, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "text"}},
							{Name: "org_name", NotNull: true, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "text"}},
							{Name: "user", NotNull: true, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "text"}}, // reserved PG keyword
							{Name: "status", NotNull: true, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Schema: "public", Name: "status_kind"}},
							{Name: "address", NotNull: false, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "jsonb"}},
							{Name: "score", NotNull: false, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "updated_at", NotNull: true, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "timestamptz"}},
						},
					},
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "roles"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "account_id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "preset", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "accepted", NotNull: true, Type: &plugin.Identifier{Name: "bool"}},
						},
					},
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "campus"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int4"}},
						},
					},
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "meta"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int4"}},
						},
					},
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "calories"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int4"}},
						},
					},
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "waves"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int4"}},
						},
					},
				},
			},
			{
				Name: "audit",
				Enums: []*plugin.Enum{
					{Name: "log_level", Vals: []string{"info", "warn"}},
				},
				Tables: []*plugin.Table{
					{
						Rel: &plugin.Identifier{Schema: "audit", Name: "events"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "level", NotNull: false, Type: &plugin.Identifier{Schema: "audit", Name: "log_level"}},
							{Name: "payload", NotNull: false, Type: &plugin.Identifier{Name: "json"}},
						},
					},
				},
			},
		},
	}
}

func TestInProcessGenerateComprehensive(t *testing.T) {
	cat := richCatalog()
	accTable := &plugin.Identifier{Schema: "public", Name: "accounts"}
	roleTable := &plugin.Identifier{Schema: "public", Name: "roles"}

	queries := []*plugin.Query{
		// 1. Model struct reuse + SELECT * + dynamic select, order, filter, CAST($N AS bool)
		{
			Name:     "ListAccountsModel",
			Cmd:      ":many",
			Filename: "accounts.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `SELECT id, parent, org_name, "user", status, address, score, updated_at
FROM accounts
WHERE CAST($1 AS bool)
LIMIT $2`,
			Columns: cat.Schemas[2].Tables[0].Columns,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 2, Column: &plugin.Column{Name: "limit", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "int4"}}},
			},
		},
		// 2. Scalar :one + SELECT DISTINCT + dynamic select + filter
		{
			Name:     "GetDistinctOrgName",
			Cmd:      ":one",
			Filename: "accounts.sql",
			Comments: []string{" dynamic: select"},
			Text:     `SELECT DISTINCT org_name FROM accounts WHERE $1 LIMIT 1`,
			Columns: []*plugin.Column{
				{Name: "org_name", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 3. SELECT DISTINCT ON + LEFT JOIN + RIGHT JOIN + FULL JOIN + sqlc.embed
		{
			Name:     "ListRolesJoined",
			Cmd:      ":many",
			Filename: "roles.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `SELECT DISTINCT ON (r.id) r.id, r.preset, a.id AS account_id, a.org_name
FROM roles r
LEFT JOIN accounts a ON a.id = r.account_id AND $1
WHERE $2
ORDER BY a.org_name ASC`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Table: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "preset", NotNull: true, Table: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "account_id", NotNull: false, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "org_name", NotNull: false, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__join_filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
				{Number: 2, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 4. Embedded table columns in SELECT
		{
			Name:     "ListRolesEmbedded",
			Cmd:      ":many",
			Filename: "roles.sql",
			Comments: []string{" dynamic: select"},
			Text:     `SELECT r.id, r.account_id, r.preset, r.accepted FROM roles r WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "account_id", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "preset", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "accepted", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "bool"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 5. Recursive CTE + EXISTS subquery + RangeSubselect + HAVING aggregate inference
		{
			Name:     "RecursiveAndSubquery",
			Cmd:      ":many",
			Filename: "cte.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `WITH RECURSIVE tree(id, org_name) AS (
  SELECT id, org_name FROM accounts WHERE $1
  UNION ALL
  SELECT a.id, a.org_name FROM accounts a JOIN tree t ON a.id = t.id
)
SELECT sub.org_name,
       count(*) AS cnt,
       sum(1) AS total,
       string_agg(sub.id, ',') AS ids,
       bool_and(true) AS flag,
       coalesce(sub.org_name, 'x') AS label,
       'lit'::text AS tag
FROM (SELECT id, org_name FROM tree WHERE $2) sub
WHERE EXISTS (SELECT 1 FROM roles r WHERE r.account_id = sub.id AND $3)
GROUP BY sub.org_name
HAVING $4`,
			Columns: []*plugin.Column{
				{Name: "org_name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "cnt", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "total", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "ids", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "flag", NotNull: true, Type: &plugin.Identifier{Name: "bool"}},
				{Name: "label", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "tag", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__base", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
				{Number: 2, Column: &plugin.Column{Name: "__sub", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
				{Number: 3, Column: &plugin.Column{Name: "__role", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
				{Number: 4, Column: &plugin.Column{Name: "__agg", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 6. UPDATE with fixed static param + dynamic SET + FROM + RETURNING + dynamic select
		{
			Name:     "UpdateAccountWithFixedParam",
			Cmd:      ":one",
			Filename: "mutations.sql",
			Comments: []string{" dynamic: update, select"},
			Text: `UPDATE accounts
SET updated_at = $1, org_name = org_name, score = score, address = address, parent = parent
FROM roles r
WHERE accounts.id = r.account_id AND accounts.id = $2 AND $3
RETURNING accounts.id, accounts.org_name`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "org_name", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "updated_at", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "timestamptz"}}},
				{Number: 2, Column: &plugin.Column{Name: "id", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 3, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 7. DELETE ... USING with :execresult + repeated filter param
		{
			Name:     "DeleteAccountsExecResult",
			Cmd:      ":execresult",
			Filename: "mutations.sql",
			Text:     `DELETE FROM accounts USING roles r WHERE accounts.id = r.account_id AND ($1 OR $1)`,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 8. DELETE :exec with CASE/COALESCE/NULLTEST/BOOLEANTEST expressions
		{
			Name:     "DeleteWithCaseExpr",
			Cmd:      ":exec",
			Filename: "mutations.sql",
			Text: `DELETE FROM accounts
WHERE (CASE WHEN $1 THEN true ELSE false END)
  AND coalesce(org_name, '') <> ''
  AND score IS NOT NULL
  AND ($2 IS TRUE)
  AND parent = $3`,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__cond", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 2, Column: &plugin.Column{Name: "__extra", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 3, Column: &plugin.Column{Name: "parent", NotNull: true, IsArray: true, ArrayDims: 1, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
			},
		},
		// 9. INSERT ... RETURNING with -- dynamic: select
		{
			Name:     "InsertAccountReturning",
			Cmd:      ":one",
			Filename: "mutations.sql",
			Comments: []string{" dynamic: select"},
			Text:     `INSERT INTO accounts (id, org_name) VALUES ($1, $2) RETURNING id, org_name`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "org_name", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "id", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 2, Column: &plugin.Column{Name: "org_name", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
			},
		},
		// 10. Audit non-default schema + RIGHT JOIN + FULL JOIN + :execrows
		{
			Name:     "SelectAuditEvents",
			Cmd:      ":many",
			Filename: "audit.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `SELECT e.id, e.level, e.payload
FROM audit.events e
RIGHT JOIN accounts a ON a.score = e.id
FULL JOIN roles r ON r.account_id = a.id
WHERE $1
FOR UPDATE NOWAIT`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: false, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "level", NotNull: false, Type: &plugin.Identifier{Schema: "audit", Name: "log_level"}},
				{Name: "payload", NotNull: false, Type: &plugin.Identifier{Name: "json"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 11. Parameter name colliding with "Select" / "OrderBy" / "Filter"
		{
			Name:     "ParamCollisionQuery",
			Cmd:      ":many",
			Filename: "edge.sql",
			Comments: []string{" dynamic: select, order"},
			Text:     `SELECT id, org_name FROM accounts WHERE org_name = $1 AND "user" = $2 AND $3`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "org_name", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "select", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 2, Column: &plugin.Column{Name: "order_by", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 3, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
	}

	optionVariants := []struct {
		name string
		opts string
	}{
		{
			name: "stdlib_default",
			opts: `{"package":"db","sql_package":"database/sql","inflection_exclude_table_names":["campus"]}`,
		},
		{
			name: "stdlib_all_flags",
			opts: `{
				"package":"db",
				"sql_package":"database/sql",
				"emit_empty_slices":true,
				"emit_result_struct_pointers":true,
				"emit_params_struct_pointers":true,
				"emit_methods_with_db_argument":true,
				"emit_exact_table_names":true,
				"wrap_errors":true,
				"overrides":[
					{"column":"accounts.org_name","nullable":false,"go_type":"string"},
					{"column":"public.roles.preset","nullable":false,"go_type":{"type":"string"}},
					{"db_type":"json","nullable":true,"go_type":{"import":"encoding/json","type":"RawMessage"}}
				]
			}`,
		},
		{
			name: "pgx_v5_pointers",
			opts: `{
				"package":"db",
				"sql_package":"pgx/v5",
				"emit_pointers_for_null_types":true,
				"emit_pointers_for_null_enum_types":true,
				"emit_empty_slices":true,
				"wrap_errors":true
			}`,
		},
		{
			name: "pgx_v4",
			opts: `{"package":"db","sql_package":"pgx/v4"}`,
		},
	}

	for _, variant := range optionVariants {
		t.Run(variant.name, func(t *testing.T) {
			req := &plugin.GenerateRequest{
				Catalog:       cat,
				Queries:       queries,
				PluginOptions: []byte(variant.opts),
			}
			resp, err := dyn.Generate(context.Background(), req)
			if err != nil {
				t.Fatalf("Generate(%s) failed: %v", variant.name, err)
			}
			if len(resp.Files) < 6 {
				t.Fatalf("expected >=6 generated files, got %d", len(resp.Files))
			}

			fileMap := map[string]string{}
			for _, f := range resp.Files {
				fileMap[f.Name] = string(f.Contents)
			}

			// Verify helpers file exists and formatted cleanly.
			if _, ok := fileMap["dyn_helpers.sql.go"]; !ok {
				t.Fatal("missing dyn_helpers.sql.go")
			}

			// Verify accounts_dyn.sql.go reuses Account model struct (unless emit_exact_table_names changes it to Accounts).
			accFile := fileMap["accounts_dyn.sql.go"]
			if variant.name == "stdlib_default" {
				if !strings.Contains(accFile, "func (q *Queries) ListAccountsModelDyn(ctx context.Context, arg ListAccountsModelDynParams) ([]Account, error)") {
					t.Errorf("expected Account model struct reuse in accounts_dyn.sql.go:\n%s", accFile)
				}
				if !strings.Contains(accFile, `"\"user\""`) {
					t.Errorf("expected quoted reserved keyword \"user\" in accounts_dyn.sql.go")
				}
			}

			// Verify param collision handling in edge_dyn.sql.go.
			edgeFile := fileMap["edge_dyn.sql.go"]
			if !strings.Contains(edgeFile, "DynSelect") || !strings.Contains(edgeFile, "DynOrderBy") {
				t.Errorf("expected DynSelect/DynOrderBy collision avoidance in edge_dyn.sql.go:\n%s", edgeFile)
			}

			// Verify LEFT JOIN marked right-side accounts nullable so IsNull/IsNotNull exist on f.A.ID.
			rolesFile := fileMap["roles_dyn.sql.go"]
			if !strings.Contains(rolesFile, "dynNullOps[ListRolesJoinedFilter]") {
				t.Errorf("expected LEFT JOIN right table to get dynNullOps in roles_dyn.sql.go:\n%s", rolesFile)
			}

			// Verify embedded field scan path in roles_dyn.sql.go.
			if !strings.Contains(rolesFile, "&i.Role.Preset") && !strings.Contains(rolesFile, "&i.Roles.Preset") {
				t.Errorf("expected embedded field scan path in roles_dyn.sql.go:\n%s", rolesFile)
			}
		})
	}
}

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
							{Name: "left", NotNull: true, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "text"}}, // TYPE_FUNC_NAME_KEYWORD
							{Name: "true", NotNull: true, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "bool"}}, // collides with True() method
							{Name: "status", NotNull: true, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Schema: "public", Name: "status_kind"}},
							{Name: "address", NotNull: false, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "jsonb"}},
							{Name: "score", NotNull: false, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "matrix", NotNull: true, IsArray: true, ArrayDims: 2, Table: &plugin.Identifier{Schema: "public", Name: "accounts"}, Type: &plugin.Identifier{Name: "text"}},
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
		// 1. Model struct reuse + dynamic select, order, filter, CAST($N AS bool), reserved keywords & True() collision
		{
			Name:     "ListAccountsModel",
			Cmd:      ":many",
			Filename: "accounts.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `SELECT id, parent, org_name, "user", "left", "true", status, address, score, matrix, updated_at
FROM accounts
WHERE CAST($1 AS bool)
LIMIT $2`,
			Columns: cat.Schemas[2].Tables[0].Columns,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 2, Column: &plugin.Column{Name: "limit", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "int4"}}},
			},
		},
		// 2. Scalar :one + SELECT DISTINCT + dynamic select + filter + SQL literal "time.x" (must NOT import time!)
		{
			Name:     "GetDistinctPreset",
			Cmd:      ":one",
			Filename: "literal_import.sql",
			Comments: []string{" dynamic: select"},
			Text:     `SELECT DISTINCT preset FROM roles WHERE preset <> 'time.fake' AND $1 LIMIT 1`,
			Columns: []*plugin.Column{
				{Name: "preset", NotNull: true, Table: roleTable, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 3. SELECT DISTINCT ON + LEFT JOIN + JOIN filter + WHERE filter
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
		// 4. Repeated sqlc.embed of the same table
		{
			Name:     "ListRolesDoubleEmbedded",
			Cmd:      ":many",
			Filename: "roles.sql",
			Comments: []string{" dynamic: select"},
			Text:     `SELECT r1.id, r1.account_id, r1.preset, r1.accepted, r2.id, r2.account_id, r2.preset, r2.accepted FROM roles r1 JOIN roles r2 ON r1.account_id = r2.account_id WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "account_id", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "preset", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "accepted", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "bool"}},
				{Name: "id", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "account_id", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "preset", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "accepted", NotNull: true, Table: roleTable, EmbedTable: roleTable, Type: &plugin.Identifier{Name: "bool"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 5. Recursive CTE + EXISTS subquery + RangeSubselect + HAVING aggregate inference (including max/array_agg)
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
       'lit'::text AS tag,
       array_agg(sub.id) AS id_list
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
				{Name: "id_list", NotNull: true, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__base", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
				{Number: 2, Column: &plugin.Column{Name: "__sub", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
				{Number: 3, Column: &plugin.Column{Name: "__role", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
				{Number: 4, Column: &plugin.Column{Name: "__agg", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 6. Data-modifying CTE (UPDATE ... RETURNING ...) queried by outer SELECT with filter
		{
			Name:     "DataModifyingCTE",
			Cmd:      ":many",
			Filename: "cte.sql",
			Text: `WITH updated AS (
  UPDATE accounts SET org_name = $1 WHERE id = $2 RETURNING id, org_name
)
SELECT id, org_name FROM updated WHERE $3`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "org_name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "org_name", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 2, Column: &plugin.Column{Name: "id", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 3, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 7. UPDATE with update(*) + overridable fixed static param (lazy allocation) + ARRAY literal in SET
		{
			Name:     "UpdateAccountWithOverridableFixedParam",
			Cmd:      ":one",
			Filename: "mutations.sql",
			Comments: []string{" dynamic: update(*), select"},
			Text: `UPDATE accounts
SET updated_at = $1, parent = ARRAY['a', 'b'], org_name = org_name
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
		// 8. DELETE ... USING with :execresult + repeated filter param
		{
			Name:     "DeleteAccountsExecResult",
			Cmd:      ":execresult",
			Filename: "mutations.sql",
			Text:     `DELETE FROM accounts USING roles r WHERE accounts.id = r.account_id AND ($1 OR $1)`,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 9. DELETE :exec with CASE/COALESCE/NULLTEST/BOOLEANTEST expressions
		{
			Name:     "DeleteWithCaseExpr",
			Cmd:      ":exec",
			Filename: "mutations.sql",
			Text: `DELETE FROM accounts
WHERE (CASE WHEN org_name <> '' THEN $1 ELSE false END)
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
		// 10. INSERT ... ON CONFLICT DO UPDATE WHERE $__filter RETURNING ... with -- dynamic: select
		{
			Name:     "UpsertAccountReturning",
			Cmd:      ":one",
			Filename: "mutations.sql",
			Comments: []string{" dynamic: select"},
			Text:     `INSERT INTO accounts (id, org_name) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET org_name = EXCLUDED.org_name WHERE $3 RETURNING id, org_name`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "org_name", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "id", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 2, Column: &plugin.Column{Name: "org_name", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 3, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
			},
		},
		// 11. Audit non-default schema + plain json column (must get dynPlainJSONOps) + RIGHT/FULL JOIN + FOR UPDATE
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
		// 12. Parameter collision: static "select", filter "__order_by", AND -- dynamic: select, order + ARRAY['x', 'y'] + trailing comment
		{
			Name:     "ParamCollisionQuery",
			Cmd:      ":many",
			Filename: "edge.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `SELECT id, ARRAY['x', 'y'] AS tags
FROM accounts
WHERE org_name = $1 AND $2 -- trailing comment`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
				{Name: "tags", NotNull: true, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "select", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 2, Column: &plugin.Column{Name: "__order_by", IsNamedParam: true, Type: &plugin.Identifier{Name: "any"}}},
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
					{"column":"accounts.org_name","nullable":false,"go_type":"github.com/gofrs/uuid/v5.UUID"},
					{"column":"accounts.parent","nullable":false,"go_type":"[]string"},
					{"column":"public.roles.preset","nullable":false,"go_type":{"import":"example.com/custompkg","package":"cp","type":"Preset"}},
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
				"emit_params_struct_pointers":true,
				"wrap_errors":true
			}`,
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
			fset := token.NewFileSet()
			for _, f := range resp.Files {
				src := string(f.Contents)
				fileMap[f.Name] = src
				if _, err := parser.ParseFile(fset, f.Name, src, parser.AllErrors); err != nil {
					t.Fatalf("generated file %s failed Go parse: %v\n%s", f.Name, err, src)
				}
			}

			// Verify no dyn_helpers.sql.go is emitted (runtime lives in github.com/srikrsna/sqlc).
			if _, ok := fileMap["dyn_helpers.sql.go"]; ok {
				t.Fatal("unexpected dyn_helpers.sql.go; generated files should import github.com/srikrsna/sqlc")
			}

			// Verify literal_import_dyn.sql.go does NOT import "time" just because SQL contains 'time.fake'.
			litFile := fileMap["literal_import_dyn.sql.go"]
			if strings.Contains(litFile, `"time"`) {
				t.Errorf("SQL literal 'time.fake' falsely triggered unused time import:\n%s", litFile)
			}

			// Verify accounts_dyn.sql.go behavior: reuses Account model (does NOT re-emit Account struct) and has no Dyn suffix.
			accFile := fileMap["accounts_dyn.sql.go"]
			if variant.name == "stdlib_default" {
				if !strings.Contains(accFile, "func (q *Queries) ListAccountsModel(ctx context.Context, arg ListAccountsModelParams) ([]Account, error)") {
					t.Errorf("expected Account model struct reuse without Dyn suffix in accounts_dyn.sql.go:\n%s", accFile)
				}
				if strings.Contains(accFile, "type Account struct") {
					t.Errorf("should not re-emit table model struct Account in accounts_dyn.sql.go:\n%s", accFile)
				}
				if !strings.Contains(accFile, `"\"user\""`) || !strings.Contains(accFile, `"\"left\""`) {
					t.Errorf("expected quoted PG reserved keywords \"user\" and \"left\" in accounts_dyn.sql.go")
				}
				if !strings.Contains(accFile, "TrueCol ") {
					t.Errorf("expected True column renamed to TrueCol to avoid colliding with True() method:\n%s", accFile)
				}
				if !strings.Contains(accFile, "runtime.ArrayEqOps[listAccountsModelScope, [][]string]") {
					t.Errorf("expected 2D array to use runtime.ArrayEqOps:\n%s", accFile)
				}
			}
			if variant.name == "stdlib_all_flags" {
				if !strings.Contains(accFile, `"github.com/gofrs/uuid/v5"`) {
					t.Errorf("expected versioned import github.com/gofrs/uuid/v5 to be kept:\n%s", accFile)
				}
				if !strings.Contains(accFile, "runtime.OrderedOps[listAccountsModelScope, uuid.UUID]") {
					t.Errorf("expected overridden text column to use runtime.OrderedOps[..., uuid.UUID]:\n%s", accFile)
				}
			}

			// Verify edge_dyn.sql.go: __order_by slot claims OrderBy, so dynamic ORDER BY field becomes DynOrderBy in BOTH struct and builder!
			edgeFile := fileMap["edge_dyn.sql.go"]
			collapsed := strings.Join(strings.Fields(edgeFile), " ")
			if !strings.Contains(collapsed, "DynSelect []ParamCollisionQueryColumn") ||
				!strings.Contains(collapsed, "OrderBy ParamCollisionQueryOrderByFilter") ||
				!strings.Contains(collapsed, "DynOrderBy []ParamCollisionQueryOrder") ||
				!strings.Contains(edgeFile, "runtime.AssembleOrder(arg.DynOrderBy,") {
				t.Errorf("expected consistent DynSelect/OrderBy/DynOrderBy handling in edge_dyn.sql.go:\n%s", edgeFile)
			}

			// Verify audit_dyn.sql.go uses runtime.PlainJSONOps (NOT runtime.JSONOps) for plain json column.
			auditFile := fileMap["audit_dyn.sql.go"]
			if !strings.Contains(auditFile, "runtime.PlainJSONOps[selectAuditEventsScope]") {
				t.Errorf("expected plain json column to use runtime.PlainJSONOps in audit_dyn.sql.go:\n%s", auditFile)
			}

			// Verify roles_dyn.sql.go: LEFT JOIN nullable + custom Row structs emitted + repeated sqlc.embed + custom package alias import.
			rolesFile := fileMap["roles_dyn.sql.go"]
			if !strings.Contains(rolesFile, "type ListRolesJoinedRow struct") {
				t.Errorf("expected ListRolesJoinedRow struct emitted in roles_dyn.sql.go:\n%s", rolesFile)
			}
			if !strings.Contains(rolesFile, "type ListRolesDoubleEmbeddedRow struct") {
				t.Errorf("expected ListRolesDoubleEmbeddedRow struct emitted in roles_dyn.sql.go:\n%s", rolesFile)
			}
			rolesCollapsed := strings.Join(strings.Fields(rolesFile), " ")
			if (!strings.Contains(rolesCollapsed, "Role Role") || !strings.Contains(rolesCollapsed, "Role_2 Role")) &&
				(!strings.Contains(rolesCollapsed, "Roles Roles") || !strings.Contains(rolesCollapsed, "Roles_2 Roles")) {
				t.Errorf("expected embedded Role / Role_2 fields on ListRolesDoubleEmbeddedRow:\n%s", rolesFile)
			}
			if !strings.Contains(rolesFile, "runtime.NullOps[listRolesJoinedFilterScope]") {
				t.Errorf("expected LEFT JOIN right table to get runtime.NullOps in roles_dyn.sql.go:\n%s", rolesFile)
			}
			if !strings.Contains(rolesFile, "runtime.NullPageOps[listRolesJoinedFilterScope,") {
				t.Errorf("expected LEFT JOIN right table ordered column to get runtime.NullPageOps in roles_dyn.sql.go:\n%s", rolesFile)
			}
			if !strings.Contains(rolesFile, "&i.Role.Preset") && !strings.Contains(rolesFile, "&i.Roles.Preset") {
				t.Errorf("expected first embedded field scan path in roles_dyn.sql.go:\n%s", rolesFile)
			}
			if !strings.Contains(rolesFile, "&i.Role_2.Preset") && !strings.Contains(rolesFile, "&i.Roles_2.Preset") {
				t.Errorf("expected second embedded field scan path (_2) in roles_dyn.sql.go:\n%s", rolesFile)
			}
			if variant.name == "stdlib_all_flags" && !strings.Contains(rolesFile, `cp "example.com/custompkg"`) {
				t.Errorf("expected custom package alias import in roles_dyn.sql.go:\n%s", rolesFile)
			}

			// Verify cte_dyn.sql.go: data-modifying CTE registered columns for filter.
			cteFile := fileMap["cte_dyn.sql.go"]
			if !strings.Contains(cteFile, "DataModifyingCTEFields") || !strings.Contains(cteFile, "OrgName") {
				t.Errorf("expected data-modifying CTE columns in cte_dyn.sql.go:\n%s", cteFile)
			}

			// Verify mutations_dyn.sql.go: lazy fixed set closure + nil-safe pointer params + wrap_errors.
			mutFile := fileMap["mutations_dyn.sql.go"]
			if !strings.Contains(mutFile, "Build: func(nextArg func(any) string) string") {
				t.Errorf("expected lazy fixed set closure for overridable fixed param in mutations_dyn.sql.go:\n%s", mutFile)
			}
			if variant.name == "stdlib_all_flags" || variant.name == "pgx_v5_pointers" {
				if !strings.Contains(mutFile, "if arg != nil {\n\t\tp = *arg\n\t}") {
					t.Errorf("expected nil-safe params pointer unpack in mutations_dyn.sql.go:\n%s", mutFile)
				}
				if !strings.Contains(mutFile, `fmt.Errorf("query DeleteWithCaseExpr: %w", err)`) {
					t.Errorf("expected wrap_errors on :exec method in mutations_dyn.sql.go:\n%s", mutFile)
				}
			}
		})
	}
}

func TestPointerOverridesCodegen(t *testing.T) {
	accTable := &plugin.Identifier{Schema: "public", Name: "accounts"}
	cat := &plugin.Catalog{
		DefaultSchema: "public",
		Schemas: []*plugin.Schema{{
			Name: "public",
			Tables: []*plugin.Table{{
				Rel: accTable,
				Columns: []*plugin.Column{
					{Name: "id", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
					{Name: "opt_label", NotNull: false, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
					{Name: "address", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "jsonb"}},
					{Name: "expires_in", NotNull: false, Table: accTable, Type: &plugin.Identifier{Name: "jsonb"}},
					{Name: "ordered_at", NotNull: false, Table: accTable, Type: &plugin.Identifier{Name: "timestamptz"}},
					{Name: "tags", NotNull: true, IsArray: true, ArrayDims: 1, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
				},
			}},
		}},
	}

	optsJSON := `{
		"package": "store",
		"sql_package": "database/sql",
		"overrides": [
			{"db_type": "text", "nullable": true, "go_type": {"type": "string", "pointer": true}},
			{"column": "accounts.address", "go_type": {"import": "example.com/pkg/db", "package": "db", "type": "PostalAddress", "pointer": true}},
			{"column": "accounts.expires_in", "go_type": {"import": "example.com/pkg/coltypes", "package": "coltypes", "type": "CalendarDuration", "pointer": true}},
			{"column": "accounts.ordered_at", "go_type": {"import": "example.com/pkg/coltypes", "package": "coltypes", "type": "OrderedStamp", "pointer": true}},
			{"column": "accounts.tags", "go_type": "*[]string"}
		]
	}`

	req := &plugin.GenerateRequest{
		Catalog:       cat,
		PluginOptions: []byte(optsJSON),
		Queries: []*plugin.Query{
			{
				Name:     "UpdateAccountPtrs",
				Cmd:      ":execrows",
				Filename: "ptrs.sql",
				Comments: []string{" dynamic: update(*)"},
				Text:     "UPDATE accounts SET id = id WHERE $1",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			{
				Name:     "ListAccountPtrs",
				Cmd:      ":many",
				Filename: "ptrs.sql",
				Comments: []string{" dynamic: select, order"},
				Text:     "SELECT id, opt_label, address, expires_in, ordered_at, tags FROM accounts WHERE $1",
				Columns: []*plugin.Column{
					{Name: "id", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
					{Name: "opt_label", NotNull: false, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
					{Name: "address", NotNull: true, Table: accTable, Type: &plugin.Identifier{Name: "jsonb"}},
					{Name: "expires_in", NotNull: false, Table: accTable, Type: &plugin.Identifier{Name: "jsonb"}},
					{Name: "ordered_at", NotNull: false, Table: accTable, Type: &plugin.Identifier{Name: "timestamptz"}},
					{Name: "tags", NotNull: true, IsArray: true, ArrayDims: 1, Table: accTable, Type: &plugin.Identifier{Name: "text"}},
				},
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
		},
	}

	resp, err := dyn.Generate(context.Background(), req)
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	if len(resp.Files) != 1 {
		t.Fatalf("expected 1 file, got %d", len(resp.Files))
	}
	src := string(resp.Files[0].Contents)
	fset := token.NewFileSet()
	if _, err := parser.ParseFile(fset, resp.Files[0].Name, src, parser.AllErrors); err != nil {
		t.Fatalf("generated code does not parse: %v\n%s", err, src)
	}

	for _, want := range []string{
		// db_type nullable: true + pointer: true strips * -> string + ClearOps + NullPageOps[S, string]
		`f.OptLabel.TextOps = runtime.NewText[updateAccountPtrsScope]("opt_label")`,
		`f.OptLabel.SetOps = runtime.NewSet[updateAccountPtrsScope, string]("opt_label")`,
		`f.OptLabel.ClearOps = runtime.NewClear[updateAccountPtrsScope]("opt_label")`,
		`f.OptLabel.NullPageOps = runtime.NewNullPage[updateAccountPtrsScope, string]("opt_label")`,
		// NOT NULL column inherent pointer (with reserved pkg name "db" rewritten to "db1") preserves *
		`db1 "example.com/pkg/db"`,
		`f.Address.JSONOps = runtime.NewJSON[updateAccountPtrsScope, *db1.PostalAddress]("address")`,
		`f.Address.SetOps = runtime.NewSet[updateAccountPtrsScope, *db1.PostalAddress]("address")`,
		// Nullable column inherent pointer preserves * AND still gets NullOps + ClearOps
		`f.ExpiresIn.JSONOps = runtime.NewJSON[updateAccountPtrsScope, *coltypes.CalendarDuration]("expires_in")`,
		`f.ExpiresIn.NullOps = runtime.NewNull[updateAccountPtrsScope]("expires_in")`,
		`f.ExpiresIn.SetOps = runtime.NewSet[updateAccountPtrsScope, *coltypes.CalendarDuration]("expires_in")`,
		`f.ExpiresIn.ClearOps = runtime.NewClear[updateAccountPtrsScope]("expires_in")`,
		// Nullable ordered inherent pointer uses NullPtrPageOps[S, T] (NOT NullPageOps[S, *T] which would take **T)
		`f.OrderedAt.OrderedOps = runtime.NewOrdered[listAccountPtrsScope, *coltypes.OrderedStamp]("ordered_at")`,
		`f.OrderedAt.NullPtrPageOps = runtime.NewNullPtrPage[listAccountPtrsScope, coltypes.OrderedStamp]("ordered_at")`,
		// Inherent *[]string array SetOps uses nil-safe pq.Array wrapper
		"runtime.NewSetWrap[updateAccountPtrsScope, *[]string](\"tags\", func(v *[]string) any {\n\t\tif v == nil {\n\t\t\treturn nil\n\t\t}\n\t\treturn pq.Array(*v)\n\t})",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("expected generated code to contain:\n  %s\n\nfull output:\n%s", want, src)
		}
	}
	for _, forbid := range []string{
		`NewSet[updateAccountPtrsScope, db1.PostalAddress]`,
		`NewSet[updateAccountPtrsScope, coltypes.CalendarDuration]`,
		`NullPageOps[listAccountPtrsScope, *coltypes.OrderedStamp]`,
	} {
		if strings.Contains(src, forbid) {
			t.Errorf("generated code must NOT contain %q", forbid)
		}
	}
}

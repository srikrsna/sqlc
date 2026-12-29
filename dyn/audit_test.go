package dyn_test

import (
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/sqlc-dev/plugin-sdk-go/plugin"

	"github.com/srikrsna/sqlc/dyn"
)

func auditCatalog() *plugin.Catalog {
	cat := &plugin.Catalog{
		DefaultSchema: "public",
		Schemas: []*plugin.Schema{
			{
				Name: "public",
				Enums: []*plugin.Enum{
					{Name: "mood", Vals: []string{"ok", "bad"}},
				},
				CompositeTypes: []*plugin.CompositeType{
					{Name: "full_name"},
				},
				Tables: []*plugin.Table{
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "items"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "note", NotNull: false, Type: &plugin.Identifier{Name: "text"}},
							{Name: "status", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "qty", NotNull: false, Type: &plugin.Identifier{Name: "int4"}},
							{Name: "price", NotNull: true, Type: &plugin.Identifier{Name: "numeric"}},
							{Name: "tags", NotNull: true, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "text"}},
							{Name: "jarr", NotNull: true, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "json"}},
							{Name: "njarr", NotNull: false, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "json"}},
							{Name: "owner_id", NotNull: false, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "___", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
						},
					},
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "owners"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
						},
					},
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "kw_items"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "from", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "limit", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "returning", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "distinct", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "order", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
						},
					},
					{
						Rel: &plugin.Identifier{Schema: "public", Name: "pgtypes"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "net_ip", NotNull: false, Type: &plugin.Identifier{Name: "inet"}},
							{Name: "net_cidr", NotNull: true, Type: &plugin.Identifier{Name: "cidr"}},
							{Name: "mac", NotNull: false, Type: &plugin.Identifier{Name: "macaddr"}},
							{Name: "hs", NotNull: false, Type: &plugin.Identifier{Name: "hstore"}},
							{Name: "ir", NotNull: false, Type: &plugin.Identifier{Name: "int4range"}},
							{Name: "tr", NotNull: false, Type: &plugin.Identifier{Name: "tstzrange"}},
							{Name: "tmr", NotNull: false, Type: &plugin.Identifier{Name: "tstzmultirange"}},
							{Name: "bits", NotNull: true, Type: &plugin.Identifier{Name: "varbit"}},
							{Name: "oid_col", NotNull: true, Type: &plugin.Identifier{Name: "oid"}},
							{Name: "x8", NotNull: true, Type: &plugin.Identifier{Name: "xid8"}},
							{Name: "pt", NotNull: false, Type: &plugin.Identifier{Name: "point"}},
							{Name: "poly", NotNull: false, Type: &plugin.Identifier{Name: "polygon"}},
							{Name: "xdoc", NotNull: false, Type: &plugin.Identifier{Name: "xml"}},
							{Name: "txid", NotNull: true, Type: &plugin.Identifier{Name: "xid"}},
							{Name: "js", NotNull: false, Type: &plugin.Identifier{Name: "json"}},
							{Name: "vec", NotNull: false, Type: &plugin.Identifier{Name: "vector"}},
							{Name: "tree", NotNull: true, Type: &plugin.Identifier{Name: "ltree"}},
							{Name: "cash", NotNull: true, Type: &plugin.Identifier{Name: "money"}},
							{Name: "fn", NotNull: true, Type: &plugin.Identifier{Schema: "public", Name: "full_name"}},
							{Name: "m", NotNull: true, Type: &plugin.Identifier{Schema: "public", Name: "mood"}},
						},
					},
				},
			},
			{
				Name: "archive",
				Enums: []*plugin.Enum{
					{Name: "stage", Vals: []string{"cold", "frozen"}},
				},
				Tables: []*plugin.Table{
					{
						Rel: &plugin.Identifier{Schema: "archive", Name: "items"},
						Columns: []*plugin.Column{
							{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
							{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
							{Name: "stage", NotNull: true, Type: &plugin.Identifier{Schema: "archive", Name: "stage"}},
						},
					},
				},
			},
		},
	}
	for _, s := range cat.Schemas {
		for _, tbl := range s.Tables {
			for _, col := range tbl.Columns {
				col.Table = tbl.Rel
			}
		}
	}
	return cat
}

func TestAuditAnalyzerErrors(t *testing.T) {
	cat := auditCatalog()
	tests := []struct {
		name    string
		query   *plugin.Query
		wantErr string
	}{
		{
			name: "filter param reused in non-boolean position",
			query: &plugin.Query{
				Name: "DualUseFilter",
				Cmd:  ":many",
				Text: "SELECT id FROM items WHERE $1 AND name = $1::text",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "cannot also be used in a non-boolean expression",
		},
		{
			name: "filter param reused across incompatible table scopes",
			query: &plugin.Query{
				Name: "CrossScopeFilter",
				Cmd:  ":many",
				Text: "WITH o AS (SELECT id FROM owners WHERE $1) SELECT id FROM items WHERE $1",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "incompatible table scopes",
		},
		{
			name: "filter inside CASE WHEN condition",
			query: &plugin.Query{
				Name: "CaseWhenFilter",
				Cmd:  ":execrows",
				Text: "DELETE FROM items WHERE CASE WHEN $1 THEN false ELSE true END",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__keep", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "cannot be used in a CASE WHEN condition",
		},
		{
			name: "negated filter inside CASE THEN result",
			query: &plugin.Query{
				Name: "NegatedCaseResultFilter",
				Cmd:  ":execrows",
				Text: "DELETE FROM items WHERE NOT (CASE WHEN $1 THEN $2 ELSE false END)",
				Params: []*plugin.Parameter{
					{Number: 1, Column: &plugin.Column{Name: "cond", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
					{Number: 2, Column: &plugin.Column{Name: "__keep", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				},
			},
			wantErr: "cannot be negated in SQL",
		},
		{
			name: "filter inside NOT EXISTS subquery",
			query: &plugin.Query{
				Name: "NotExistsFilter",
				Cmd:  ":execrows",
				Text: "DELETE FROM items WHERE NOT EXISTS (SELECT 1 FROM owners WHERE owners.id = items.owner_id AND $1)",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__keep", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "cannot be negated in SQL",
		},
		{
			name: "filter inside NOT IN subquery",
			query: &plugin.Query{
				Name: "NotInFilter",
				Cmd:  ":execrows",
				Text: "DELETE FROM items WHERE owner_id NOT IN (SELECT id FROM owners WHERE $1)",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__keep", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "cannot be negated in SQL",
		},
		{
			name: "filter inside ALL subquery",
			query: &plugin.Query{
				Name: "AllSubqueryFilter",
				Cmd:  ":execrows",
				Text: "DELETE FROM items WHERE owner_id <> ALL (SELECT id FROM owners WHERE $1)",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__keep", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "cannot be negated in SQL",
		},
		{
			name: "filter on right side of EXCEPT",
			query: &plugin.Query{
				Name: "ExceptRightFilter",
				Cmd:  ":execrows",
				Text: "DELETE FROM items WHERE EXISTS (SELECT id FROM items EXCEPT SELECT id FROM items WHERE $1)",
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__keep", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: "cannot be negated in SQL",
		},
		{
			name: "aggregate FILTER inside dynamic select gives clear error",
			query: &plugin.Query{
				Name:     "AggFilterInSelect",
				Cmd:      ":one",
				Comments: []string{" dynamic: select"},
				Text:     "SELECT count(*) FILTER (WHERE $1) AS cnt FROM items",
				Columns:  []*plugin.Column{{Name: "cnt", NotNull: true, Type: &plugin.Identifier{Name: "int8"}}},
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__cnt", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			wantErr: `filter parameter "__cnt" cannot be placed inside a -- dynamic: select`,
		},
		{
			name: "dynamic update conflicts with fixed multi-column tuple SET",
			query: &plugin.Query{
				Name:     "ConflictTupleUpdate",
				Cmd:      ":execrows",
				Comments: []string{" dynamic: update"},
				Text:     "UPDATE items SET (qty, status) = ($1, $2), qty = qty WHERE $3",
				Params: []*plugin.Parameter{
					{Number: 1, Column: &plugin.Column{Name: "qty", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "int4"}}},
					{Number: 2, Column: &plugin.Column{Name: "status", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
					{Number: 3, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				},
			},
			wantErr: `column "qty" is already assigned in a fixed multi-column or subscript SET expression`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := dyn.Generate(context.Background(), &plugin.GenerateRequest{
				Catalog: cat,
				Queries: []*plugin.Query{tc.query},
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestAuditLexerAndScoping(t *testing.T) {
	cat := auditCatalog()

	queries := []*plugin.Query{
		{
			Name:     "RecursiveSearchCycle",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: order"},
			Text: `WITH RECURSIVE tree AS NOT MATERIALIZED (
				SELECT id, name FROM items WHERE $1
				UNION ALL
				SELECT i.id, i.name FROM items i JOIN tree t ON t.id = i.owner_id
			) SEARCH DEPTH FIRST BY id, name SET ord CYCLE id, name SET is_cycle USING path
			(SELECT id, name FROM tree) UNION ALL (SELECT id, name FROM owners)`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "KeywordColumnsAndAliases",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: select, order"},
			Text:     `SELECT a."from", a."limit", a."distinct", a."order", a."returning" FROM kw_items a WHERE $1 ORDER BY a.id ASC`,
			Columns: []*plugin.Column{
				{Name: "from", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "limit", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "distinct", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "order", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "returning", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "KeywordAliasSelect",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: select, order"},
			Text:     `SELECT id AS "limit", name AS "distinct" FROM items WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "limit", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "distinct", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "UpdateAliasNamedSet",
			Cmd:      ":execrows",
			Filename: "q.sql",
			Comments: []string{" dynamic: update"},
			Text:     `UPDATE kw_items AS "set" SET "from" = "set"."from", "limit" = 'fixed' WHERE $1`,
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "UpdateMultiAssignAndIndirection",
			Cmd:      ":execrows",
			Filename: "q.sql",
			Comments: []string{" dynamic: update"},
			Text:     `UPDATE items SET (name, status) = ($1, $2), tags[1] = tags, note = note WHERE $3`,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "name", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 2, Column: &plugin.Column{Name: "status", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 3, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
			},
		},
		{
			Name:     "UpdateCrossSchemaNotSelf",
			Cmd:      ":execrows",
			Filename: "q.sql",
			Comments: []string{" dynamic: update"},
			Text:     `UPDATE items SET name = archive.items.name, note = note FROM archive.items WHERE archive.items.id = items.id AND $1`,
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "SharedLazyParamDistinctOrder",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: select, order"},
			Text:     `SELECT DISTINCT id, (name = $1::text)::bool AS hit FROM items WHERE $2 ORDER BY (name = $1::text)::bool DESC, id ASC`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "hit", NotNull: true, Type: &plugin.Identifier{Name: "bool"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "needle", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 2, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
			},
		},
		{
			Name:     "AliasColnamesRangeSubselectJoin",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: select, order"},
			Text:     `SELECT it.x_id, sub.s_name FROM items AS it(x_id, x_name) JOIN (SELECT id, name FROM owners) AS sub(s_id, s_name) ON sub.s_id = it.x_id WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "x_id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "s_name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "ThreeWayUnionAndValuesCTE",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `WITH u AS (
				SELECT id, name FROM items
				UNION ALL
				SELECT id, name FROM owners
				UNION ALL
				SELECT id, name FROM archive.items
			), v(k, label) AS (
				VALUES (1::bigint, 'one'), (2::bigint, 'two')
			)
			SELECT u.id, u.name, v.label FROM u JOIN v ON v.k = u.id WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "label", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "CrossSchemaUnaliasedJoin",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: order"},
			Text:     `SELECT public.items.id, archive.items.stage FROM public.items JOIN archive.items ON archive.items.id = public.items.id WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "stage", NotNull: true, Type: &plugin.Identifier{Schema: "archive", Name: "stage"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "CollidingSlotsAndInnerFilter",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: select, order"},
			Text: `WITH inner_q AS (
				SELECT id, name FROM items WHERE $1
			)
			SELECT id, name FROM inner_q WHERE $2 AND $3`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 2, Column: &plugin.Column{Name: "__item", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 3, Column: &plugin.Column{Name: "__item_filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
			},
		},
		{
			Name:     "GroupByHavingSRFUnnamed",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: order"},
			Text: `SELECT status, count(*) + $1::bigint AS adj, qty * 2, unnest(tags) AS tag
			FROM items
			WHERE $2
			GROUP BY status, qty, tags
			HAVING $3`,
			Columns: []*plugin.Column{
				{Name: "status", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "adj", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "", NotNull: false, Type: &plugin.Identifier{Name: "int4"}},
				{Name: "tag", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "bonus", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "int8"}}},
				{Number: 2, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 3, Column: &plugin.Column{Name: "__having", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
			},
		},
		{
			Name:     "EmbedPlusScalarColumnSamePrefix",
			Cmd:      ":many",
			Filename: "q.sql",
			Text:     `SELECT i.owner_id, o.id, o.name FROM items i JOIN owners o ON o.id = i.owner_id WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "owner_id", NotNull: false, Type: &plugin.Identifier{Name: "int8"}},
				{
					Name:       "o",
					EmbedTable: &plugin.Identifier{Schema: "public", Name: "owners"},
				},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "CaseAndValuesFilter",
			Cmd:      ":execrows",
			Filename: "q.sql",
			Text:     `INSERT INTO items (id, name) VALUES ($1, (SELECT name FROM items WHERE CASE WHEN $2 THEN $3 ELSE true END LIMIT 1))`,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "id", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "int8"}}},
				{Number: 2, Column: &plugin.Column{Name: "cond", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 3, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
			},
		},
		{
			Name:     "OpaqueAndPunctuationColumns",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: select"},
			Text:     `SELECT id, jarr, njarr, "___", price FROM items WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "jarr", NotNull: true, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "json"}},
				{Name: "njarr", NotNull: false, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "json"}},
				{Name: "___", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "price", NotNull: true, Type: &plugin.Identifier{Name: "numeric"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "UpdateNumericNoAdd",
			Cmd:      ":execrows",
			Filename: "q.sql",
			Comments: []string{" dynamic: update(*)"},
			Text:     `UPDATE items SET status = 'ok' WHERE $1`,
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "PGTypesParity",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: order"},
			Text:     `SELECT id, net_ip, net_cidr, mac, hs, ir, tr, tmr, bits, oid_col, x8, pt, poly, xdoc, txid, js, vec, tree, cash, fn, m FROM pgtypes WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "net_ip", NotNull: false, Type: &plugin.Identifier{Name: "inet"}},
				{Name: "net_cidr", NotNull: true, Type: &plugin.Identifier{Name: "cidr"}},
				{Name: "mac", NotNull: false, Type: &plugin.Identifier{Name: "macaddr"}},
				{Name: "hs", NotNull: false, Type: &plugin.Identifier{Name: "hstore"}},
				{Name: "ir", NotNull: false, Type: &plugin.Identifier{Name: "int4range"}},
				{Name: "tr", NotNull: false, Type: &plugin.Identifier{Name: "tstzrange"}},
				{Name: "tmr", NotNull: false, Type: &plugin.Identifier{Name: "tstzmultirange"}},
				{Name: "bits", NotNull: true, Type: &plugin.Identifier{Name: "varbit"}},
				{Name: "oid_col", NotNull: true, Type: &plugin.Identifier{Name: "oid"}},
				{Name: "x8", NotNull: true, Type: &plugin.Identifier{Name: "xid8"}},
				{Name: "pt", NotNull: false, Type: &plugin.Identifier{Name: "point"}},
				{Name: "poly", NotNull: false, Type: &plugin.Identifier{Name: "polygon"}},
				{Name: "xdoc", NotNull: false, Type: &plugin.Identifier{Name: "xml"}},
				{Name: "txid", NotNull: true, Type: &plugin.Identifier{Name: "xid"}},
				{Name: "js", NotNull: false, Type: &plugin.Identifier{Name: "json"}},
				{Name: "vec", NotNull: false, Type: &plugin.Identifier{Name: "vector"}},
				{Name: "tree", NotNull: true, Type: &plugin.Identifier{Name: "ltree"}},
				{Name: "cash", NotNull: true, Type: &plugin.Identifier{Name: "money"}},
				{Name: "fn", NotNull: true, Type: &plugin.Identifier{Schema: "public", Name: "full_name"}},
				{Name: "m", NotNull: true, Type: &plugin.Identifier{Schema: "public", Name: "mood"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "ShadowedPageAndConstOrder",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: select, order"},
			Text:     `SELECT id, lower(name)::text AS name, 1 AS kind, 'y' AS raw FROM items WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "id", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
				{Name: "name", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "kind", NotNull: true, Type: &plugin.Identifier{Name: "int4"}},
				{Name: "raw", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "HavingOnlyGroupedAndSumInt8",
			Cmd:      ":many",
			Filename: "q.sql",
			Comments: []string{" dynamic: order"},
			Text:     `SELECT status, sum(id) AS total FROM items GROUP BY status HAVING $1`,
			Columns: []*plugin.Column{
				{Name: "status", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "total", NotNull: false, Type: &plugin.Identifier{Name: "numeric"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__hav", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			// Exercises inferExprType(SUM(int8)) directly via CTE (no rootColByName fallback).
			Name:     "SumInt8InCTE",
			Cmd:      ":many",
			Filename: "q.sql",
			Text:     `WITH agg AS (SELECT status, sum(id) AS total FROM items GROUP BY status) SELECT status, total FROM agg WHERE $1`,
			Columns: []*plugin.Column{
				{Name: "status", NotNull: true, Type: &plugin.Identifier{Name: "text"}},
				{Name: "total", NotNull: false, Type: &plugin.Identifier{Name: "numeric"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "AggregateOnlyOrderNoUngrouped",
			Cmd:      ":one",
			Filename: "q.sql",
			Comments: []string{" dynamic: order"},
			Text:     `SELECT count(*) AS cnt FROM items HAVING $1`,
			Columns: []*plugin.Column{
				{Name: "cnt", NotNull: true, Type: &plugin.Identifier{Name: "int8"}},
			},
			Params: []*plugin.Parameter{{
				Number: 1,
				Column: &plugin.Column{Name: "__hav", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
			}},
		},
		{
			Name:     "UpdateAllLocksTupleCols",
			Cmd:      ":execrows",
			Filename: "q.sql",
			Comments: []string{" dynamic: update(*)"},
			Text:     `UPDATE items SET (qty, status) = ($1, $2), tags[1] = 'pinned' WHERE $3`,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "qty", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "int4"}}},
				{Number: 2, Column: &plugin.Column{Name: "status", NotNull: true, IsNamedParam: true, Type: &plugin.Identifier{Name: "text"}}},
				{Number: 3, Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
			},
		},
		{
			Name:     "PositiveExistsAndInAllowed",
			Cmd:      ":execrows",
			Filename: "q.sql",
			Text:     `DELETE FROM items WHERE EXISTS (SELECT 1 FROM owners WHERE owners.id = items.owner_id AND $1) AND owner_id IN (SELECT id FROM owners WHERE $2)`,
			Params: []*plugin.Parameter{
				{Number: 1, Column: &plugin.Column{Name: "__ex", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
				{Number: 2, Column: &plugin.Column{Name: "__in", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}}},
			},
		},
	}

	for _, sqlPkg := range []string{"database/sql", "pgx/v5"} {
		t.Run(sqlPkg, func(t *testing.T) {
			resp, err := dyn.Generate(context.Background(), &plugin.GenerateRequest{
				Catalog:       cat,
				Queries:       queries,
				PluginOptions: []byte(`{"package":"db","sql_package":"` + sqlPkg + `"}`),
			})
			if err != nil {
				t.Fatalf("Generate(%s) failed: %v", sqlPkg, err)
			}
			if len(resp.Files) != 1 {
				t.Fatalf("expected 1 file, got %d", len(resp.Files))
			}
			src := string(resp.Files[0].Contents)
			fset := token.NewFileSet()
			if _, err := parser.ParseFile(fset, resp.Files[0].Name, src, parser.AllErrors); err != nil {
				t.Fatalf("generated Go does not parse: %v\n%s", err, src)
			}

			// Verify key invariants in generated code:
			cashGo := "string"
			sumInt8Go := "string"
			if sqlPkg == "pgx/v5" {
				cashGo = "pgtype.Numeric"
				sumInt8Go = "pgtype.Numeric"
			}
			for _, want := range []string{
				`da.AddOnce(&_lp0`,                  // shared lazy param memoization
				`f.From.SetOps`,                     // UpdateAliasNamedSet matched real SET clause
				`Expr: "(name, status) = ($1, $2)"`, // multi-assign kept intact as non-overridable fixed set
				`Expr: "tags[1] = tags"`,            // array subscript assignment kept intact
				`Col: "name"`,                       // cross-schema archive.items.name kept as fixed set
				`OwnerID `,                          // EmbedPlusScalarColumnSamePrefix did NOT rename OwnerID to OwnerID_2
				`public.items.id`,                   // cross-schema unaliased join qualified with schema
				`archive.items.stage`,               // cross-schema unaliased join qualified with schema
				`NewComparable[pGTypesParityScope, string]("tree")`,         // ltree is NOT TextOps
				`NewComparable[pGTypesParityScope, ` + cashGo + `]("cash")`, // money is NOT OrderedOps/AddOps
				`NewComparable[pGTypesParityScope, string]("fn")`,           // CompositeType resolved (sqlc maps composite types to string)
				// Shadowed computed alias: BOTH OrderOps and PageOps use lower(name)::text!
				`f.Name.PageOps = runtime.NewPage[shadowedPageAndConstOrderScope, string]("lower(name)::text")`,
				`f.Name.OrderOps = runtime.NewOrder[shadowedPageAndConstOrderScope]("lower(name)::text")`,
				// SUM(int8) in HAVING and CTE resolves to numeric (string / pgtype.Numeric), NOT int64!
				`runtime.NewOrdered[havingOnlyGroupedAndSumInt8HavFilterScope, ` + sumInt8Go + `]("sum(id)")`,
				`runtime.NewOrdered[sumInt8InCTEScope, ` + sumInt8Go + `]("total")`,
			} {
				if !strings.Contains(src, want) {
					t.Errorf("(%s) expected generated code to contain %q", sqlPkg, want)
				}
			}
			for _, forbid := range []string{
				"OwnerID_2",
				`runtime.NewOrder[groupByHavingSRFUnnamedScope]("unnest`,
				`runtime.NewOrder[groupByHavingSRFUnnamedScope]("column_`,
				`runtime.NewOrder[groupByHavingSRFUnnamedScope]("id")`,
				`runtime.NewOrder[aggregateOnlyOrderNoUngroupedScope]("id")`,
				`runtime.NewAdd[updateNumericNoAddScope, string]("price")`,
				"\t_ ", // blank struct field from "___" column
				// Constant ORDER BY columns must not emit OrderOps:
				`runtime.NewOrder[shadowedPageAndConstOrderScope]("1")`,
				`runtime.NewOrder[shadowedPageAndConstOrderScope]("'y'")`,
				`runtime.NewOrder[shadowedPageAndConstOrderScope]("kind")`,
				`runtime.NewOrder[shadowedPageAndConstOrderScope]("raw")`,
				// HAVING must not expose ungrouped columns:
				`runtime.NewOrdered[havingOnlyGroupedAndSumInt8HavFilterScope, int64]("id")`,
				`runtime.NewOrdered[aggregateOnlyOrderNoUngroupedHavFilterScope, int64]("id")`,
				// SUM(int8) in CTE must NOT fall back to int64:
				`runtime.NewOrdered[sumInt8InCTEScope, int64]("total")`,
				// update(*) must not emit SetOps for columns locked in tuple/subscript fixed assignments:
				`runtime.NewSet[updateAllLocksTupleColsScope, int32]("qty")`,
				`runtime.NewSet[updateAllLocksTupleColsScope, string]("status")`,
				`runtime.NewSet[updateAllLocksTupleColsScope, []string]("tags")`,
				`runtime.NewSetWrap[updateAllLocksTupleColsScope, []string]("tags"`,
				// No OrderOps on point, polygon, xml, xid, json:
				`NewOrder[pGTypesParityScope]("pt")`,
				`NewOrder[pGTypesParityScope]("poly")`,
				`NewOrder[pGTypesParityScope]("xdoc")`,
				`NewOrder[pGTypesParityScope]("txid")`,
				`NewOrder[pGTypesParityScope]("js")`,
				// No ComparableOps/EqOps on point, polygon, xml:
				`f.Pt.ComparableOps`,
				`f.Poly.ComparableOps`,
				`f.Xdoc.ComparableOps`,
				`f.Pt = runtime.NewComparable`,
				`f.Poly = runtime.NewComparable`,
				`f.Xdoc = runtime.NewComparable`,
			} {
				if strings.Contains(src, forbid) {
					t.Errorf("(%s) generated code must NOT contain %q", sqlPkg, forbid)
				}
			}
		})
	}
}

func TestAuditOverridesImportsAndMultiSubdir(t *testing.T) {
	cat := auditCatalog()
	itemsTbl := &plugin.Identifier{Schema: "public", Name: "items"}
	ownersTbl := &plugin.Identifier{Schema: "public", Name: "owners"}
	// Add two queries in different subdirs with the same basename "queries.sql",
	// plus overrides that collide on package names and reserved local identifiers
	// (db, row, f, p), plus go_struct_tag-only, engine=mysql, unsigned=true,
	// hyphenated import paths, and [][]pkg.Type.
	optsJSON := `{
		"package": "mydb",
		"sql_package": "pgx/v5",
		"initialisms": ["id", "API"],
		"overrides": [
			{"column": "items.name", "go_struct_tag": "validate:\"required\""},
			{"engine": "mysql", "db_type": "text", "go_type": "int"},
			{"db_type": "int8", "unsigned": true, "go_type": "uint64"},
			{"column": "items.id", "go_type": "github.com/acme/db.ItemID"},
			{"column": "items.status", "go_type": "github.com/acme/row.Status"},
			{"column": "items.note", "nullable": true, "go_type": "github.com/acme/my-pkg/shared.Note"},
			{"column": "owners.name", "go_type": "github.com/other/shared.OwnerName"},
			{"column": "items.tags", "go_type": {"import": "github.com/acme/custom-tags", "package": "ctags", "type": "Tag", "slice": true}}
		]
	}`

	var rawCheck map[string]any
	if err := json.Unmarshal([]byte(optsJSON), &rawCheck); err != nil {
		t.Fatal(err)
	}

	req := &plugin.GenerateRequest{
		Catalog:       cat,
		PluginOptions: []byte(optsJSON),
		Queries: []*plugin.Query{
			{
				Name:     "ListItemsSubdirA",
				Cmd:      ":many",
				Filename: "users/queries.sql",
				Comments: []string{" dynamic: select, order"},
				Text:     `SELECT id, name, status, note, tags FROM items WHERE $1`,
				Columns: []*plugin.Column{
					{Name: "id", NotNull: true, Table: itemsTbl, Type: &plugin.Identifier{Name: "int8"}},
					{Name: "name", NotNull: true, Table: itemsTbl, Type: &plugin.Identifier{Name: "text"}},
					{Name: "status", NotNull: true, Table: itemsTbl, Type: &plugin.Identifier{Name: "text"}},
					{Name: "note", NotNull: false, Table: itemsTbl, Type: &plugin.Identifier{Name: "text"}},
					{Name: "tags", NotNull: true, Table: itemsTbl, IsArray: true, ArrayDims: 1, Type: &plugin.Identifier{Name: "text"}},
				},
				Params: []*plugin.Parameter{{
					Number: 1,
					Column: &plugin.Column{Name: "__filter", IsNamedParam: true, Type: &plugin.Identifier{Name: "bool"}},
				}},
			},
			{
				Name:     "ListOwnersSubdirB",
				Cmd:      ":many",
				Filename: "orders/queries.sql",
				Text:     `SELECT i.id, i.note, o.name FROM items i JOIN owners o ON o.id = i.owner_id WHERE $1`,
				Columns: []*plugin.Column{
					{Name: "id", NotNull: true, Table: itemsTbl, Type: &plugin.Identifier{Name: "int8"}},
					{Name: "note", NotNull: false, Table: itemsTbl, Type: &plugin.Identifier{Name: "text"}},
					{Name: "name", NotNull: true, Table: ownersTbl, Type: &plugin.Identifier{Name: "text"}},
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
	if len(resp.Files) != 2 {
		t.Fatalf("expected 2 disambiguated files, got %d", len(resp.Files))
	}
	if resp.Files[0].Name == resp.Files[1].Name {
		t.Fatalf("expected distinct filenames, both were %q", resp.Files[0].Name)
	}

	for _, f := range resp.Files {
		src := string(f.Contents)
		fset := token.NewFileSet()
		if _, err := parser.ParseFile(fset, f.Name, src, parser.AllErrors); err != nil {
			t.Fatalf("file %s does not parse: %v\n%s", f.Name, err, src)
		}
		// Reserved local identifiers "db" and "row" must be aliased so they never shadow method locals.
		if strings.Contains(src, "\t\"github.com/acme/db\"\n") {
			t.Errorf("%s: expected github.com/acme/db to be aliased away from reserved local ident db:\n%s", f.Name, src)
		}
		if strings.Contains(src, "\t\"github.com/acme/row\"\n") {
			t.Errorf("%s: expected github.com/acme/row to be aliased away from reserved local ident row:\n%s", f.Name, src)
		}
	}

	// File A must keep string for items.name (go_struct_tag-only override & mysql engine override skipped).
	var srcA, srcB string
	for _, f := range resp.Files {
		if strings.Contains(string(f.Contents), "ListItemsSubdirA") {
			srcA = string(f.Contents)
		} else {
			srcB = string(f.Contents)
		}
	}
	if !strings.Contains(srcA, "Name   string") && !strings.Contains(srcA, "Name string") {
		t.Errorf("expected items.name to remain string (go_struct_tag-only & mysql overrides skipped):\n%s", srcA)
	}
	if !strings.Contains(srcA, `ctags "github.com/acme/custom-tags"`) {
		t.Errorf("expected explicit alias ctags for hyphenated import path:\n%s", srcA)
	}
	// File B imports BOTH github.com/acme/my-pkg/shared and github.com/other/shared -> must disambiguate!
	if !strings.Contains(srcB, "shared1") {
		t.Errorf("expected colliding shared package to be disambiguated with shared1:\n%s", srcB)
	}

	// Verify case-sensitive initialisms matching sqlc ("id" -> ID, "api" NOT matched when initialisms has "API").
	opts, err := dyn.ParseOptions(req)
	if err != nil {
		t.Fatal(err)
	}
	if got := dyn.StructName("user_id", opts); got != "UserID" {
		t.Fatalf("StructName(user_id) = %q, want UserID", got)
	}
	if got := dyn.StructName("user_api", opts); got != "UserApi" {
		t.Fatalf("StructName(user_api) with initialisms=[id, API] = %q, want UserApi (case-sensitive)", got)
	}
}

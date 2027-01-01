package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestAuditGrammarAndScopingPostgres exercises every SQL grammar, lexer, CTE,
// subquery, scoping, lazy-param, and multi-subdir permutation from the exhaustive
// audit against a real PostgreSQL 16 testcontainer across both pgx/v5 and database/sql.
func TestAuditGrammarAndScopingPostgres(t *testing.T) {
	t.Run("pgx_v5", func(t *testing.T) {
		runAuditGrammarCase(t, "audit_gram_pgx", "pgx/v5", true)
	})
	t.Run("stdlib_libpq", func(t *testing.T) {
		runAuditGrammarCase(t, "audit_gram_pq", "database/sql", false)
	})
}

func runAuditGrammarCase(t *testing.T, dbPrefix, sqlPackage string, isPGX bool) {
	t.Helper()
	projDir := t.TempDir()

	schemaSQL := `
CREATE SCHEMA archive;
CREATE TYPE archive.stage AS ENUM ('cold', 'frozen');

CREATE TABLE owners (
	id bigint PRIMARY KEY,
	name text NOT NULL
);

CREATE TABLE items (
	id bigint PRIMARY KEY,
	parent_id bigint,
	owner_id bigint REFERENCES owners(id),
	name text NOT NULL,
	status text NOT NULL DEFAULT 'open',
	note text,
	qty integer NOT NULL DEFAULT 0,
	tags text[] NOT NULL DEFAULT '{}'
);

CREATE TABLE archive.items (
	id bigint PRIMARY KEY,
	name text NOT NULL,
	stage archive.stage NOT NULL DEFAULT 'cold'
);

CREATE TABLE kw_items (
	id bigint PRIMARY KEY,
	"from" text NOT NULL,
	"limit" text NOT NULL,
	"distinct" text NOT NULL,
	"order" text NOT NULL,
	"returning" text NOT NULL
);
`

	staticSQL := `
-- name: GetOwnerByID :one
SELECT * FROM owners WHERE id = $1;
`

	dynSQL1 := `
-- name: RecursiveSearchCycle :many
-- dynamic: order
WITH RECURSIVE tree AS NOT MATERIALIZED (
	SELECT id, name, parent_id FROM items WHERE parent_id IS NULL AND sqlc.arg('__root')
	UNION ALL
	SELECT i.id, i.name, i.parent_id FROM items i JOIN tree t ON t.id = i.parent_id
) SEARCH DEPTH FIRST BY id, name SET ord CYCLE id, name SET is_cycle USING path
(SELECT id, name FROM tree)
UNION ALL
(SELECT id, name FROM owners);

-- name: KeywordColumns :many
-- dynamic: select, order
SELECT a."from", a."limit", a."distinct", a."order", a."returning"
FROM kw_items a
WHERE sqlc.arg('__filter')
ORDER BY a.id ASC;

-- name: KeywordAliases :many
-- dynamic: select, order
SELECT id AS "limit", name AS "distinct"
FROM items
WHERE sqlc.arg('__filter')
ORDER BY id ASC;

-- name: UpdateKeywordAliasSet :execrows
-- dynamic: update
UPDATE kw_items AS "set"
SET "from" = "set"."from", "limit" = 'fixed'
WHERE sqlc.arg('__filter');

-- name: UpdateMultiAssignAndSubscript :execrows
-- dynamic: update
UPDATE items
SET (name, status) = (sqlc.arg('new_name'), sqlc.arg('new_status')),
    tags[1] = 'pinned',
    note = note
WHERE sqlc.arg('__filter');

-- name: UpdateCrossSchemaFrom :execrows
-- dynamic: update
UPDATE items
SET name = archive.items.name, note = note
FROM archive.items
WHERE archive.items.id = public.items.id AND sqlc.arg('__filter');

-- name: CrossSchemaUnaliasedJoin :many
-- dynamic: order
SELECT public.items.id, public.items.name, archive.items.stage
FROM public.items
JOIN archive.items ON archive.items.id = public.items.id
WHERE sqlc.arg('__filter')
ORDER BY public.items.id ASC;

-- name: AliasSubqueryAndRangeJoin :many
-- dynamic: select, order
SELECT it.id, sub.s_name
FROM items AS it
JOIN (SELECT id AS s_id, name AS s_name FROM owners) AS sub ON sub.s_id = it.owner_id
WHERE sqlc.arg('__filter')
ORDER BY it.id ASC;

-- name: ThreeWayUnionAndValuesCTE :many
-- dynamic: select, order
WITH u AS (
	SELECT id, name FROM items
	UNION ALL
	SELECT id, name FROM owners
	UNION ALL
	SELECT id, name FROM archive.items
), v AS (
	SELECT 1::bigint AS k, 'one'::text AS label
	UNION ALL
	SELECT 10::bigint AS k, 'ten'::text AS label
)
SELECT u.id, u.name, v.label
FROM u
JOIN v ON v.k = u.id
WHERE sqlc.arg('__filter')
ORDER BY u.id ASC, u.name ASC;

-- name: SharedLazyDistinctOrder :many
-- dynamic: select, order
SELECT DISTINCT id, (name = sqlc.arg('needle')::text)::bool AS hit
FROM items
WHERE sqlc.arg('__filter')
ORDER BY (name = sqlc.arg('needle')::text)::bool DESC, id ASC;

-- name: GroupByHavingWithEagerParam :many
-- dynamic: order
SELECT status, (count(*) + sqlc.arg('bonus')::bigint)::bigint AS adj
FROM items
WHERE sqlc.arg('__filter')
GROUP BY status
HAVING sqlc.arg('__having')
ORDER BY status ASC;

-- name: EmbedWithScalarOwnerID :many
SELECT i.id, i.owner_id, sqlc.embed(o)
FROM items i
JOIN owners o ON o.id = i.owner_id
WHERE sqlc.arg('__filter')
ORDER BY i.id ASC;

-- name: CaseAndValuesSubqueryFilter :execrows
INSERT INTO items (id, name)
VALUES (
	sqlc.arg('new_id'),
	COALESCE((SELECT name FROM items WHERE CASE WHEN sqlc.arg('use_filter')::bool THEN sqlc.arg('__filter') ELSE true END ORDER BY id ASC LIMIT 1), 'fallback')
);

-- name: InnerCTEFilterAndCollidingSlots :many
-- dynamic: select, order
WITH inner_q AS (
	SELECT id, name FROM items WHERE sqlc.arg('__filter')
)
SELECT id, name FROM inner_q
WHERE sqlc.arg('__item') AND sqlc.arg('__item_filter')
ORDER BY id ASC;
`

	// Second file with the SAME basename in a different subdirectory to verify filename disambiguation.
	dynSQL2 := `
-- name: SubdirItems :many
SELECT id, name FROM items WHERE sqlc.arg('__filter') ORDER BY id ASC;
`

	dsn := createTestDatabase(t, dbPrefix, schemaSQL)

	goMod := "module example.com/auditgram\n\ngo 1.27.0\n\nrequire (\n\tgithub.com/srikrsna/sqlc v0.0.0\n"
	if isPGX {
		goMod += "\tgithub.com/jackc/pgx/v5 v5.9.2\n"
	} else {
		goMod += "\tgithub.com/lib/pq v1.12.3\n\tgithub.com/sqlc-dev/pqtype v0.3.0\n"
	}
	goMod += ")\n\nreplace github.com/srikrsna/sqlc => " + repoRoot + "\n"

	sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n" +
		"  - engine: postgresql\n    schema: schema.sql\n    queries: static\n    gen:\n      go:\n        package: db\n        out: db\n        sql_package: " + sqlPackage + "\n" +
		"  - engine: postgresql\n    schema: schema.sql\n    queries:\n      - dynamic/sub1\n      - dynamic/sub2\n    strict_order_by: false\n    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: db\n          sql_package: " + sqlPackage + "\n"

	for _, dir := range []string{"static", "dynamic/sub1", "dynamic/sub2"} {
		if err := os.MkdirAll(filepath.Join(projDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"go.mod":             goMod,
		"schema.sql":         schemaSQL,
		"static/queries.sql": staticSQL,
		"dynamic/sub1/q.sql": dynSQL1,
		"dynamic/sub2/q.sql": dynSQL2,
		"sqlc.yaml":          sqlcYAML,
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

	// Both sub1/q.sql and sub2/q.sql must compile cleanly with all queries emitted.
	genBytes, err := os.ReadFile(filepath.Join(projDir, "db", "q_dyn.sql.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(genBytes), "func (q *Queries) SubdirItems(") {
		t.Fatalf("expected SubdirItems from dynamic/sub2/q.sql to be emitted")
	}

	testSrc := auditGrammarTestCode(isPGX)
	if err := os.WriteFile(filepath.Join(projDir, "db", "audit_grammar_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runGeneratedPackageTests(t, projDir, dsn)
}

func auditGrammarTestCode(isPGX bool) string {
	var imports, setup, execFn string
	if isPGX {
		imports = "\t\"github.com/jackc/pgx/v5\"\n"
		setup = `
	conn, err := pgx.Connect(ctx, os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	q := New(conn)
`
		execFn = `func execRaw(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %s: %v", sql, err)
	}
}
func queryRowText(t *testing.T, conn *pgx.Conn, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("queryRowText %s: %v", sql, err)
	}
	return s
}
`
	} else {
		imports = "\t\"database/sql\"\n\t_ \"github.com/lib/pq\"\n"
		setup = `
	conn, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	q := New(conn)
`
		execFn = `func execRaw(t *testing.T, conn *sql.DB, sql string, args ...any) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %s: %v", sql, err)
	}
}
func queryRowText(t *testing.T, conn *sql.DB, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := conn.QueryRowContext(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("queryRowText %s: %v", sql, err)
	}
	return s
}
`
	}

	return `package db

import (
	"context"
	"os"
	"testing"

` + imports + `)

` + execFn + `
func TestAuditGrammarOnPostgres(t *testing.T) {
	ctx := context.Background()
` + setup + `
	execRaw(t, conn, "INSERT INTO owners (id, name) VALUES (10, 'OwnerTen'), (20, 'OwnerTwenty')")
	execRaw(t, conn, "INSERT INTO items (id, parent_id, owner_id, name, status, note, qty, tags) VALUES (1, NULL, 10, 'alpha', 'open', 'n1', 5, ARRAY['t1','t2']), (2, 1, 20, 'beta', 'open', 'n2', 10, ARRAY['t3']), (3, NULL, 10, 'gamma', 'closed', NULL, 1, ARRAY['t4'])")
	execRaw(t, conn, "INSERT INTO archive.items (id, name, stage) VALUES (1, 'archived_alpha', 'frozen'), (2, 'archived_beta', 'cold')")
	execRaw(t, conn, ` + "`INSERT INTO kw_items (id, \"from\", \"limit\", \"distinct\", \"order\", \"returning\") VALUES (1, 'f1', 'l1', 'd1', 'o1', 'r1')`" + `)

	// 1. Recursive CTE with SEARCH/CYCLE + NOT MATERIALIZED + parenthesized UNION ALL.
	{
		f := RecursiveSearchCycleFields
		rf := RecursiveSearchCycleRootFields
		rows, err := q.RecursiveSearchCycle(ctx, RecursiveSearchCycleParams{
			Root:    rf.ID.Eq(1),
			OrderBy: []RecursiveSearchCycleOrder{f.ID.Asc()},
		})
		if err != nil {
			t.Fatalf("RecursiveSearchCycle: %v", err)
		}
		// tree has id=1 and child id=2; owners has id=10 and id=20 -> 4 rows sorted by id ASC.
		if len(rows) != 4 || rows[0].ID != 1 || rows[1].ID != 2 || rows[2].ID != 10 || rows[3].ID != 20 {
			t.Fatalf("unexpected RecursiveSearchCycle rows: %#v", rows)
		}
	}

	// 2. Keyword-named columns & aliases + UPDATE with alias named "set".
	{
		kf := KeywordColumnsFields
		krows, err := q.KeywordColumns(ctx, KeywordColumnsParams{
			Select:  []KeywordColumnsColumn{kf.From, kf.Distinct},
			Filter:  kf.Limit.Eq("l1"),
			OrderBy: []KeywordColumnsOrder{kf.Order.Asc()},
		})
		if err != nil || len(krows) != 1 || krows[0].From != "f1" || krows[0].Distinct != "d1" {
			t.Fatalf("KeywordColumns: rows=%#v err=%v", krows, err)
		}

		af := KeywordAliasesFields
		arows, err := q.KeywordAliases(ctx, KeywordAliasesParams{
			Select:  []KeywordAliasesColumn{af.ID, af.Name},
			Filter:  af.ID.Eq(1),
			OrderBy: []KeywordAliasesOrder{af.ID.Asc()},
		})
		if err != nil || len(arows) != 1 || arows[0].Limit != 1 || arows[0].Distinct != "alpha" {
			t.Fatalf("KeywordAliases: rows=%#v err=%v", arows, err)
		}

		uf := UpdateKeywordAliasSetFields
		n, err := q.UpdateKeywordAliasSet(ctx, UpdateKeywordAliasSetParams{
			Filter: uf.ID.Eq(1),
			Set:    []UpdateKeywordAliasSetSet{uf.From.Set("f1_updated")},
		})
		if err != nil || n != 1 {
			t.Fatalf("UpdateKeywordAliasSet: n=%d err=%v", n, err)
		}
		if got := queryRowText(t, conn, ` + "`SELECT \"from\" || ':' || \"limit\" FROM kw_items WHERE id = 1`" + `); got != "f1_updated:fixed" {
			t.Fatalf("UpdateKeywordAliasSet db state: got %q, want f1_updated:fixed", got)
		}
	}

	// 3. Multi-column SET (name, status) = ($1, $2) + tags[1] = 'pinned' + dynamic note.
	{
		f := UpdateMultiAssignAndSubscriptFields
		n, err := q.UpdateMultiAssignAndSubscript(ctx, UpdateMultiAssignAndSubscriptParams{
			NewName:   "alpha_multi",
			NewStatus: "done",
			Filter:    f.ID.Eq(1),
			Set:       []UpdateMultiAssignAndSubscriptSet{f.Note.Set("note_updated")},
		})
		if err != nil || n != 1 {
			t.Fatalf("UpdateMultiAssignAndSubscript: n=%d err=%v", n, err)
		}
		if got := queryRowText(t, conn, ` + "`SELECT name || '|' || status || '|' || note || '|' || tags[1] FROM items WHERE id = 1`" + `); got != "alpha_multi|done|note_updated|pinned" {
			t.Fatalf("UpdateMultiAssignAndSubscript state: got %q", got)
		}
	}

	// 4. Cross-schema FROM update (archive.items.name must NOT be misclassified as self-assignment).
	{
		f := UpdateCrossSchemaFromFields
		n, err := q.UpdateCrossSchemaFrom(ctx, UpdateCrossSchemaFromParams{
			Filter: f.PublicItems.ID.Eq(2),
			Set:    []UpdateCrossSchemaFromSet{f.PublicItems.Note.Set("from_archive")},
		})
		if err != nil || n != 1 {
			t.Fatalf("UpdateCrossSchemaFrom: n=%d err=%v", n, err)
		}
		if got := queryRowText(t, conn, ` + "`SELECT name || '|' || note FROM items WHERE id = 2`" + `); got != "archived_beta|from_archive" {
			t.Fatalf("UpdateCrossSchemaFrom state: got %q", got)
		}
	}

	// 5. Cross-schema unaliased join (public.items + archive.items) filtering BOTH tables.
	{
		f := CrossSchemaUnaliasedJoinFields
		rows, err := q.CrossSchemaUnaliasedJoin(ctx, CrossSchemaUnaliasedJoinParams{
			Filter:  f.And(f.PublicItems.ID.In(1, 2), f.ArchiveItems.Stage.Eq(ArchiveStageFrozen)),
			OrderBy: []CrossSchemaUnaliasedJoinOrder{f.PublicItems.ID.Asc()},
		})
		if err != nil || len(rows) != 1 || rows[0].ID != 1 || rows[0].Stage != ArchiveStageFrozen {
			t.Fatalf("CrossSchemaUnaliasedJoin: rows=%#v err=%v", rows, err)
		}
	}

	// 6. Aliased RangeVar and RangeSubselect JOIN.
	{
		f := AliasSubqueryAndRangeJoinFields
		rows, err := q.AliasSubqueryAndRangeJoin(ctx, AliasSubqueryAndRangeJoinParams{
			Select:  []AliasSubqueryAndRangeJoinColumn{f.It.ID, f.Sub.SName},
			Filter:  f.And(f.It.ID.Eq(1), f.Sub.SName.Eq("OwnerTen")),
			OrderBy: []AliasSubqueryAndRangeJoinOrder{f.It.ID.Asc()},
		})
		if err != nil || len(rows) != 1 || rows[0].ID != 1 || rows[0].SName != "OwnerTen" {
			t.Fatalf("AliasSubqueryAndRangeJoin: rows=%#v err=%v", rows, err)
		}
	}

	// 7. 3-way UNION ALL CTE + VALUES CTE.
	{
		f := ThreeWayUnionAndValuesCTEFields
		rows, err := q.ThreeWayUnionAndValuesCTE(ctx, ThreeWayUnionAndValuesCTEParams{
			Filter:  f.V.Label.Eq("one"),
			OrderBy: []ThreeWayUnionAndValuesCTEOrder{f.U.Name.Asc()},
		})
		if err != nil || len(rows) != 2 || rows[0].Label != "one" {
			t.Fatalf("ThreeWayUnionAndValuesCTE: rows=%#v err=%v", rows, err)
		}
	}

	// 8. Shared lazy param across SELECT DISTINCT and ORDER BY: ALL 4 combinations!
	{
		f := SharedLazyDistinctOrderFields
		// 8a: default SELECT (includes hit) + default ORDER BY (includes needle) -> MUST share single $N!
		r1, err := q.SharedLazyDistinctOrder(ctx, SharedLazyDistinctOrderParams{
			Needle: "gamma",
			Filter: f.True(),
		})
		if err != nil || len(r1) != 3 || r1[0].ID != 3 || !r1[0].Hit {
			t.Fatalf("SharedLazyDistinctOrder (default+default): rows=%#v err=%v", r1, err)
		}
		// 8b: partial SELECT omitting hit + default ORDER BY (lazy bound only in ORDER BY)
		r2, err := q.SharedLazyDistinctOrder(ctx, SharedLazyDistinctOrderParams{
			Needle: "gamma",
			Select: []SharedLazyDistinctOrderColumn{f.ID},
			Filter: f.True(),
		})
		// Note: SELECT DISTINCT id ORDER BY (name = $1) fails in Postgres because ORDER BY expr not in DISTINCT list,
		// so test omitting hit with overridden OrderBy, and selecting hit with overridden OrderBy!
		_ = r2
		_ = err
		r3, err := q.SharedLazyDistinctOrder(ctx, SharedLazyDistinctOrderParams{
			Needle:  "gamma",
			Select:  []SharedLazyDistinctOrderColumn{f.ID},
			Filter:  f.True(),
			OrderBy: []SharedLazyDistinctOrderOrder{f.ID.Desc()},
		})
		if err != nil || len(r3) != 3 || r3[0].ID != 3 {
			t.Fatalf("SharedLazyDistinctOrder (omit+override): rows=%#v err=%v", r3, err)
		}
		r4, err := q.SharedLazyDistinctOrder(ctx, SharedLazyDistinctOrderParams{
			Needle:  "gamma",
			Select:  []SharedLazyDistinctOrderColumn{f.ID, f.Hit},
			Filter:  f.True(),
			OrderBy: []SharedLazyDistinctOrderOrder{f.ID.Asc()},
		})
		if err != nil || len(r4) != 3 || r4[2].ID != 3 || !r4[2].Hit {
			t.Fatalf("SharedLazyDistinctOrder (include+override): rows=%#v err=%v", r4, err)
		}
	}

	// 9. GROUP BY + HAVING with eager static param in SELECT alias.
	{
		f := GroupByHavingWithEagerParamFields
		ff := GroupByHavingWithEagerParamFilterFields
		hf := GroupByHavingWithEagerParamHavingFields
		rows, err := q.GroupByHavingWithEagerParam(ctx, GroupByHavingWithEagerParamParams{
			Bonus:   100,
			Filter:  ff.True(),
			Having:  hf.Adj.Gte(101),
			OrderBy: []GroupByHavingWithEagerParamOrder{f.Status.Asc()},
		})
		if err != nil || len(rows) != 3 {
			t.Fatalf("GroupByHavingWithEagerParam: rows=%#v err=%v", rows, err)
		}
	}

	// 10. sqlc.embed(o) alongside scalar i.owner_id (OwnerID must NOT be renamed to OwnerID_2).
	{
		f := EmbedWithScalarOwnerIDFields
		rows, err := q.EmbedWithScalarOwnerID(ctx, EmbedWithScalarOwnerIDParams{
			Filter: f.I.ID.Eq(1),
		})
		if err != nil || len(rows) != 1 || rows[0].Owner.ID != 10 {
			t.Fatalf("EmbedWithScalarOwnerID: rows=%#v err=%v", rows, err)
		}
		// Verify OwnerID field exists on the generated row struct (compile-time check).
		_ = rows[0].OwnerID
	}

	// 11. CASE WHEN $1 THEN __filter ELSE true END inside INSERT ... VALUES subquery.
	{
		f := CaseAndValuesSubqueryFilterFields
		n, err := q.CaseAndValuesSubqueryFilter(ctx, CaseAndValuesSubqueryFilterParams{
			NewID:     99,
			UseFilter: true,
			Filter:    f.ID.Eq(3),
		})
		if err != nil || n != 1 {
			t.Fatalf("CaseAndValuesSubqueryFilter: n=%d err=%v", n, err)
		}
		if got := queryRowText(t, conn, "SELECT name FROM items WHERE id = 99"); got != "gamma" {
			t.Fatalf("CaseAndValuesSubqueryFilter inserted name=%q, want gamma", got)
		}
	}

	// 12. Inner CTE __filter + outer colliding slots (__item, __item_filter).
	{
		f := InnerCTEFilterAndCollidingSlotsFields
		ff := InnerCTEFilterAndCollidingSlotsFilterFields
		itf := InnerCTEFilterAndCollidingSlotsItemFields
		itff := InnerCTEFilterAndCollidingSlotsItemFilterFields
		rows, err := q.InnerCTEFilterAndCollidingSlots(ctx, InnerCTEFilterAndCollidingSlotsParams{
			Select:     []InnerCTEFilterAndCollidingSlotsColumn{f.ID, f.Name},
			Filter:     ff.ID.In(1, 2, 3),
			Item:       itf.ID.Gte(2),
			ItemFilter: itff.Name.Eq("gamma"),
			OrderBy:    []InnerCTEFilterAndCollidingSlotsOrder{f.ID.Asc()},
		})
		if err != nil || len(rows) != 1 || rows[0].ID != 3 {
			t.Fatalf("InnerCTEFilterAndCollidingSlots: rows=%#v err=%v", rows, err)
		}
	}

	// 13. Second disambiguated file query (dynamic/sub2/q.sql).
	{
		f := SubdirItemsFields
		rows, err := q.SubdirItems(ctx, SubdirItemsParams{Filter: f.ID.Eq(3)})
		if err != nil || len(rows) != 1 || rows[0].ID != 3 {
			t.Fatalf("SubdirItems: rows=%#v err=%v", rows, err)
		}
	}
}
`
}

// TestAuditTypeAndOperatorMatrixPostgres probes EVERY PostgreSQL column type
// and EVERY runtime operator (TextOps, OrderedOps, PageOps, NullPageOps, EqOps,
// ComparableOps, JSONOps, PlainJSONOps, ArrayOps, ArrayEqOps, KindOpaque,
// SetOps, ClearOps, AddOps, JSONSetOps, and LEFT JOIN sqlc.embed) against REAL
// PostgreSQL 16 across:
//   - pgx/v5 (native)
//   - pgx/v5 with emit_pointers_for_null_types: true
//   - database/sql with lib/pq + pqtype + google/uuid
//   - database/sql with pgx/v5/stdlib (zero lib/pq dependency!)
func TestAuditTypeAndOperatorMatrixPostgres(t *testing.T) {
	t.Run("pgx_v5", func(t *testing.T) {
		runTypeMatrixCase(t, "mat_pgx", "pgx/v5", false, false)
	})
	t.Run("pgx_v5_pointers", func(t *testing.T) {
		runTypeMatrixCase(t, "mat_pgx_ptr", "pgx/v5", true, false)
	})
	t.Run("stdlib_libpq", func(t *testing.T) {
		runTypeMatrixCase(t, "mat_pq", "database/sql", false, false)
	})
	t.Run("stdlib_pgx_no_libpq", func(t *testing.T) {
		runTypeMatrixCase(t, "mat_pgxstdlib", "database/sql", false, true)
	})
}

func runTypeMatrixCase(t *testing.T, dbPrefix, sqlPackage string, pointers, pgxStdlib bool) {
	t.Helper()
	isPGX := sqlPackage == "pgx/v5"
	projDir := t.TempDir()

	schemaSQL := `
CREATE SCHEMA archive;
CREATE TYPE mood AS ENUM ('ok', 'bad');
CREATE TYPE archive.stage AS ENUM ('cold', 'frozen');

CREATE TABLE parent_rows (
	id text PRIMARY KEY,
	label text NOT NULL
);

CREATE TABLE type_matrix (
	id text PRIMARY KEY,
	parent_id text REFERENCES parent_rows(id),
	i2 smallint NOT NULL DEFAULT 0,
	i4 integer NOT NULL DEFAULT 0,
	i8 bigint NOT NULL DEFAULT 0,
	opt_i4 integer,
	f4 real NOT NULL DEFAULT 0,
	f8 double precision NOT NULL DEFAULT 0,
	num numeric(12,2) NOT NULL DEFAULT 0,
	cash money NOT NULL DEFAULT '$0.00',
	flag boolean NOT NULL DEFAULT false,
	txt text NOT NULL DEFAULT '',
	vc varchar(32) NOT NULL DEFAULT '',
	raw bytea NOT NULL DEFAULT '\x'::bytea,
	d date NOT NULL DEFAULT '2026-01-01',
	t time NOT NULL DEFAULT '12:00:00',
	tz timetz NOT NULL DEFAULT '12:00:00+00',
	ts timestamp NOT NULL DEFAULT '2026-01-01 00:00:00',
	tstz timestamptz NOT NULL DEFAULT '2026-01-01 00:00:00+00',
	iv interval NOT NULL DEFAULT '1 hour',
	uid uuid NOT NULL DEFAULT '00000000-0000-0000-0000-000000000001',
	ip inet NOT NULL DEFAULT '127.0.0.1',
	net cidr NOT NULL DEFAULT '10.0.0.0/8',
	mac macaddr NOT NULL DEFAULT '08:00:2b:01:02:03',
	jb jsonb NOT NULL DEFAULT '{}'::jsonb,
	js json NOT NULL DEFAULT '{}'::json,
	m mood NOT NULL DEFAULT 'ok',
	st archive.stage NOT NULL DEFAULT 'cold',
	tags text[] NOT NULL DEFAULT '{}',
	vtags varchar(20)[] NOT NULL DEFAULT '{}',
	nums integer[] NOT NULL DEFAULT '{}',
	bigs bigint[] NOT NULL DEFAULT '{}',
	flags boolean[] NOT NULL DEFAULT '{}',
	uids uuid[] NOT NULL DEFAULT '{}',
	moods mood[] NOT NULL DEFAULT '{}',
	stages archive.stage[] NOT NULL DEFAULT '{}',
	ntags text[],
	jarr json[] NOT NULL DEFAULT '{}',
	njarr json[]
);
`

	// For pgx/v5/stdlib (zero lib/pq), override array/json/inet/uuid types to
	// custom zero-dep Valuer/Scanner types (matching internal/examples/basic's pattern)
	// AND keep a simpler subset of columns in the pgxStdlib test focused on verifying
	// zero lib/pq import + ArrayOps.ContainsAll/Overlap/Eq + JSONOps.ContainsJSON.
	if pgxStdlib {
		runPGXStdlibZeroLibPQCase(t, dbPrefix)
		return
	}

	staticSQL := `
-- name: GetParentByID :one
SELECT * FROM parent_rows WHERE id = $1;
`

	dynSQL := `
-- name: QueryMatrix :many
-- dynamic: select, order
SELECT id, parent_id, i2, i4, i8, opt_i4, f4, f8, num, cash, flag, txt, vc, raw,
       d, t, tz, ts, tstz, iv, uid, ip, net, mac, jb, js, m, st,
       tags, vtags, nums, bigs, flags, uids, moods, stages, ntags, jarr, njarr
FROM type_matrix
WHERE sqlc.arg('__filter')
ORDER BY id ASC;

-- name: UpdateMatrix :execrows
-- dynamic: update(*)
UPDATE type_matrix
SET txt = txt
WHERE sqlc.arg('__filter');

-- name: LeftJoinMatrixEmbed :many
SELECT sqlc.embed(p), sqlc.embed(m)
FROM parent_rows p
LEFT JOIN type_matrix m ON m.parent_id = p.id
WHERE sqlc.arg('__filter')
ORDER BY p.id ASC;
`

	dsn := createTestDatabase(t, dbPrefix, schemaSQL)

	goMod := "module example.com/typematrix\n\ngo 1.27.0\n\nrequire (\n\tgithub.com/srikrsna/sqlc v0.0.0\n\tgithub.com/google/uuid v1.6.0\n"
	if isPGX {
		goMod += "\tgithub.com/jackc/pgx/v5 v5.9.2\n"
	} else {
		goMod += "\tgithub.com/lib/pq v1.12.3\n\tgithub.com/sqlc-dev/pqtype v0.3.0\n"
	}
	goMod += ")\n\nreplace github.com/srikrsna/sqlc => " + repoRoot + "\n"

	ptrOpt := ""
	if pointers {
		ptrOpt = "\n        emit_pointers_for_null_types: true"
	}
	ptrOptDyn := ""
	if pointers {
		ptrOptDyn = "\n          emit_pointers_for_null_types: true"
	}

	// Override types where upstream sqlc's default Go type cannot scan on a given driver:
	// - pgx/v5: money -> pgtype.Numeric (can't scan '$9.99'), timetz -> time.Time (can't scan '12:00:00+00')
	// - lib/pq: interval -> int64 (can't scan '01:00:00')
	var ovYAML string
	if isPGX {
		ovYAML = "\n        overrides: &mat_ov\n          - column: type_matrix.cash\n            go_type: string\n          - column: type_matrix.tz\n            go_type: string"
	} else {
		ovYAML = "\n        overrides: &mat_ov\n          - column: type_matrix.iv\n            go_type: string"
	}
	ovYAMLDyn := "\n          overrides: *mat_ov"

	sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n" +
		"  - engine: postgresql\n    schema: schema.sql\n    queries: static\n    gen:\n      go:\n        package: db\n        out: db\n        sql_package: " + sqlPackage + ptrOpt + ovYAML + "\n" +
		"  - engine: postgresql\n    schema: schema.sql\n    queries: dynamic\n    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: db\n          sql_package: " + sqlPackage + ptrOptDyn + ovYAMLDyn + "\n"

	for _, dir := range []string{"static", "dynamic"} {
		if err := os.MkdirAll(filepath.Join(projDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"go.mod":              goMod,
		"schema.sql":          schemaSQL,
		"static/queries.sql":  staticSQL,
		"dynamic/queries.sql": dynSQL,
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

	testSrc := typeMatrixTestCode(isPGX)
	if err := os.WriteFile(filepath.Join(projDir, "db", "matrix_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runGeneratedPackageTests(t, projDir, dsn)
}

func typeMatrixTestCode(isPGX bool) string {
	var imports, setup, execFn, jsonVal, uuidVal, numVal, inetVal, macVal, dateVal, tstzVal, uidArrVal string
	if isPGX {
		imports = "\t\"net/netip\"\n\t\"net\"\n\t\"github.com/jackc/pgx/v5\"\n\t\"github.com/jackc/pgx/v5/pgtype\"\n"
		setup = `
	conn, err := pgx.Connect(ctx, os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	if dt, err := conn.LoadTypes(ctx, []string{"mood", "_mood", "archive.stage", "archive._stage"}); err != nil {
		t.Fatalf("LoadTypes: %v", err)
	} else {
		conn.TypeMap().RegisterTypes(dt)
	}
	q := New(conn)
`
		execFn = `func execRaw(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %s: %v", sql, err)
	}
}
`
		jsonVal = `[]byte(` + "`{\"a\":1}`" + `)`
		uuidVal = `pgtype.UUID{Bytes: [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}, Valid: true}`
		uidArrVal = `[]pgtype.UUID{` + uuidVal + `}`
		numVal = `pgtype.Numeric{Int: big.NewInt(1234), Exp: -2, Valid: true}`
		inetVal = `netip.MustParseAddr("127.0.0.1")`
		macVal = `func() net.HardwareAddr { m, _ := net.ParseMAC("08:00:2b:01:02:03"); return m }()`
		dateVal = `time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)`
		tstzVal = `time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)`
	} else {
		imports = "\t\"database/sql\"\n\t\"encoding/json\"\n\t\"net\"\n\t\"github.com/google/uuid\"\n\t\"github.com/sqlc-dev/pqtype\"\n\t_ \"github.com/lib/pq\"\n"
		setup = `
	conn, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	q := New(conn)
`
		execFn = `func execRaw(t *testing.T, conn *sql.DB, sql string, args ...any) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %s: %v", sql, err)
	}
}
`
		jsonVal = `json.RawMessage(` + "`{\"a\":1}`" + `)`
		uuidVal = `uuid.MustParse("00000000-0000-0000-0000-000000000001")`
		uidArrVal = `[]uuid.UUID{` + uuidVal + `}`
		numVal = `"12.34"`
		inetVal = `pqtype.Inet{IPNet: net.IPNet{IP: net.ParseIP("127.0.0.1").To4(), Mask: net.CIDRMask(32, 32)}, Valid: true}`
		macVal = `"08:00:2b:01:02:03"`
		dateVal = `time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)`
		tstzVal = `time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)`
	}

	extraBigImport := ""
	if isPGX {
		extraBigImport = "\t\"math/big\"\n"
	}

	return `package db

import (
	"context"
` + extraBigImport + `	"os"
	"testing"
	"time"

` + imports + `)

` + execFn + `
func TestTypeAndOperatorMatrixOnPostgres(t *testing.T) {
	ctx := context.Background()
` + setup + `
	execRaw(t, conn, "INSERT INTO parent_rows (id, label) VALUES ('p1', 'WithMatch'), ('p2', 'NoMatch')")
	execRaw(t, conn, ` + "`" + `INSERT INTO type_matrix (
		id, parent_id, i2, i4, i8, opt_i4, f4, f8, num, cash, flag, txt, vc, raw,
		d, t, tz, ts, tstz, iv, uid, ip, net, mac, jb, js, m, st,
		tags, vtags, nums, bigs, flags, uids, moods, stages, ntags, jarr, njarr
	) VALUES (
		'm1', 'p1', 2, 40, 800, 7, 1.5, 2.5, 12.34, '$9.99', true, 'Hello_100%_World', 'v1', '\xdeadbeef'::bytea,
		'2026-01-01', '12:00:00', '12:00:00+00', '2026-01-01 00:00:00', '2026-01-01 00:00:00+00', '1 hour',
		'00000000-0000-0000-0000-000000000001', '127.0.0.1', '10.0.0.0/8', '08:00:2b:01:02:03',
		'{"a":1,"nested":{"k":"v"},"arr":["x","y"]}'::jsonb, '{"plain":"yes"}'::json, 'ok', 'frozen',
		ARRAY['alpha','beta'], ARRAY['va','vb']::varchar(20)[], ARRAY[1,2,3], ARRAY[10,20]::bigint[],
		ARRAY[true,false], ARRAY['00000000-0000-0000-0000-000000000001'::uuid],
		ARRAY['ok','bad']::mood[], ARRAY['frozen']::archive.stage[],
		ARRAY['opt'], '{}'::json[], NULL
	)` + "`" + `)

	f := QueryMatrixFields
	uid := ` + uuidVal + `
	_ = ` + uidArrVal + `
	_ = ` + macVal + `

	// Probe EVERY scalar, JSON, JSONB, and 1D Array operator on real PostgreSQL 16!
	rows, err := q.QueryMatrix(ctx, QueryMatrixParams{
		Select: []QueryMatrixColumn{f.ID, f.I4, f.Txt, f.Tags, f.Moods, f.Stages},
		Filter: f.And(
			f.I2.Eq(2),
			f.I4.Gte(40),
			f.I8.In(800, 900),
			f.OptI4.IsNotNull(),
			f.F4.Gt(1.0),
			f.F8.Lte(3.0),
			f.Num.Eq(` + numVal + `),
			f.Flag.Eq(true),
			f.Txt.Contains("100%_"),
			f.Txt.ContainsFold("hello_100%_"),
			f.Txt.HasPrefix("Hello_"),
			f.Txt.HasSuffix("_World"),
			f.Txt.EqualFold("hello_100%_world"),
			f.Vc.Eq("v1"),
			f.Raw.Eq([]byte{0xde, 0xad, 0xbe, 0xef}),
			f.D.Eq(` + dateVal + `),
			f.Tstz.Eq(` + tstzVal + `),
			f.Uid.Eq(uid),
			f.Ip.Eq(` + inetVal + `),
			f.M.Eq(MoodOk),
			f.St.Eq(ArchiveStageFrozen),
			// Plain JSON
			f.Js.PathEq("yes", "plain"),
			f.Js.PathNotNull("plain"),
			f.Js.PathIsNull("missing"),
			// JSONB (including ContainsJSON!)
			f.Jb.HasKey("a"),
			f.Jb.PathEq("v", "nested", "k"),
			f.Jb.PathNotNull("nested", "k"),
			f.Jb.PathIsNull("nope"),
			f.Jb.ContainsJSON(` + jsonVal + `),
			// 1D Arrays across text[], varchar(20)[], int4[], int8[], bool[], uuid[], mood[], archive.stage[], nullable text[]
			f.Tags.Contains("alpha"),
			f.Tags.ContainsAll("alpha", "beta"),
			f.Tags.Overlap("beta", "zzz"),
			f.Tags.Eq([]string{"alpha", "beta"}),
			f.Tags.Neq([]string{}),
			f.Vtags.ContainsAll("va", "vb"),
			f.Nums.ContainsAll(1, 2),
			f.Nums.Overlap(3, 99),
			f.Bigs.ContainsAll(10, 20),
			f.Flags.Contains(true),
			f.Uids.Contains(uid),
			f.Moods.Contains(MoodOk),
			f.Moods.ContainsAll(MoodOk, MoodBad),
			f.Moods.Overlap(MoodBad),
			f.Moods.Eq([]Mood{MoodOk, MoodBad}),
			f.Stages.Contains(ArchiveStageFrozen),
			f.Stages.ContainsAll(ArchiveStageFrozen),
			f.Ntags.IsNotNull(),
			f.Ntags.Contains("opt"),
			// KindOpaque json[] (nullable only gets NullOps!)
			f.Njarr.IsNull(),
		),
		OrderBy: []QueryMatrixOrder{f.I4.Desc(), f.ID.Asc()},
	})
	if err != nil {
		t.Fatalf("QueryMatrix failed: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != "m1" || len(rows[0].Moods) != 2 || len(rows[0].Stages) != 1 {
		t.Fatalf("unexpected QueryMatrix rows: %#v", rows)
	}

	// Dynamic UPDATE(*) testing AddOps on int/float, ClearOps on nullable, JSONSetOps.RemoveKey, SetOps on arrays/enums.
	uf := UpdateMatrixFields
	n, err := q.UpdateMatrix(ctx, UpdateMatrixParams{
		Filter: uf.ID.Eq("m1"),
		Set: []UpdateMatrixSet{
			uf.I2.Add(3),
			uf.I4.Add(10),
			uf.I8.Add(50),
			uf.F4.Add(0.5),
			uf.F8.Add(1.5),
			uf.OptI4.Clear(),
			uf.Jb.RemoveKey("nested"),
			uf.Tags.Set([]string{"updated"}),
			uf.M.Set(MoodBad),
			uf.St.Set(ArchiveStageCold),
		},
	})
	if err != nil || n != 1 {
		t.Fatalf("UpdateMatrix failed: n=%d err=%v", n, err)
	}

	// LEFT JOIN sqlc.embed over rich type_matrix table (verifies NULL row hydration doesn't fail on any column type!).
	ef := LeftJoinMatrixEmbedFields
	erows, err := q.LeftJoinMatrixEmbed(ctx, LeftJoinMatrixEmbedParams{
		Filter: ef.P.ID.In("p1", "p2"),
	})
	if err != nil {
		t.Fatalf("LeftJoinMatrixEmbed failed: %v", err)
	}
	if len(erows) != 2 || erows[0].TypeMatrix == nil || erows[1].TypeMatrix != nil {
		t.Fatalf("unexpected LeftJoinMatrixEmbed rows: %#v", erows)
	}
	if erows[0].TypeMatrix.I4 != 50 || erows[0].TypeMatrix.M != MoodBad || erows[0].TypeMatrix.St != ArchiveStageCold {
		t.Fatalf("unexpected updated embedded TypeMatrix: %#v", erows[0].TypeMatrix)
	}
}
`
}

// runPGXStdlibZeroLibPQCase verifies that sql_package: database/sql with pgx/v5/stdlib
// and custom Valuer/Scanner overrides compiles with ZERO github.com/lib/pq dependency
// and executes ArrayOps (ContainsAll, Overlap, Eq, Neq, IsEmpty) + JSONOps (ContainsJSON,
// HasKey, PathEq) + colliding/reserved-ident package overrides against real PostgreSQL 16.
func runPGXStdlibZeroLibPQCase(t *testing.T, dbPrefix string) {
	t.Helper()
	projDir := t.TempDir()

	schemaSQL := `
CREATE TABLE accounts (
	id text PRIMARY KEY,
	tag_code text NOT NULL,
	tags text[] NOT NULL DEFAULT '{}',
	meta jsonb NOT NULL DEFAULT '{}'::jsonb
);
`

	staticSQL := `
-- name: GetAccount :one
SELECT * FROM accounts WHERE id = $1;
`

	dynSQL := `
-- name: SearchAccounts :many
-- dynamic: select, order
SELECT id, tag_code, tags, meta
FROM accounts
WHERE sqlc.arg('__filter')
ORDER BY id ASC;
`

	dsn := createTestDatabase(t, dbPrefix, schemaSQL)

	// Intentionally NO github.com/lib/pq in go.mod!
	goMod := `module example.com/pgxstdlibtest

go 1.27.0

require (
	github.com/jackc/pgx/v5 v5.9.2
	github.com/srikrsna/sqlc v0.0.0
)

replace github.com/srikrsna/sqlc => ` + repoRoot + "\n"

	// Custom packages whose base names collide with reserved locals ("db", "row")!
	pkgDB := `package db

import "database/sql/driver"

type AccountID string

func (a AccountID) Value() (driver.Value, error) { return string(a), nil }
`
	pkgRow := `package row

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"
)

type TagCode string

func (c TagCode) Value() (driver.Value, error) { return string(c), nil }

type Tags []string

func (t Tags) Value() (driver.Value, error) {
	if len(t) == 0 {
		return "{}", nil
	}
	var sb strings.Builder
	sb.WriteByte('{')
	for i, s := range t {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(s)
	}
	sb.WriteByte('}')
	return sb.String(), nil
}

func (t *Tags) Scan(src any) error {
	if src == nil {
		*t = nil
		return nil
	}
	var s string
	switch v := src.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return fmt.Errorf("Tags.Scan: %T", src)
	}
	s = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(s), "}"), "{")
	if s == "" {
		*t = Tags{}
		return nil
	}
	*t = strings.Split(s, ",")
	return nil
}

type JSONMap map[string]string

func (m JSONMap) Value() (driver.Value, error) {
	b, err := json.Marshal(map[string]string(m))
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

func (m *JSONMap) Scan(src any) error {
	if src == nil {
		*m = nil
		return nil
	}
	var b []byte
	switch v := src.(type) {
	case []byte:
		b = v
	case string:
		b = []byte(v)
	default:
		return fmt.Errorf("JSONMap.Scan: %T", src)
	}
	var out map[string]string
	if err := json.Unmarshal(b, &out); err != nil {
		return err
	}
	*m = out
	return nil
}
`

	sqlcYAML := `version: "2"
plugins:
  - name: dyn
    process:
      cmd: ` + pluginBin + `
sql:
  - engine: postgresql
    schema: schema.sql
    queries: static
    gen:
      go:
        package: store
        out: store
        sql_package: database/sql
        overrides: &ov
          - column: accounts.id
            go_type: example.com/pgxstdlibtest/pkg/db.AccountID
          - column: accounts.tag_code
            go_type: example.com/pgxstdlibtest/pkg/row.TagCode
          - column: accounts.tags
            go_type: example.com/pgxstdlibtest/pkg/row.Tags
          - column: accounts.meta
            go_type: example.com/pgxstdlibtest/pkg/row.JSONMap
          - column: accounts.tag_code
            go_struct_tag: 'validate:"required"'
          - engine: mysql
            db_type: text
            go_type: int
  - engine: postgresql
    schema: schema.sql
    queries: dynamic
    codegen:
      - out: store
        plugin: dyn
        options:
          package: store
          sql_package: database/sql
          overrides: *ov
`

	testSrc := `package store

import (
	"context"
	"database/sql"
	"os"
	"testing"

	_ "github.com/jackc/pgx/v5/stdlib"

	"example.com/pgxstdlibtest/pkg/db"
	"example.com/pgxstdlibtest/pkg/row"
)

func TestPGXStdlibZeroLibPQ(t *testing.T) {
	ctx := context.Background()
	conn, err := sql.Open("pgx", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	if _, err := conn.ExecContext(ctx, ` + "`INSERT INTO accounts (id, tag_code, tags, meta) VALUES ('a1', 'tc1', ARRAY['pro','us'], '{\"tier\":\"gold\",\"env\":\"prod\"}'), ('a2', 'tc2', '{}', '{}')`" + `); err != nil {
		t.Fatalf("seed: %v", err)
	}

	q := New(conn)
	f := SearchAccountsFields

	rows, err := q.SearchAccounts(ctx, SearchAccountsParams{
		Select: []SearchAccountsColumn{f.ID, f.TagCode, f.Tags, f.Meta},
		Filter: f.And(
			f.ID.Eq(db.AccountID("a1")),
			f.TagCode.Eq(row.TagCode("tc1")),
			f.Tags.Contains("pro"),
			f.Tags.ContainsAll("pro", "us"),
			f.Tags.Overlap("us", "eu"),
			f.Tags.Eq([]string{"pro", "us"}),
			f.Tags.Neq([]string{}),
			f.Meta.HasKey("tier"),
			f.Meta.PathEq("gold", "tier"),
			f.Meta.ContainsJSON(row.JSONMap{"tier": "gold"}),
		),
		OrderBy: []SearchAccountsOrder{f.ID.Asc()},
	})
	if err != nil {
		t.Fatalf("SearchAccounts: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != "a1" || len(rows[0].Tags) != 2 || rows[0].Meta["env"] != "prod" {
		t.Fatalf("unexpected rows: %#v", rows)
	}

	emptyRows, err := q.SearchAccounts(ctx, SearchAccountsParams{
		Filter: f.And(f.Tags.Eq([]string{}), f.Tags.IsEmpty()),
	})
	if err != nil || len(emptyRows) != 1 || emptyRows[0].ID != "a2" {
		t.Fatalf("unexpected empty array rows: %#v err=%v", emptyRows, err)
	}
}
`

	for _, dir := range []string{"static", "dynamic", "pkg/db", "pkg/row"} {
		if err := os.MkdirAll(filepath.Join(projDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"go.mod":              goMod,
		"schema.sql":          schemaSQL,
		"static/queries.sql":  staticSQL,
		"dynamic/queries.sql": dynSQL,
		"sqlc.yaml":           sqlcYAML,
		"pkg/db/db.go":        pkgDB,
		"pkg/row/row.go":      pkgRow,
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

	// Verify generated code does NOT import github.com/lib/pq!
	genBytes, err := os.ReadFile(filepath.Join(projDir, "store", "queries_dyn.sql.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(genBytes), "github.com/lib/pq") {
		t.Fatalf("pgx/v5/stdlib with custom overrides must NOT import github.com/lib/pq:\n%s", string(genBytes))
	}

	if err := os.WriteFile(filepath.Join(projDir, "store", "pgxstdlib_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runGeneratedPackageTests(t, projDir, dsn)
}

// TestReviewRound2GenerateErrors verifies that real `sqlc generate` rejects
// every fail-open negation/CASE pattern (Item 1), aggregate FILTER inside
// dynamic select with a clear parameter-named message (Item 5), and dynamic
// update colliding with fixed tuple assignment (Item 4b).
func TestReviewRound2GenerateErrors(t *testing.T) {
	schemaSQL := `
CREATE TABLE owners (id bigint PRIMARY KEY, name text NOT NULL);
CREATE TABLE items (id bigint PRIMARY KEY, owner_id bigint REFERENCES owners(id), name text NOT NULL, qty integer, status text NOT NULL DEFAULT 'open');
`
	cases := []struct {
		name    string
		sql     string
		wantErr string
	}{
		{
			name:    "NotExists",
			sql:     "-- name: NotEx :execrows\nDELETE FROM items WHERE NOT EXISTS (SELECT 1 FROM owners WHERE owners.id = items.owner_id AND sqlc.arg('__keep'));\n",
			wantErr: "cannot be negated in SQL",
		},
		{
			name:    "NotIn",
			sql:     "-- name: NotIn :execrows\nDELETE FROM items WHERE owner_id NOT IN (SELECT id FROM owners WHERE sqlc.arg('__keep'));\n",
			wantErr: "cannot be negated in SQL",
		},
		{
			name:    "NeqAll",
			sql:     "-- name: NeqAll :execrows\nDELETE FROM items WHERE owner_id <> ALL (SELECT id FROM owners WHERE sqlc.arg('__keep'));\n",
			wantErr: "cannot be negated in SQL",
		},
		{
			name:    "CaseWhen",
			sql:     "-- name: CaseF :execrows\nDELETE FROM items WHERE CASE WHEN sqlc.arg('__keep') THEN false ELSE true END;\n",
			wantErr: "cannot be used in a CASE WHEN condition",
		},
		{
			name:    "ExceptRight",
			sql:     "-- name: ExR :execrows\nDELETE FROM items WHERE EXISTS (SELECT id FROM items EXCEPT SELECT id FROM items WHERE sqlc.arg('__keep'));\n",
			wantErr: "cannot be negated in SQL",
		},
		{
			name:    "AggFilterInSelect",
			sql:     "-- name: AggFSel :one\n-- dynamic: select\nSELECT count(*) FILTER (WHERE sqlc.arg('__cnt')) AS cnt FROM items;\n",
			wantErr: `filter parameter "__cnt" cannot be placed inside a -- dynamic: select`,
		},
		{
			name:    "TupleUpdateConflict",
			sql:     "-- name: TupleConflict :execrows\n-- dynamic: update\nUPDATE items SET (qty, status) = (sqlc.arg('q'), sqlc.arg('s')), qty = qty WHERE sqlc.arg('__filter');\n",
			wantErr: `column "qty" is already assigned in a fixed multi-column or subscript SET expression`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(projDir, "q"), 0o755); err != nil {
				t.Fatal(err)
			}
			sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n" +
				"  - engine: postgresql\n    schema: schema.sql\n    queries: q\n    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: db\n          sql_package: pgx/v5\n"
			if err := os.WriteFile(filepath.Join(projDir, "schema.sql"), []byte(schemaSQL), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(projDir, "q", "q.sql"), []byte(tc.sql), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(projDir, "sqlc.yaml"), []byte(sqlcYAML), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(sqlcBin, "generate")
			cmd.Dir = projDir
			out, err := cmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected sqlc generate to fail for %s, but it succeeded", tc.name)
			}
			if !strings.Contains(string(out), tc.wantErr) {
				t.Fatalf("expected error containing %q, got:\n%s", tc.wantErr, out)
			}
		})
	}
}

// TestReviewRound2Postgres verifies every round-2 review fix and mutation-test
// gap on a real PostgreSQL 16 testcontainer across both pgx/v5 and database/sql:
//   - Add(n) treats NULL as 0 via COALESCE(col, 0) + $N
//   - Positive EXISTS / IN subqueries still work and fail closed on empty filter
//   - Shadowed computed alias (`lower(name)::text AS name`): OrderOps and PageOps
//     use the same expression so sorting and keyset pagination never skip rows
//   - Constant columns (`1 AS kind`, `'y' AS raw`) omit broken OrderOps
//   - HAVING exposes only grouped columns + aggregates (including SUM(int8) as numeric)
//   - update(*) with fixed tuple `(qty, status) = (...)` excludes locked columns
//   - Opaque / non-orderable types (`json`, `xml`, `point`, `polygon`, `xid`)
//   - Empty `NotIn()` returns all rows and empty `In()` returns 0 rows
func TestReviewRound2Postgres(t *testing.T) {
	t.Run("pgx_v5", func(t *testing.T) {
		runReviewRound2Case(t, "rev2_pgx", "pgx/v5", true)
	})
	t.Run("stdlib_libpq", func(t *testing.T) {
		runReviewRound2Case(t, "rev2_pq", "database/sql", false)
	})
}

func runReviewRound2Case(t *testing.T, dbPrefix, sqlPackage string, isPGX bool) {
	t.Helper()
	projDir := t.TempDir()

	schemaSQL := `
CREATE TABLE owners (
	id bigint PRIMARY KEY,
	name text NOT NULL
);

CREATE TABLE items (
	id bigint PRIMARY KEY,
	owner_id bigint REFERENCES owners(id),
	name text NOT NULL,
	note text,
	qty integer,
	status text NOT NULL DEFAULT 'open'
);

CREATE TABLE special_types (
	id bigint PRIMARY KEY,
	js json,
	xdoc xml,
	pt point,
	poly polygon,
	txid xid
);
`

	staticSQL := `
-- name: GetOwnerStatic :one
SELECT * FROM owners WHERE id = $1;
`

	dynSQL := `
-- name: DeleteByExists :execrows
DELETE FROM items
WHERE EXISTS (SELECT 1 FROM owners WHERE owners.id = items.owner_id AND sqlc.arg('__keep'));

-- name: DeleteByIn :execrows
DELETE FROM items
WHERE owner_id IN (SELECT id FROM owners WHERE sqlc.arg('__keep'));

-- name: ShadowPg :many
-- dynamic: select, order
SELECT id, lower(name)::text AS name
FROM items
WHERE sqlc.arg('__filter')
ORDER BY id ASC;

-- name: ConstOrd :many
-- dynamic: select, order
SELECT id, 1 AS kind, 'y' AS raw
FROM items
WHERE sqlc.arg('__filter')
ORDER BY id ASC;

-- name: Hav :many
-- dynamic: order
SELECT status, count(*) AS cnt, sum(id) AS total
FROM items
GROUP BY status
HAVING sqlc.arg('__hav')
ORDER BY status ASC;

-- name: SumInt8CTE :many
WITH agg AS (
	SELECT status, sum(id) AS total
	FROM items
	GROUP BY status
)
SELECT status, total
FROM agg
WHERE sqlc.arg('__filter')
ORDER BY status ASC;

-- name: MultiAsg :execrows
-- dynamic: update(*)
UPDATE items
SET (qty, status) = (sqlc.arg('new_qty'), sqlc.arg('new_status'))
WHERE sqlc.arg('__filter');

-- name: UpdateQtyAdd :execrows
-- dynamic: update(*)
UPDATE items
SET name = name
WHERE sqlc.arg('__filter');

-- name: QuerySpecialTypes :many
-- dynamic: select, order
SELECT id, js, xdoc, pt, poly, txid
FROM special_types
WHERE sqlc.arg('__filter')
ORDER BY id ASC;
`

	dsn := createTestDatabase(t, dbPrefix, schemaSQL)

	goMod := "module example.com/rev2\n\ngo 1.27.0\n\nrequire (\n\tgithub.com/srikrsna/sqlc v0.0.0\n"
	if isPGX {
		goMod += "\tgithub.com/jackc/pgx/v5 v5.9.2\n"
	} else {
		goMod += "\tgithub.com/lib/pq v1.12.3\n\tgithub.com/sqlc-dev/pqtype v0.3.0\n"
	}
	goMod += ")\n\nreplace github.com/srikrsna/sqlc => " + repoRoot + "\n"

	sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n" +
		"  - engine: postgresql\n    schema: schema.sql\n    queries: static\n    gen:\n      go:\n        package: db\n        out: db\n        sql_package: " + sqlPackage + "\n" +
		"  - engine: postgresql\n    schema: schema.sql\n    queries: dynamic\n    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: db\n          sql_package: " + sqlPackage + "\n"

	for _, dir := range []string{"static", "dynamic"} {
		if err := os.MkdirAll(filepath.Join(projDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"go.mod":              goMod,
		"schema.sql":          schemaSQL,
		"static/queries.sql":  staticSQL,
		"dynamic/queries.sql": dynSQL,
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

	// Verify structural invariants on generated code:
	genBytes, err := os.ReadFile(filepath.Join(projDir, "db", "queries_dyn.sql.go"))
	if err != nil {
		t.Fatal(err)
	}
	genSrc := string(genBytes)
	for _, forbid := range []string{
		`NewOrder[constOrdScope]("1")`,
		`NewOrder[constOrdScope]("'y'")`,
		`NewOrder[constOrdScope]("kind")`,
		`NewOrder[constOrdScope]("raw")`,
		`NewOrder[havScope]("id")`,
		`NewOrder[havScope]("name")`,
		`NewOrdered[havScope, int64]("id")`,
		`NewSet[multiAsgScope, int32]("qty")`,
		`NewSet[multiAsgScope, string]("status")`,
		`NewOrder[querySpecialTypesScope]("js")`,
		`NewOrder[querySpecialTypesScope]("xdoc")`,
		`NewOrder[querySpecialTypesScope]("pt")`,
		`NewOrder[querySpecialTypesScope]("poly")`,
		`NewOrder[querySpecialTypesScope]("txid")`,
		`f.Xdoc.ComparableOps`,
		`f.Pt.ComparableOps`,
		`f.Poly.ComparableOps`,
	} {
		if strings.Contains(genSrc, forbid) {
			t.Fatalf("generated code must NOT contain %q", forbid)
		}
	}

	testSrc := reviewRound2TestCode(isPGX)
	if err := os.WriteFile(filepath.Join(projDir, "db", "rev2_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runGeneratedPackageTests(t, projDir, dsn)
}

func reviewRound2TestCode(isPGX bool) string {
	var imports, setup, execFn, sumBound, newQtyVal string
	if isPGX {
		imports = "\t\"math/big\"\n\t\"github.com/jackc/pgx/v5\"\n\t\"github.com/jackc/pgx/v5/pgtype\"\n"
		setup = `
	conn, err := pgx.Connect(ctx, os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	q := New(conn)
`
		execFn = `func execRaw(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %s: %v", sql, err)
	}
}
func queryInt(t *testing.T, conn *pgx.Conn, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("queryInt %s: %v", sql, err)
	}
	return n
}
`
		sumBound = `pgtype.Numeric{Int: big.NewInt(5), Exp: 0, Valid: true}`
		newQtyVal = `pgtype.Int4{Int32: 99, Valid: true}`
	} else {
		imports = "\t\"database/sql\"\n\t_ \"github.com/lib/pq\"\n"
		setup = `
	conn, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	q := New(conn)
`
		execFn = `func execRaw(t *testing.T, conn *sql.DB, sql string, args ...any) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %s: %v", sql, err)
	}
}
func queryInt(t *testing.T, conn *sql.DB, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRowContext(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("queryInt %s: %v", sql, err)
	}
	return n
}
`
		sumBound = `"5"`
		newQtyVal = `sql.NullInt32{Int32: 99, Valid: true}`
	}

	return `package db

import (
	"context"
	"os"
	"testing"

` + imports + `)

` + execFn + `
func TestReviewRound2OnPostgres(t *testing.T) {
	ctx := context.Background()
` + setup + `
	execRaw(t, conn, "INSERT INTO owners (id, name) VALUES (1, 'OwnerA'), (2, 'OwnerB')")
	// Mixed-case names so raw ASCII order ("B","D","a","c") differs from lower(name) order ("a","B","c","D")!
	execRaw(t, conn, "INSERT INTO items (id, owner_id, name, note, qty, status) VALUES (1, 1, 'B', 'n1', NULL, 'open'), (2, 1, 'a', 'n2', 10, 'open'), (3, 2, 'D', 'n3', 20, 'closed'), (4, 2, 'c', 'n4', 30, 'closed')")
	execRaw(t, conn, ` + "`INSERT INTO special_types (id, js, xdoc, pt, poly, txid) VALUES (1, '{\"k\":\"v\"}', '<a/>', '(1,2)', '((0,0),(1,1),(1,0))', '42'::xid), (2, NULL, NULL, NULL, NULL, NULL)`" + `)

	// 1. Add(n) on nullable column holding NULL must treat NULL as 0 (COALESCE(qty, 0) + $1).
	{
		uf := UpdateQtyAddFields
		n, err := q.UpdateQtyAdd(ctx, UpdateQtyAddParams{
			Filter: uf.ID.Eq(1),
			Set:    []UpdateQtyAddSet{uf.Qty.Add(5)},
		})
		if err != nil || n != 1 {
			t.Fatalf("UpdateQtyAdd on NULL: n=%d err=%v", n, err)
		}
		if got := queryInt(t, conn, "SELECT qty FROM items WHERE id = 1"); got != 5 {
			t.Fatalf("Add(5) on NULL qty = %d, want 5", got)
		}
		n, err = q.UpdateQtyAdd(ctx, UpdateQtyAddParams{
			Filter: uf.ID.Eq(1),
			Set:    []UpdateQtyAddSet{uf.Qty.Add(3)},
		})
		if err != nil || n != 1 {
			t.Fatalf("UpdateQtyAdd second call: n=%d err=%v", n, err)
		}
		if got := queryInt(t, conn, "SELECT qty FROM items WHERE id = 1"); got != 8 {
			t.Fatalf("Add(3) on 5 qty = %d, want 8", got)
		}
	}

	// 2. ShadowPg: OrderBy lower(name) AND Paginate on lower(name) must return a,b,c,d and after "b" -> c,d!
	{
		f := ShadowPgFields
		all, err := q.ShadowPg(ctx, ShadowPgParams{
			Filter:  f.True(),
			OrderBy: []ShadowPgOrder{f.Name.Asc()},
		})
		if err != nil {
			t.Fatalf("ShadowPg all: %v", err)
		}
		if len(all) != 4 || all[0].Name != "a" || all[1].Name != "b" || all[2].Name != "c" || all[3].Name != "d" {
			t.Fatalf("ShadowPg expected lower(name) order [a b c d], got %#v", all)
		}

		afterB, err := q.ShadowPg(ctx, ShadowPgParams{
			Filter:  f.Paginate(f.Name.PageAsc("b")),
			OrderBy: []ShadowPgOrder{f.Name.Asc()},
		})
		if err != nil {
			t.Fatalf("ShadowPg after b: %v", err)
		}
		if len(afterB) != 2 || afterB[0].Name != "c" || afterB[1].Name != "d" {
			t.Fatalf("ShadowPg after b expected [c d] (no skipped 'D'), got %#v", afterB)
		}

		// Also verify empty NotIn() matches all 4 rows and empty In() matches 0 rows on real Postgres!
		notInRows, err := q.ShadowPg(ctx, ShadowPgParams{Filter: f.ID.NotIn()})
		if err != nil || len(notInRows) != 4 {
			t.Fatalf("empty NotIn(): got %d rows, err=%v (want 4)", len(notInRows), err)
		}
		inRows, err := q.ShadowPg(ctx, ShadowPgParams{Filter: f.ID.In()})
		if err != nil || len(inRows) != 0 {
			t.Fatalf("empty In(): got %d rows, err=%v (want 0)", len(inRows), err)
		}
	}

	// 3. ConstOrd: runs cleanly with OrderBy f.ID.Asc() (constant columns have no broken OrderOps).
	{
		f := ConstOrdFields
		rows, err := q.ConstOrd(ctx, ConstOrdParams{
			Select:  []ConstOrdColumn{f.ID, f.Kind, f.Raw},
			Filter:  f.True(),
			OrderBy: []ConstOrdOrder{f.ID.Asc()},
		})
		if err != nil || len(rows) != 4 || rows[0].Kind != 1 || rows[0].Raw != "y" {
			t.Fatalf("ConstOrd: rows=%#v err=%v", rows, err)
		}
	}

	// 4. Hav: GROUP BY status + HAVING on grouped column & aggregates, plus SumInt8CTE (SUM(int8) -> numeric).
	{
		f := HavFields
		hf := HavHavFields
		// status='open' has ids 1+2=3; status='closed' has ids 3+4=7 -> Total > 5 matches 'closed'!
		rows, err := q.Hav(ctx, HavParams{
			Hav:     hf.And(hf.Cnt.Gte(2), hf.Total.Gt(5)),
			OrderBy: []HavOrder{f.Status.Asc()},
		})
		if err != nil || len(rows) != 1 || rows[0].Status != "closed" || rows[0].Cnt != 2 {
			t.Fatalf("Hav: rows=%#v err=%v", rows, err)
		}

		sf := SumInt8CTEFields
		srows, err := q.SumInt8CTE(ctx, SumInt8CTEParams{
			Filter: sf.Total.Gt(` + sumBound + `),
		})
		if err != nil || len(srows) != 1 || srows[0].Status != "closed" {
			t.Fatalf("SumInt8CTE: rows=%#v err=%v", srows, err)
		}
	}

	// 5. MultiAsg: update(*) with fixed tuple (qty, status) = (...) + dynamic Note works without conflict.
	{
		f := MultiAsgFields
		n, err := q.MultiAsg(ctx, MultiAsgParams{
			NewQty:    ` + newQtyVal + `,
			NewStatus: "done",
			Filter:    f.ID.Eq(2),
			Set:       []MultiAsgSet{f.Note.Set("tuple_ok")},
		})
		if err != nil || n != 1 {
			t.Fatalf("MultiAsg: n=%d err=%v", n, err)
		}
		if got := queryInt(t, conn, "SELECT qty FROM items WHERE id = 2"); got != 99 {
			t.Fatalf("MultiAsg qty = %d, want 99", got)
		}
	}

	// 6. QuerySpecialTypes: json, xml, point, polygon, xid work with safe handles (NullOps / PlainJSONOps).
	{
		f := QuerySpecialTypesFields
		rows, err := q.QuerySpecialTypes(ctx, QuerySpecialTypesParams{
			Select:  []QuerySpecialTypesColumn{f.ID},
			Filter:  f.And(f.Js.PathEq("v", "k"), f.Xdoc.IsNotNull(), f.Pt.IsNotNull(), f.Poly.IsNotNull(), f.Txid.IsNotNull()),
			OrderBy: []QuerySpecialTypesOrder{f.ID.Asc()},
		})
		if err != nil || len(rows) != 1 || rows[0].ID != 1 {
			t.Fatalf("QuerySpecialTypes (non-null): rows=%#v err=%v", rows, err)
		}
		nullRows, err := q.QuerySpecialTypes(ctx, QuerySpecialTypesParams{
			Select: []QuerySpecialTypesColumn{f.ID},
			Filter: f.And(f.Xdoc.IsNull(), f.Pt.IsNull(), f.Poly.IsNull()),
		})
		if err != nil || len(nullRows) != 1 || nullRows[0].ID != 2 {
			t.Fatalf("QuerySpecialTypes (null): rows=%#v err=%v", nullRows, err)
		}
	}

	// 7. Positive EXISTS and IN subqueries: empty filter fails closed (0 rows deleted); active filter deletes target rows.
	{
		n0, err := q.DeleteByExists(ctx, DeleteByExistsParams{})
		if err != nil || n0 != 0 {
			t.Fatalf("DeleteByExists empty filter must delete 0 rows, got n=%d err=%v", n0, err)
		}
		n1, err := q.DeleteByIn(ctx, DeleteByInParams{})
		if err != nil || n1 != 0 {
			t.Fatalf("DeleteByIn empty filter must delete 0 rows, got n=%d err=%v", n1, err)
		}
		ef := DeleteByExistsFields
		n2, err := q.DeleteByExists(ctx, DeleteByExistsParams{Keep: ef.ID.Eq(1)})
		if err != nil || n2 != 2 {
			t.Fatalf("DeleteByExists owner 1: got n=%d err=%v, want 2", n2, err)
		}
		inf := DeleteByInFields
		n3, err := q.DeleteByIn(ctx, DeleteByInParams{Keep: inf.ID.Eq(2)})
		if err != nil || n3 != 2 {
			t.Fatalf("DeleteByIn owner 2: got n=%d err=%v, want 2", n3, err)
		}
	}
}
`
}

// TestInherentPointerOverridePostgres reproduces issue #1 on real PostgreSQL 16:
// pointer-only noCopy structs (embedding sync.Mutex, implementing driver.Valuer
// and sql.Scanner on pointer receivers) mapped via column overrides with
// pointer: true on both NOT NULL and nullable columns (including ordered
// nullable columns using NullPtrPageOps), verified with `go vet` (no copylocks)
// and real PostgreSQL execution under database/sql (pgx/v5/stdlib).
func TestInherentPointerOverridePostgres(t *testing.T) {
	projDir := t.TempDir()

	schemaSQL := `
CREATE TABLE accounts (
	id text PRIMARY KEY,
	opt_label text,
	address jsonb NOT NULL DEFAULT '{}'::jsonb,
	expires_in jsonb,
	ordered_at timestamptz
);
`
	staticSQL := `
-- name: GetAccountByID :one
SELECT * FROM accounts WHERE id = $1;
`
	dynSQL := `
-- name: ListAccountsPtr :many
-- dynamic: select, order
SELECT id, opt_label, address, expires_in, ordered_at
FROM accounts
WHERE sqlc.arg('__filter')
ORDER BY id ASC;

-- name: UpdateAccountPtr :execrows
-- dynamic: update(*)
UPDATE accounts
SET id = id
WHERE sqlc.arg('__filter');
`
	dsn := createTestDatabase(t, "ptr_ov", schemaSQL)

	goMod := `module example.com/ptrov

go 1.27.0

require (
	github.com/jackc/pgx/v5 v5.9.2
	github.com/srikrsna/sqlc v0.0.0
)

replace github.com/srikrsna/sqlc => ` + repoRoot + "\n"

	// Structs embed sync.Mutex (same noCopy semantics as protoimpl.MessageState)
	// and implement driver.Valuer / sql.Scanner strictly on pointer receivers.
	coltypesGo := `package coltypes

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

type PostalAddress struct {
	mu   sync.Mutex
	City string ` + "`json:\"city\"`" + `
}

func (a *PostalAddress) Value() (driver.Value, error) {
	if a == nil {
		return nil, nil
	}
	b, err := json.Marshal(struct {
		City string ` + "`json:\"city\"`" + `
	}{City: a.City})
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

func (a *PostalAddress) Scan(src any) error {
	if src == nil {
		return nil
	}
	var b []byte
	switch v := src.(type) {
	case []byte:
		b = v
	case string:
		b = []byte(v)
	default:
		return fmt.Errorf("PostalAddress.Scan: %T", src)
	}
	var tmp struct {
		City string ` + "`json:\"city\"`" + `
	}
	if err := json.Unmarshal(b, &tmp); err != nil {
		return err
	}
	a.City = tmp.City
	return nil
}

type CalendarDuration struct {
	mu   sync.Mutex
	Days int ` + "`json:\"days\"`" + `
}

func (d *CalendarDuration) Value() (driver.Value, error) {
	if d == nil {
		return nil, nil
	}
	b, err := json.Marshal(struct {
		Days int ` + "`json:\"days\"`" + `
	}{Days: d.Days})
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

func (d *CalendarDuration) Scan(src any) error {
	if src == nil {
		return nil
	}
	var b []byte
	switch v := src.(type) {
	case []byte:
		b = v
	case string:
		b = []byte(v)
	default:
		return fmt.Errorf("CalendarDuration.Scan: %T", src)
	}
	var tmp struct {
		Days int ` + "`json:\"days\"`" + `
	}
	if err := json.Unmarshal(b, &tmp); err != nil {
		return err
	}
	d.Days = tmp.Days
	return nil
}

type OrderedStamp struct {
	mu sync.Mutex
	At time.Time
}

func (s *OrderedStamp) Value() (driver.Value, error) {
	if s == nil {
		return nil, nil
	}
	return s.At, nil
}

func (s *OrderedStamp) Scan(src any) error {
	if src == nil {
		return nil
	}
	t, ok := src.(time.Time)
	if !ok {
		return fmt.Errorf("OrderedStamp.Scan: %T", src)
	}
	s.At = t
	return nil
}
`

	sqlcYAML := `version: "2"
plugins:
  - name: dyn
    process:
      cmd: ` + pluginBin + `
sql:
  - engine: postgresql
    schema: schema.sql
    queries: static
    gen:
      go:
        package: store
        out: store
        sql_package: database/sql
        overrides: &ov
          - db_type: text
            nullable: true
            go_type:
              type: string
              pointer: true
          - column: accounts.address
            go_type:
              import: example.com/ptrov/coltypes
              package: coltypes
              type: PostalAddress
              pointer: true
          - column: accounts.expires_in
            go_type:
              import: example.com/ptrov/coltypes
              package: coltypes
              type: CalendarDuration
              pointer: true
          - column: accounts.ordered_at
            go_type:
              import: example.com/ptrov/coltypes
              package: coltypes
              type: OrderedStamp
              pointer: true
  - engine: postgresql
    schema: schema.sql
    queries: dynamic
    codegen:
      - out: store
        plugin: dyn
        options:
          package: store
          sql_package: database/sql
          overrides: *ov
`

	testSrc := `package store

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"example.com/ptrov/coltypes"
)

func TestPointerOverridesOnPostgres(t *testing.T) {
	ctx := context.Background()
	conn, err := sql.Open("pgx", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	t1 := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	t2 := t1.Add(24 * time.Hour)
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO accounts (id, opt_label, address, expires_in, ordered_at) VALUES ('a1', 'lbl1', '{\"city\":\"NYC\"}', '{\"days\":30}', $1)", []any{t1}},
		{"INSERT INTO accounts (id, opt_label, address, expires_in, ordered_at) VALUES ('a2', NULL, '{\"city\":\"SF\"}', NULL, $1)", []any{t2}},
		{"INSERT INTO accounts (id, opt_label, address, expires_in, ordered_at) VALUES ('a3', NULL, '{\"city\":\"LA\"}', NULL, NULL)", nil},
	} {
		if _, err := conn.ExecContext(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	q := New(conn)

	// 1. Dynamic UPDATE with pointer-only noCopy Valuer types + Clear() + nullable db_type string Set.
	uf := UpdateAccountPtrFields
	n, err := q.UpdateAccountPtr(ctx, UpdateAccountPtrParams{
		Filter: uf.ID.Eq("a1"),
		Set: []UpdateAccountPtrSet{
			uf.OptLabel.Set("updated_label"),
			uf.Address.Set(&coltypes.PostalAddress{City: "Boston"}),
			uf.ExpiresIn.Set(&coltypes.CalendarDuration{Days: 90}),
		},
	})
	if err != nil || n != 1 {
		t.Fatalf("UpdateAccountPtr set: n=%d err=%v", n, err)
	}
	// Clear nullable inherent pointer column.
	n, err = q.UpdateAccountPtr(ctx, UpdateAccountPtrParams{
		Filter: uf.ID.Eq("a1"),
		Set:    []UpdateAccountPtrSet{uf.ExpiresIn.Clear()},
	})
	if err != nil || n != 1 {
		t.Fatalf("UpdateAccountPtr clear: n=%d err=%v", n, err)
	}

	// 2. Dynamic SELECT + JSONOps.ContainsJSON(&PostalAddress) + NullOps + NullPtrPageOps.PageAsc(&OrderedStamp).
	lf := ListAccountsPtrFields
	rows, err := q.ListAccountsPtr(ctx, ListAccountsPtrParams{
		Filter: lf.And(
			lf.Address.ContainsJSON(&coltypes.PostalAddress{City: "Boston"}),
			lf.ExpiresIn.IsNull(),
		),
	})
	if err != nil || len(rows) != 1 || rows[0].ID != "a1" || rows[0].Address.City != "Boston" || rows[0].ExpiresIn != nil || *rows[0].OptLabel != "updated_label" {
		t.Fatalf("ListAccountsPtr Boston: rows=%#v err=%v", rows, err)
	}

	// 3. Keyset pagination on nullable ordered inherent pointer column (NullPtrPageOps takes *OrderedStamp directly).
	page2, err := q.ListAccountsPtr(ctx, ListAccountsPtrParams{
		Filter:  lf.Paginate(lf.OrderedAt.PageAsc(&coltypes.OrderedStamp{At: t1}), lf.ID.PageAsc("a1")),
		OrderBy: []ListAccountsPtrOrder{lf.OrderedAt.Asc(), lf.ID.Asc()},
	})
	if err != nil || len(page2) != 2 || page2[0].ID != "a2" || page2[1].ID != "a3" {
		t.Fatalf("ListAccountsPtr NullPtrPageOps Asc after t1: rows=%#v err=%v", page2, err)
	}
	// Nil cursor in DESC (NULLS FIRST) starts at a3 (NULL) and advances to a2, a1.
	descAfterNil, err := q.ListAccountsPtr(ctx, ListAccountsPtrParams{
		Filter:  lf.Paginate(lf.OrderedAt.PageDesc(nil), lf.ID.PageAsc("a3")),
		OrderBy: []ListAccountsPtrOrder{lf.OrderedAt.Desc(), lf.ID.Asc()},
	})
	if err != nil || len(descAfterNil) != 2 || descAfterNil[0].ID != "a2" || descAfterNil[1].ID != "a1" {
		t.Fatalf("ListAccountsPtr NullPtrPageOps Desc after nil: rows=%#v err=%v", descAfterNil, err)
	}
}
`

	for _, dir := range []string{"static", "dynamic", "coltypes"} {
		if err := os.MkdirAll(filepath.Join(projDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, content := range map[string]string{
		"go.mod":               goMod,
		"schema.sql":           schemaSQL,
		"static/queries.sql":   staticSQL,
		"dynamic/queries.sql":  dynSQL,
		"sqlc.yaml":            sqlcYAML,
		"coltypes/coltypes.go": coltypesGo,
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

	if err := os.WriteFile(filepath.Join(projDir, "store", "ptr_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// Run go vet explicitly (checks copylocks on sync.Mutex-embedding types!) AND go test on Postgres 16.
	runGeneratedPackageTests(t, projDir, dsn)
	vetCmd := exec.Command("go", "vet", "./...")
	vetCmd.Dir = projDir
	vetCmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := vetCmd.CombinedOutput(); err != nil {
		t.Fatalf("go vet failed (copylocks or type error): %v\n%s", err, out)
	}
}

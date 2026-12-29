package e2e_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestReviewRegressionsPostgres verifies bugs 1-4, 6, 13-16, and 18 from review
// by running real `sqlc generate` + `sqlc-gen-dyn` and executing every repro query
// against a real PostgreSQL 16 testcontainer (both pgx/v5 and database/sql).
func TestReviewRegressionsPostgres(t *testing.T) {
	t.Run("pgx_v5", func(t *testing.T) {
		runReviewRegressionsCase(t, "reg_pgx", "pgx/v5", true)
	})
	t.Run("stdlib_database_sql", func(t *testing.T) {
		runReviewRegressionsCase(t, "reg_stdlib", "database/sql", false)
	})
}

func runReviewRegressionsCase(t *testing.T, dbPrefix, sqlPackage string, isPGX bool) {
	t.Helper()
	projDir := t.TempDir()

	schemaSQL := `
CREATE TYPE mood AS ENUM ('ok', 'bad');
CREATE TABLE items (
	id bigint PRIMARY KEY,
	name text NOT NULL,
	code varchar(20) NOT NULL DEFAULT 'c',
	note text,
	qty int,
	tags text[] NOT NULL DEFAULT '{}',
	vtags varchar(20)[] NOT NULL DEFAULT '{}',
	ntags text[],
	owner_id bigint,
	status text NOT NULL DEFAULT 'new',
	moods mood[] NOT NULL DEFAULT '{}',
	created timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE owners (
	id bigint PRIMARY KEY,
	name text NOT NULL,
	status text NOT NULL DEFAULT 'new'
);
CREATE TABLE flags (
	id bigint PRIMARY KEY,
	note text,
	changed bool,
	name text
);
`

	staticSQL := `
-- name: GetItemByID :one
SELECT * FROM items WHERE id = $1;
`

	dynSQL := `
-- name: SelBind :many
-- dynamic: select
SELECT id, (name = sqlc.arg('needle')::text)::bool AS hit
FROM items
WHERE sqlc.arg('__filter')
ORDER BY id ASC;

-- name: SelParam :many
-- dynamic: select
SELECT id, name, (name = sqlc.arg('needle')::text)::bool AS hit
FROM items
WHERE sqlc.arg('__filter') AND qty > sqlc.arg('minq')::int
ORDER BY id ASC;

-- name: OrdBind :many
-- dynamic: order
SELECT id
FROM items
WHERE sqlc.arg('__filter')
ORDER BY (name = sqlc.arg('needle')::text) DESC, id ASC;

-- name: OrdLate :many
-- dynamic: order
SELECT id
FROM items
WHERE sqlc.arg('__filter') AND status = sqlc.arg('status')
ORDER BY (name = sqlc.arg('needle')::text) DESC, id ASC
LIMIT sqlc.arg('lim');

-- name: UpdFrom :execrows
-- dynamic: update
UPDATE items
SET name = items.name, status = 'moved'
FROM owners
WHERE owners.id = items.owner_id AND sqlc.arg('__filter');

-- name: UpdSelf :execrows
-- dynamic: update
UPDATE items
SET note = note, name = owners.name
FROM owners
WHERE owners.id = items.owner_id AND sqlc.arg('__filter');

-- name: SelDistinct :many
-- dynamic: select
SELECT id, name IS DISTINCT FROM 'x' AS differs, status
FROM items
WHERE sqlc.arg('__filter')
ORDER BY id ASC;

-- name: UpdDistinct2 :execrows
-- dynamic: update
UPDATE flags
SET note = note, changed = name IS DISTINCT FROM 'x'
WHERE sqlc.arg('__filter');

-- name: Lst :many
-- dynamic: select, order
SELECT * FROM items WHERE sqlc.arg('__filter') ORDER BY id ASC;

-- name: Upd :execrows
-- dynamic: update(*)
UPDATE items SET created = now() WHERE sqlc.arg('__filter');

-- name: Uni :many
-- dynamic: order
SELECT id, name FROM items
UNION ALL
SELECT id, name FROM owners;

-- name: UniAl :many
-- dynamic: order
SELECT i.id, i.name FROM items i
UNION ALL
SELECT o.id, o.name FROM owners o;

-- name: Dist :many
-- dynamic: order
SELECT DISTINCT status FROM items WHERE sqlc.arg('__filter');

-- name: Alias :many
-- dynamic: select, order
SELECT id, lower(name)::text AS name, (qty * 2)::int AS dbl
FROM items
WHERE sqlc.arg('__filter');

-- name: Ups :execrows
INSERT INTO items (id, name)
VALUES (sqlc.arg('id'), sqlc.arg('name'))
ON CONFLICT (id) DO UPDATE SET name = excluded.name
WHERE sqlc.arg('__filter');

-- name: Fn :many
SELECT items.id
FROM items, unnest(items.tags) AS name
WHERE sqlc.arg('__filter')
ORDER BY items.id ASC;
`

	dsn := createTestDatabase(t, dbPrefix, schemaSQL)

	goMod := "module example.com/regtest\n\ngo 1.27.0\n\nrequire (\n\tgithub.com/srikrsna/sqlc v0.0.0\n"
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

	// Verify Bug #14 structurally: DistFields must NOT have OrderOps on unselected ID, and UniAlFields must only have ID & Name.
	genBytes, err := os.ReadFile(filepath.Join(projDir, "db", "queries_dyn.sql.go"))
	if err != nil {
		t.Fatal(err)
	}
	genSrc := string(genBytes)
	if strings.Contains(genSrc, `NewOrder[uniAlScope]("i.`) {
		t.Fatalf("UniAl should not emit table-aliased ORDER BY handles:\n%s", genSrc)
	}
	if strings.Contains(genSrc, `NewOrder[distScope]("id")`) {
		t.Fatalf("Dist (SELECT DISTINCT status) should not emit OrderOps for unselected column id:\n%s", genSrc)
	}

	testSrc := reviewRegressionsTestCode(isPGX)
	if err := os.WriteFile(filepath.Join(projDir, "db", "regressions_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	runGeneratedPackageTests(t, projDir, dsn)
}

func reviewRegressionsTestCode(isPGX bool) string {
	var imports, openDB, execSQL string
	if isPGX {
		imports = "\t\"github.com/jackc/pgx/v5\"\n"
		openDB = `
	conn, err := pgx.Connect(ctx, os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(ctx) })
	if dt, err := conn.LoadTypes(ctx, []string{"mood", "_mood"}); err != nil {
		t.Fatalf("LoadTypes mood: %v", err)
	} else {
		conn.TypeMap().RegisterTypes(dt)
	}
	q := New(conn)
`
		execSQL = `func execRaw(t *testing.T, conn *pgx.Conn, sql string, args ...any) {
	t.Helper()
	if _, err := conn.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %s: %v", sql, err)
	}
}
func queryString(t *testing.T, conn *pgx.Conn, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("queryString %s: %v", sql, err)
	}
	return s
}
func queryBool(t *testing.T, conn *pgx.Conn, sql string, args ...any) bool {
	t.Helper()
	var b bool
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&b); err != nil {
		t.Fatalf("queryBool %s: %v", sql, err)
	}
	return b
}`
	} else {
		imports = "\t\"database/sql\"\n\n\t_ \"github.com/lib/pq\"\n"
		openDB = `
	conn, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	q := New(conn)
`
		execSQL = `func execRaw(t *testing.T, conn *sql.DB, sql string, args ...any) {
	t.Helper()
	if _, err := conn.ExecContext(context.Background(), sql, args...); err != nil {
		t.Fatalf("exec %s: %v", sql, err)
	}
}
func queryString(t *testing.T, conn *sql.DB, sql string, args ...any) string {
	t.Helper()
	var s string
	if err := conn.QueryRowContext(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatalf("queryString %s: %v", sql, err)
	}
	return s
}
func queryBool(t *testing.T, conn *sql.DB, sql string, args ...any) bool {
	t.Helper()
	var b bool
	if err := conn.QueryRowContext(context.Background(), sql, args...).Scan(&b); err != nil {
		t.Fatalf("queryBool %s: %v", sql, err)
	}
	return b
}`
	}

	return `package db

import (
	"context"
	"os"
	"testing"

` + imports + `
	sqlcx "github.com/srikrsna/sqlc"
)

` + execSQL + `

func TestAllRegressionsAgainstPostgres(t *testing.T) {
	ctx := context.Background()
` + openDB + `
	execRaw(t, conn, "TRUNCATE flags, items, owners CASCADE")
	execRaw(t, conn, "INSERT INTO owners (id, name, status) VALUES (10, 'OwnerA', 'active'), (20, 'OwnerB', 'active')")
	execRaw(t, conn, ` + "`" + `
		INSERT INTO items (id, name, code, note, qty, tags, vtags, ntags, owner_id, status, moods) VALUES
		(1, 'Alpha', 'c1', 'n1', 10, ARRAY['t1','t2'], ARRAY['v1','v2']::varchar(20)[], ARRAY['nt1'], 10, 'new', ARRAY['ok']::mood[]),
		(2, 'beta',  'c2', NULL, 30, ARRAY['t2'],      ARRAY['v2','v3']::varchar(20)[], NULL,         20, 'open', ARRAY['bad']::mood[]),
		(3, 'x',     'c3', 'n3', 20, ARRAY['t3'],      ARRAY['v4']::varchar(20)[],      ARRAY['nt2'], 10, 'new', ARRAY['ok','bad']::mood[])
	` + "`" + `)
	execRaw(t, conn, "INSERT INTO flags (id, note, changed, name) VALUES (1, 'old', false, 'y'), (2, 'old', true, 'x')")

	// Bug #1: Static params inside dynamic SELECT (SelBind, SelParam) and fallback ORDER BY (OrdBind, OrdLate).
	t.Run("Bug1_SelBind", func(t *testing.T) {
		f := SelBindFields
		// Default SELECT: needle='beta' must NOT collide with filter's first arg ('new')!
		rows, err := q.SelBind(ctx, SelBindParams{
			Needle: "beta",
			Filter: f.Status.In("new", "open"),
		})
		if err != nil {
			t.Fatalf("SelBind default: %v", err)
		}
		if len(rows) != 3 || rows[0].Hit || !rows[1].Hit || rows[2].Hit {
			t.Fatalf("SelBind default unexpected hits: %+v", rows)
		}
		// Partial Select omitting Hit: must NOT pass unused needle param to Postgres!
		sub, err := q.SelBind(ctx, SelBindParams{
			Needle: "beta",
			Select: []SelBindColumn{f.ID},
			Filter: f.ID.Eq(2),
		})
		if err != nil || len(sub) != 1 || sub[0].ID != 2 {
			t.Fatalf("SelBind partial omitting hit: %+v err=%v", sub, err)
		}
		// Partial Select including Hit: binds needle lazily.
		hitOnly, err := q.SelBind(ctx, SelBindParams{
			Needle: "Alpha",
			Select: []SelBindColumn{f.ID, f.Hit},
			Filter: f.ID.In(1, 2),
		})
		if err != nil || len(hitOnly) != 2 || !hitOnly[0].Hit || hitOnly[1].Hit {
			t.Fatalf("SelBind partial with hit: %+v err=%v", hitOnly, err)
		}
	})

	t.Run("Bug1_SelParam", func(t *testing.T) {
		f := SelParamFields
		// Mix eager static minq + lazy needle + filter.
		rows, err := q.SelParam(ctx, SelParamParams{
			Needle: "beta",
			Minq:   15,
			Filter: f.Status.In("new", "open"),
		})
		if err != nil || len(rows) != 2 || !rows[0].Hit || rows[1].Hit {
			t.Fatalf("SelParam default: %+v err=%v", rows, err)
		}
		// Omit Hit: minq and filter still bind cleanly with no unused needle param.
		sub, err := q.SelParam(ctx, SelParamParams{
			Needle: "beta",
			Minq:   15,
			Select: []SelParamColumn{f.ID, f.Name},
			Filter: f.Status.In("new", "open"),
		})
		if err != nil || len(sub) != 2 || sub[0].ID != 2 || sub[1].ID != 3 {
			t.Fatalf("SelParam partial: %+v err=%v", sub, err)
		}
	})

	t.Run("Bug1_OrdBind_OrdLate", func(t *testing.T) {
		of := OrdBindFields
		// Fallback ORDER BY puts name='x' (id=3) first!
		ids, err := q.OrdBind(ctx, OrdBindParams{
			Needle: "x",
			Filter: of.True(),
		})
		if err != nil || len(ids) != 3 || ids[0] != 3 {
			t.Fatalf("OrdBind fallback: %+v err=%v", ids, err)
		}
		// Overridden OrderBy omits fallback ORDER BY -> no unused needle param!
		ids2, err := q.OrdBind(ctx, OrdBindParams{
			Needle:  "x",
			Filter:  of.True(),
			OrderBy: []OrdBindOrder{of.ID.Desc()},
		})
		if err != nil || len(ids2) != 3 || ids2[0] != 3 || ids2[2] != 1 {
			t.Fatalf("OrdBind custom order: %+v err=%v", ids2, err)
		}

		lf := OrdLateFields
		lids, err := q.OrdLate(ctx, OrdLateParams{
			Status: "new",
			Needle: "x",
			Lim:    10,
			Filter: lf.ID.Gte(1),
		})
		if err != nil || len(lids) != 2 || lids[0] != 3 || lids[1] != 1 {
			t.Fatalf("OrdLate fallback: %+v err=%v", lids, err)
		}
		lids2, err := q.OrdLate(ctx, OrdLateParams{
			Status:  "new",
			Needle:  "x",
			Lim:     10,
			Filter:  lf.ID.Gte(1),
			OrderBy: []OrdLateOrder{lf.ID.Asc()},
		})
		if err != nil || len(lids2) != 2 || lids2[0] != 1 || lids2[1] != 3 {
			t.Fatalf("OrdLate custom order: %+v err=%v", lids2, err)
		}
	})

	// Bug #4: IS DISTINCT FROM in dynamic SELECT and UPDATE SET.
	t.Run("Bug4_DistinctFrom", func(t *testing.T) {
		sf := SelDistinctFields
		rows, err := q.SelDistinct(ctx, SelDistinctParams{
			Select: []SelDistinctColumn{sf.ID, sf.Differs},
			Filter: sf.True(),
		})
		if err != nil || len(rows) != 3 || !rows[0].Differs || !rows[1].Differs || rows[2].Differs {
			t.Fatalf("SelDistinct: %+v err=%v", rows, err)
		}

		uf := UpdDistinct2Fields
		n, err := q.UpdDistinct2(ctx, UpdDistinct2Params{
			Filter: uf.True(),
			Set:    []UpdDistinct2Set{uf.Note.Set("checked")},
		})
		if err != nil || n != 2 {
			t.Fatalf("UpdDistinct2: n=%d err=%v", n, err)
		}
		if !queryBool(t, conn, "SELECT changed FROM flags WHERE id = 1") {
			t.Fatalf("flags id=1 (name='y') should have changed=true")
		}
		if queryBool(t, conn, "SELECT changed FROM flags WHERE id = 2") {
			t.Fatalf("flags id=2 (name='x') should have changed=false")
		}
	})

	// Bug #6: Paginate with invalid token fails closed to FALSE even inside And(...).
	t.Run("Bug6_PaginateInvalidInsideAnd", func(t *testing.T) {
		f := LstFields
		var badToken sqlcx.PageToken[lstScope]
		rows, err := q.Lst(ctx, LstParams{
			Filter: f.And(f.Status.Eq("new"), f.Paginate(f.ID.PageAsc(0), badToken)),
		})
		if err != nil {
			t.Fatalf("Lst invalid token: %v", err)
		}
		if len(rows) != 0 {
			t.Fatalf("expected 0 rows when Paginate has invalid token inside And, got %d", len(rows))
		}
	})

	// Bug #13 & #18: varchar[] / mood[] array ops and nullable array IsNull / IsNotNull / Clear.
	t.Run("Bug13_And_18_Arrays", func(t *testing.T) {
		f := LstFields
		vrows, err := q.Lst(ctx, LstParams{
			Filter: f.And(f.Vtags.Contains("v1"), f.Vtags.ContainsAll("v1", "v2"), f.Vtags.Overlap("v2", "zz")),
		})
		if err != nil || len(vrows) != 1 || vrows[0].ID != 1 {
			t.Fatalf("varchar[] ops: %+v err=%v", vrows, err)
		}

		mrows, err := q.Lst(ctx, LstParams{
			Filter: f.Moods.Contains(MoodOk),
		})
		if err != nil || len(mrows) != 2 || mrows[0].ID != 1 || mrows[1].ID != 3 {
			t.Fatalf("mood[] Contains: %+v err=%v", mrows, err)
		}

		nullRows, err := q.Lst(ctx, LstParams{Filter: f.Ntags.IsNull()})
		if err != nil || len(nullRows) != 1 || nullRows[0].ID != 2 {
			t.Fatalf("Ntags.IsNull: %+v err=%v", nullRows, err)
		}
		notNullRows, err := q.Lst(ctx, LstParams{Filter: f.Ntags.IsNotNull()})
		if err != nil || len(notNullRows) != 2 {
			t.Fatalf("Ntags.IsNotNull: %+v err=%v", notNullRows, err)
		}
	})

	// Bug #14: UNION ALL (Uni, UniAl) and SELECT DISTINCT (Dist) ORDER BY handles.
	t.Run("Bug14_UnionAndDistinctOrder", func(t *testing.T) {
		uf := UniFields
		urows, err := q.Uni(ctx, UniParams{
			OrderBy: []UniOrder{uf.Name.Desc(), uf.ID.Asc()},
		})
		if err != nil || len(urows) != 5 {
			t.Fatalf("Uni: %+v err=%v", urows, err)
		}

		uaf := UniAlFields
		uarows, err := q.UniAl(ctx, UniAlParams{
			OrderBy: []UniAlOrder{uaf.ID.Desc()},
		})
		if err != nil || len(uarows) != 5 || uarows[0].ID != 20 {
			t.Fatalf("UniAl: %+v err=%v", uarows, err)
		}

		df := DistFields
		statuses, err := q.Dist(ctx, DistParams{
			Filter:  df.True(),
			OrderBy: []DistOrder{df.Status.Desc()},
		})
		if err != nil || len(statuses) != 2 || statuses[0] != "open" || statuses[1] != "new" {
			t.Fatalf("Dist: %+v err=%v", statuses, err)
		}
	})

	// Bug #15: Ordering by computed alias when omitted from dynamic Select.
	t.Run("Bug15_AliasOrderWhenOmittedFromSelect", func(t *testing.T) {
		af := AliasFields
		rows, err := q.Alias(ctx, AliasParams{
			Select:  []AliasColumn{af.ID},
			Filter:  af.True(),
			OrderBy: []AliasOrder{af.Dbl.Desc(), af.Name.Asc()},
		})
		if err != nil || len(rows) != 3 || rows[0].ID != 2 || rows[1].ID != 3 || rows[2].ID != 1 {
			t.Fatalf("Alias order omitted from Select: %+v err=%v", rows, err)
		}
	})

	// Bug #16: Qualified filters in ON CONFLICT ... WHERE (Ups) and beside unnest(...) AS name (Fn).
	t.Run("Bug16_QualifiedFilters", func(t *testing.T) {
		fnf := FnFields
		fnIDs, err := q.Fn(ctx, FnParams{Filter: fnf.Name.Eq("Alpha")})
		if err != nil || len(fnIDs) != 2 || fnIDs[0] != 1 {
			t.Fatalf("Fn beside unnest(...) AS name: %+v err=%v", fnIDs, err)
		}

		upf := UpsFields
		n, err := q.Ups(ctx, UpsParams{
			ID:     1,
			Name:   "AlphaUpserted",
			Filter: upf.Name.Eq("Alpha"),
		})
		if err != nil || n != 1 {
			t.Fatalf("Ups ON CONFLICT WHERE: n=%d err=%v", n, err)
		}
		if got := queryString(t, conn, "SELECT name FROM items WHERE id = 1"); got != "AlphaUpserted" {
			t.Fatalf("Ups did not update name: got %q", got)
		}
	})

	// Bug #2 & #3: UPDATE ... FROM Set handles (UpdFrom) and qualified non-self assignment (UpdSelf), plus Bug #18 Clear on nullable array.
	t.Run("Bug2_Bug3_UpdateFromAndSelf", func(t *testing.T) {
		uf := UpdFromFields
		n, err := q.UpdFrom(ctx, UpdFromParams{
			Filter: uf.Owners.ID.Eq(10),
			Set:    []UpdFromSet{uf.Items.Name.Set("MovedName")},
		})
		if err != nil || n != 2 {
			t.Fatalf("UpdFrom: n=%d err=%v", n, err)
		}
		if got := queryString(t, conn, "SELECT name || ':' || status FROM items WHERE id = 1"); got != "MovedName:moved" {
			t.Fatalf("UpdFrom persisted mismatch: %q", got)
		}

		sf := UpdSelfFields
		n2, err := q.UpdSelf(ctx, UpdSelfParams{
			Filter: sf.Items.ID.Eq(1),
			Set:    []UpdSelfSet{sf.Items.Note.Set("from-owner")},
		})
		if err != nil || n2 != 1 {
			t.Fatalf("UpdSelf: n=%d err=%v", n2, err)
		}
		// owners.name ('OwnerA') must NOT have been dropped as a self-assignment!
		if got := queryString(t, conn, "SELECT name || ':' || note FROM items WHERE id = 1"); got != "OwnerA:from-owner" {
			t.Fatalf("UpdSelf dropped name = owners.name: got %q", got)
		}

		// Bug #18: Clear() on nullable array column ntags sets it to NULL.
		up := UpdFields
		n3, err := q.Upd(ctx, UpdParams{
			Filter: up.ID.Eq(1),
			Set:    []UpdSet{up.Ntags.Clear()},
		})
		if err != nil || n3 != 1 {
			t.Fatalf("Upd Ntags.Clear: n=%d err=%v", n3, err)
		}
		lf := LstFields
		nulls, err := q.Lst(ctx, LstParams{Filter: lf.Ntags.IsNull()})
		if err != nil || len(nulls) != 2 {
			t.Fatalf("expected 2 NULL ntags rows after Clear, got %+v err=%v", nulls, err)
		}
	})
}
`
}

// TestReviewRegressionsGenerateErrors verifies Bugs #5 (:batchexec) and #7 (NOT around filter)
// fail loudly at sqlc generate time instead of emitting broken or unsafe code.
func TestReviewRegressionsGenerateErrors(t *testing.T) {
	schemaSQL := `CREATE TABLE items (id bigint PRIMARY KEY, name text NOT NULL);`

	cases := []struct {
		name    string
		query   string
		wantErr string
	}{
		{
			name: "Bug5_BatchExecUnsupported",
			query: `-- name: Batch :batchexec
DELETE FROM items WHERE sqlc.arg('__filter');`,
			wantErr: `do not support command ":batchexec"`,
		},
		{
			name: "Bug7_NotAroundFilter",
			query: `-- name: NotF :execrows
DELETE FROM items WHERE NOT sqlc.arg('__keep')::bool;`,
			wantErr: `cannot be negated in SQL`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projDir := t.TempDir()
			sqlcYAML := "version: \"2\"\nplugins:\n  - name: dyn\n    process:\n      cmd: " + pluginBin + "\nsql:\n" +
				"  - engine: postgresql\n    schema: schema.sql\n    queries: dynamic\n    codegen:\n      - out: db\n        plugin: dyn\n        options:\n          package: db\n          sql_package: pgx/v5\n"
			if err := os.MkdirAll(filepath.Join(projDir, "dynamic"), 0o755); err != nil {
				t.Fatal(err)
			}
			for path, content := range map[string]string{
				"schema.sql":          schemaSQL,
				"dynamic/queries.sql": tc.query,
				"sqlc.yaml":           sqlcYAML,
			} {
				if err := os.WriteFile(filepath.Join(projDir, path), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			genCmd := exec.Command(sqlcBin, "generate")
			genCmd.Dir = projDir
			out, err := genCmd.CombinedOutput()
			if err == nil {
				t.Fatalf("expected sqlc generate to fail with %q, but it succeeded", tc.wantErr)
			}
			if !strings.Contains(string(out), tc.wantErr) {
				t.Fatalf("expected error containing %q, got:\n%s", tc.wantErr, out)
			}
		})
	}
}

// TestOverrideParityWithSQLC verifies Bugs #9, #10, #11, and #12: sqlc-gen-dyn
// must generate the exact same Go types as sqlc for db_type overrides on arrays,
// aliased column overrides, wildcard *.col overrides, and exact db_type matching,
// and execute cleanly against real PostgreSQL 16.
func TestOverrideParityWithSQLC(t *testing.T) {
	projDir := t.TempDir()

	schemaSQL := `
CREATE TABLE t (
	id uuid PRIMARY KEY,
	status text NOT NULL,
	code varchar(9) NOT NULL,
	ids uuid[] NOT NULL,
	tenant_ref text NOT NULL,
	note text
);
`
	staticSQL := `
-- name: A :one
SELECT * FROM t WHERE id = $1;

-- name: B :many
SELECT status AS s, code, ids, tenant_ref FROM t;
`
	dynSQL := `
-- name: DA :many
SELECT * FROM t WHERE sqlc.arg('__filter');

-- name: DB :many
SELECT status AS s, code, ids, tenant_ref FROM t WHERE sqlc.arg('__filter');
`
	dsn := createTestDatabase(t, "ov_parity", schemaSQL)

	goMod := "module example.com/ovtest\n\ngo 1.27.0\n\nrequire (\n\tgithub.com/jackc/pgx/v5 v5.9.2\n\tgithub.com/srikrsna/sqlc v0.0.0\n)\n\nreplace github.com/srikrsna/sqlc => " + repoRoot + "\n"
	tyGo := "package ty\n\ntype Status string\n"

	// All 4 override cases in separate output packages inside one project.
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
        package: uuidstr
        out: uuidstr
        sql_package: pgx/v5
        overrides: &uuidstr_ov
          - db_type: uuid
            go_type: string
  - engine: postgresql
    schema: schema.sql
    queries: dynamic
    codegen:
      - out: uuidstr
        plugin: dyn
        options:
          package: uuidstr
          sql_package: pgx/v5
          overrides: *uuidstr_ov

  - engine: postgresql
    schema: schema.sql
    queries: static
    gen:
      go:
        package: colalias
        out: colalias
        sql_package: pgx/v5
        overrides: &colalias_ov
          - column: t.status
            go_type: example.com/ovtest/ty.Status
  - engine: postgresql
    schema: schema.sql
    queries: dynamic
    codegen:
      - out: colalias
        plugin: dyn
        options:
          package: colalias
          sql_package: pgx/v5
          overrides: *colalias_ov

  - engine: postgresql
    schema: schema.sql
    queries: static
    gen:
      go:
        package: glob
        out: glob
        sql_package: pgx/v5
        overrides: &glob_ov
          - column: "*.tenant_ref"
            go_type: example.com/ovtest/ty.Status
  - engine: postgresql
    schema: schema.sql
    queries: dynamic
    codegen:
      - out: glob
        plugin: dyn
        options:
          package: glob
          sql_package: pgx/v5
          overrides: *glob_ov

  - engine: postgresql
    schema: schema.sql
    queries: static
    gen:
      go:
        package: textcustom
        out: textcustom
        sql_package: pgx/v5
        overrides: &textcustom_ov
          - db_type: text
            go_type: example.com/ovtest/ty.Status
  - engine: postgresql
    schema: schema.sql
    queries: dynamic
    codegen:
      - out: textcustom
        plugin: dyn
        options:
          package: textcustom
          sql_package: pgx/v5
          overrides: *textcustom_ov
`

	testGo := `package ovtest_test

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/ovtest/colalias"
	"example.com/ovtest/glob"
	"example.com/ovtest/textcustom"
	"example.com/ovtest/ty"
	"example.com/ovtest/uuidstr"
)

func TestOverrideParityAgainstPostgres(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatalf("pgx.Connect: %v", err)
	}
	defer conn.Close(ctx)

	u1 := "11111111-1111-1111-1111-111111111111"
	u2 := "22222222-2222-2222-2222-222222222222"
	if _, err := conn.Exec(ctx,
		"INSERT INTO t (id, status, code, ids, tenant_ref) VALUES ($1, 'active', 'abc', ARRAY[$1::uuid, $2::uuid], 'ten1')",
		u1, u2,
	); err != nil {
		t.Fatalf("seed t: %v", err)
	}

	// Bug #9: db_type uuid -> string yields []string on uuid[] (matching sqlc).
	{
		q := uuidstr.New(conn)
		f := uuidstr.DAFields
		rows, err := q.DA(ctx, uuidstr.DAParams{Filter: f.Ids.Contains(u2)})
		if err != nil || len(rows) != 1 {
			t.Fatalf("uuidstr.DA: %+v err=%v", rows, err)
		}
		var ids []string = rows[0].Ids
		if len(ids) != 2 || ids[1] != u2 {
			t.Fatalf("uuidstr.DA ids mismatch: %#v", ids)
		}
		brows, err := q.DB(ctx, uuidstr.DBParams{Filter: uuidstr.DBFields.ID.Eq(u1)})
		if err != nil || len(brows) != 1 {
			t.Fatalf("uuidstr.DB: %+v err=%v", brows, err)
		}
		var bids []string = brows[0].Ids
		if len(bids) != 2 {
			t.Fatalf("uuidstr.DB ids mismatch: %#v", bids)
		}
	}

	// Bug #10: column override t.status applies to aliased SELECT status AS s.
	{
		q := colalias.New(conn)
		brows, err := q.DB(ctx, colalias.DBParams{Filter: colalias.DBFields.Status.Eq(ty.Status("active"))})
		if err != nil || len(brows) != 1 {
			t.Fatalf("colalias.DB: %+v err=%v", brows, err)
		}
		var s ty.Status = brows[0].S
		if s != ty.Status("active") {
			t.Fatalf("colalias.DB S=%q", s)
		}
	}

	// Bug #11: wildcard column override *.tenant_ref applies to tenant_ref.
	{
		q := glob.New(conn)
		brows, err := q.DB(ctx, glob.DBParams{Filter: glob.DBFields.TenantRef.Eq(ty.Status("ten1"))})
		if err != nil || len(brows) != 1 {
			t.Fatalf("glob.DB: %+v err=%v", brows, err)
		}
		var ref ty.Status = brows[0].TenantRef
		if ref != ty.Status("ten1") {
			t.Fatalf("glob.DB TenantRef=%q", ref)
		}
	}

	// Bug #12: db_type text -> ty.Status applies to text columns, NOT varchar(9) code.
	{
		q := textcustom.New(conn)
		brows, err := q.DB(ctx, textcustom.DBParams{Filter: textcustom.DBFields.Code.Eq("abc")})
		if err != nil || len(brows) != 1 {
			t.Fatalf("textcustom.DB: %+v err=%v", brows, err)
		}
		var code string = brows[0].Code
		var s ty.Status = brows[0].S
		if code != "abc" || s != ty.Status("active") {
			t.Fatalf("textcustom.DB mismatch: code=%q s=%q", code, s)
		}
	}
}
`

	for _, dir := range []string{"static", "dynamic", "ty"} {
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
		"ty/ty.go":            tyGo,
		"ov_parity_test.go":   testGo,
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

	runGeneratedPackageTests(t, projDir, dsn)
}

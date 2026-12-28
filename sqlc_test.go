package sqlc_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/srikrsna/sqlc"
)

type testScope struct{}

const (
	colID uint16 = iota + 1
	colName
)

func TestRuntimeFiltersAndCombinators(t *testing.T) {
	var comb sqlc.Combinators[testScope]
	id := sqlc.NewText[testScope]("id")
	score := sqlc.NewOrdered[testScope, int64]("score")
	flag := sqlc.NewEq[testScope, bool]("flag")
	nullable := sqlc.NewNull[testScope]("deleted_at")
	tags := sqlc.NewArray[testScope, string]("tags", "text")
	matrix := sqlc.NewArrayEq[testScope, [][]string]("matrix")
	plain := sqlc.NewPlainJSON[testScope]("meta")
	jb := sqlc.NewJSON[testScope, []byte]("attrs")

	// Zero-value filter fails closed.
	var da sqlc.Args
	if got := sqlc.BuildWhere(sqlc.Filter[testScope]{}, da.Add); got != "FALSE" {
		t.Fatalf("empty filter: got %q, want FALSE", got)
	}

	// Empty Or() fails closed even inside And().
	da = sqlc.NewArgs("static")
	pred := comb.And(
		id.Contains("100%_\\x"),
		id.HasPrefix("a"),
		id.HasSuffix("z"),
		id.Like("%x%"),
		id.ILike("%y%"),
		id.EqualFold("ABC"),
		score.Gt(1),
		score.Gte(2),
		score.Lt(10),
		score.Lte(9),
		score.In(3, 4),
		score.NotIn(),
		flag.Eq(true),
		flag.Neq(false),
		nullable.IsNull(),
		nullable.IsNotNull(),
		tags.Eq([]string{}),
		tags.Neq([]string{"a"}),
		tags.Contains("b"),
		tags.ContainsAll("c", "d"),
		tags.Overlap("e"),
		tags.IsEmpty(),
		matrix.Eq([][]string{{"x"}}),
		matrix.Neq([][]string{{"y"}}),
		plain.PathNotNull("a", "b"),
		plain.PathIsNull("c"),
		plain.PathEq("v", "k"),
		jb.HasKey("k"),
		jb.PathNotNull("p"),
		jb.PathIsNull("q"),
		jb.PathEq("val", "r"),
		jb.ContainsJSON([]byte(`{}`)),
		jb.ContainsString("s"),
		comb.Not(comb.False()),
		comb.Or(),
		sqlc.Filter[testScope]{},
	)
	got := sqlc.BuildWhere(pred, da.Add)
	if !strings.Contains(got, "ESCAPE '\\'") ||
		!strings.Contains(got, "json_extract_path_text(meta,") ||
		!strings.Contains(got, "jsonb_extract_path_text(attrs,") ||
		!strings.Contains(got, "AND (FALSE)") ||
		!strings.Contains(got, "NOT (FALSE)") {
		t.Fatalf("unexpected WHERE SQL:\n%s", got)
	}
	// Top-level generic combinators work across any query Scope.
	da2 := sqlc.NewArgs()
	genericPred := sqlc.And(sqlc.True[testScope](), sqlc.Not(sqlc.False[testScope]()), sqlc.Or(id.Eq("x")))
	if got2 := sqlc.BuildWhere(genericPred, da2.Add); got2 != "((TRUE) AND (NOT (FALSE)) AND (id = $1))" {
		t.Fatalf("generic combinators: got %q", got2)
	}
}

func TestRuntimeTupleComparisons(t *testing.T) {
	var comb sqlc.Combinators[testScope]
	id := sqlc.NewText[testScope]("id")
	score := sqlc.NewOrdered[testScope, int64]("score")

	// Multi-column tuple comparisons.
	tests := []struct {
		name     string
		pred     sqlc.Filter[testScope]
		wantSQL  string
		wantArgs []any
	}{
		{
			name:     "TupleGt",
			pred:     sqlc.TupleGt(score.Bind(10), id.Bind("a")),
			wantSQL:  "((score, id) > ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "TupleGte",
			pred:     comb.TupleGte(score.Bind(10), id.Bind("a")),
			wantSQL:  "((score, id) >= ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "TupleLt",
			pred:     sqlc.TupleLt(score.Bind(10), id.Bind("a")),
			wantSQL:  "((score, id) < ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "TupleLte",
			pred:     comb.TupleLte(score.Bind(10), id.Bind("a")),
			wantSQL:  "((score, id) <= ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "SingleElement",
			pred:     comb.TupleGt(id.Bind("z")),
			wantSQL:  "(id > $1)",
			wantArgs: []any{"z"},
		},
		{
			name:    "EmptyFailsClosed",
			pred:    sqlc.TupleGt[testScope](),
			wantSQL: "FALSE",
		},
		{
			name:    "ZeroValueFailsClosed",
			pred:    sqlc.TupleLt(score.Bind(1), sqlc.TupleValue[testScope]{}),
			wantSQL: "FALSE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			da := sqlc.NewArgs()
			got := sqlc.BuildWhere(tc.pred, da.Add)
			if got != tc.wantSQL {
				t.Fatalf("got SQL %q, want %q", got, tc.wantSQL)
			}
			args := da.Values()
			if len(args) != len(tc.wantArgs) {
				t.Fatalf("got args %#v, want %#v", args, tc.wantArgs)
			}
			for i := range args {
				if args[i] != tc.wantArgs[i] {
					t.Fatalf("arg[%d] = %#v, want %#v", i, args[i], tc.wantArgs[i])
				}
			}
		})
	}

	// Mutating the input slice after constructing the filter must not affect rendered SQL.
	vals := []sqlc.TupleValue[testScope]{score.Bind(1), id.Bind("a")}
	pred := sqlc.TupleGt(vals...)
	vals[0] = score.Bind(999)
	da := sqlc.NewArgs()
	_ = sqlc.BuildWhere(pred, da.Add)
	if da.Values()[0] != int64(1) {
		t.Fatalf("expected defensive copy, got %#v", da.Values())
	}
}

func TestRuntimePaginate(t *testing.T) {
	var comb sqlc.Combinators[testScope]
	id := sqlc.NewText[testScope]("id")
	score := sqlc.NewOrdered[testScope, int64]("score")
	type nullableScore struct {
		sqlc.OrderedOps[testScope, int64]
		sqlc.NullOps[testScope]
	}
	optScore := nullableScore{
		OrderedOps: sqlc.NewOrdered[testScope, int64]("opt_score"),
		NullOps:    sqlc.NewNull[testScope]("opt_score"),
	}
	v10 := int64(10)

	tests := []struct {
		name     string
		pred     sqlc.Filter[testScope]
		wantSQL  string
		wantArgs []any
	}{
		{
			name:    "Empty",
			pred:    sqlc.Paginate[testScope](),
			wantSQL: "(TRUE)",
		},
		{
			name:     "AllAscTuple",
			pred:     comb.Paginate(sqlc.PageAsc(score, int64(10)), sqlc.PageAsc(id, "a")),
			wantSQL:  "((score, id) > ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "AllDescTuple",
			pred:     sqlc.Paginate(sqlc.PageDesc(score, int64(10)), sqlc.PageDesc(id, "a")),
			wantSQL:  "((score, id) < ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "MixedDescAsc",
			pred:     sqlc.Paginate(sqlc.Page(score, int64(10), sqlc.Desc), sqlc.Page(id, "a", sqlc.Asc)),
			wantSQL:  "((score < $1) OR ((score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "ThreeColumnMixed",
			pred:     sqlc.Paginate(sqlc.PageAsc(score, int64(1)), sqlc.PageDesc(score, int64(2)), sqlc.PageAsc(id, "x")),
			wantSQL:  "((score > $1) OR ((score = $2) AND (score < $3)) OR ((score = $4) AND (score = $5) AND (id > $6)))",
			wantArgs: []any{int64(1), int64(1), int64(2), int64(1), int64(2), "x"},
		},
		{
			name:     "NullableAscNonNull",
			pred:     sqlc.Paginate(sqlc.PageNull(optScore, &v10, sqlc.Asc), sqlc.PageAsc(id, "a")),
			wantSQL:  "(((opt_score > $1) OR (opt_score IS NULL)) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "NullableAscNil",
			pred:     sqlc.Paginate(sqlc.PageNull(optScore, (*int64)(nil), sqlc.Asc), sqlc.PageAsc(id, "a")),
			wantSQL:  "((opt_score IS NULL) AND (id > $1))",
			wantArgs: []any{"a"},
		},
		{
			name:    "NullableAscNilSingle",
			pred:    sqlc.Paginate(sqlc.PageNull(optScore, (*int64)(nil), sqlc.Asc)),
			wantSQL: "(FALSE)",
		},
		{
			name:     "NullableDescNonNull",
			pred:     sqlc.Paginate(sqlc.PageNull(optScore, &v10, sqlc.Desc), sqlc.PageAsc(id, "a")),
			wantSQL:  "((opt_score < $1) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "NullableDescNil",
			pred:     sqlc.Paginate(sqlc.PageNull(optScore, (*int64)(nil), sqlc.Desc), sqlc.PageAsc(id, "a")),
			wantSQL:  "((opt_score IS NOT NULL) OR ((opt_score IS NULL) AND (id > $1)))",
			wantArgs: []any{"a"},
		},
		{
			name:     "NullableAscNullsFirstNil",
			pred:     sqlc.Paginate(sqlc.PageNull(optScore, (*int64)(nil), sqlc.AscNullsFirst), sqlc.PageAsc(id, "a")),
			wantSQL:  "((opt_score IS NOT NULL) OR ((opt_score IS NULL) AND (id > $1)))",
			wantArgs: []any{"a"},
		},
		{
			name:     "NullableDescNullsLastNonNull",
			pred:     sqlc.Paginate(sqlc.PageNull(optScore, &v10, sqlc.DescNullsLast), sqlc.PageAsc(id, "a")),
			wantSQL:  "(((opt_score < $1) OR (opt_score IS NULL)) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:    "ZeroTokenFailsClosed",
			pred:    sqlc.Paginate(sqlc.PageAsc(score, int64(1)), sqlc.PageToken[testScope]{}),
			wantSQL: "FALSE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			da := sqlc.NewArgs()
			got := sqlc.BuildWhere(tc.pred, da.Add)
			if got != tc.wantSQL {
				t.Fatalf("got SQL %q, want %q", got, tc.wantSQL)
			}
			args := da.Values()
			if len(args) != len(tc.wantArgs) {
				t.Fatalf("got args %#v, want %#v", args, tc.wantArgs)
			}
			for i := range args {
				if args[i] != tc.wantArgs[i] {
					t.Fatalf("arg[%d] = %#v, want %#v", i, args[i], tc.wantArgs[i])
				}
			}
		})
	}
}

func TestRuntimeSelectOrderSet(t *testing.T) {
	exprs := [...]string{
		colID:   "id",
		colName: "name",
	}
	hID := sqlc.NewSelect[testScope, string](colID)
	hName := sqlc.NewSelect[testScope, string](colName)
	hBad := sqlc.NewSelect[testScope, string](99)

	// Select default, subset (passing handles directly without .Col()), nil, and invalid column error.
	if s, err := sqlc.AssembleSelect[testScope](nil, exprs[:], "id, name", "Q"); err != nil || s != "id, name" {
		t.Fatalf("default select: got %q, %v", s, err)
	}
	if s, err := sqlc.AssembleSelect([]sqlc.Column[testScope]{hName, hID}, exprs[:], "id, name", "Q"); err != nil || s != "name, id" {
		t.Fatalf("subset select: got %q, %v", s, err)
	}
	if _, err := sqlc.AssembleSelect([]sqlc.Column[testScope]{nil}, exprs[:], "id, name", "Q"); err == nil {
		t.Fatal("expected error for nil column")
	}
	if _, err := sqlc.AssembleSelect([]sqlc.Column[testScope]{hBad}, exprs[:], "id, name", "Q"); err == nil {
		t.Fatal("expected invalid column error")
	}

	// ColID extraction.
	if sqlc.ColID[testScope](hName) != colName || sqlc.ColID[testScope](nil) != 0 {
		t.Fatalf("unexpected ColID: %v", sqlc.ColID[testScope](hName))
	}

	// Order assembly.
	ord := sqlc.NewOrder[testScope]("name")
	if got := sqlc.AssembleOrder[testScope](nil, "ORDER BY id ASC"); got != "ORDER BY id ASC" {
		t.Fatalf("fallback order: got %q", got)
	}
	if got := sqlc.AssembleOrder([]sqlc.Order[testScope]{ord.AscNullsFirst(), ord.DescNullsLast()}, ""); got != " ORDER BY name ASC NULLS FIRST, name DESC NULLS LAST " {
		t.Fatalf("dynamic order: got %q", got)
	}

	// Set assembly: empty error, last-write-wins, lazy fixed set override.
	setName := sqlc.NewSet[testScope, string]("name")
	clearBio := sqlc.NewClear[testScope]("bio")
	addCount := sqlc.NewAdd[testScope, int64]("count")
	rmKey := sqlc.NewJSONSet[testScope]("attrs")

	var da sqlc.Args
	if _, err := sqlc.AssembleSet[testScope](nil, nil, da.Add); !errors.Is(err, sqlc.ErrEmptyUpdate) {
		t.Fatalf("expected ErrEmptyUpdate, got %v", err)
	}

	lazyCalled := false
	fixed := []sqlc.FixedSet{
		{Col: "updated_at", Expr: "updated_at = now()"},
		{Col: "name", Build: func(nextArg func(any) string) string {
			lazyCalled = true
			return "name = " + nextArg("fixed")
		}},
	}
	gotSet, err := sqlc.AssembleSet(fixed, []sqlc.Set[testScope]{
		setName.Set("first"),
		setName.Set("second"),
		clearBio.Clear(),
		addCount.Add(5),
		rmKey.RemoveKey("old"),
	}, da.Add)
	if err != nil {
		t.Fatalf("AssembleSet failed: %v", err)
	}
	if lazyCalled {
		t.Fatal("overridden fixed set Build should not have been called")
	}
	wantSet := "SET updated_at = now(), name = $1, bio = NULL, count = count + $2, attrs = attrs - $3::text"
	if gotSet != wantSet {
		t.Fatalf("got %q, want %q", gotSet, wantSet)
	}
	if len(da.Values()) != 3 || da.Values()[0] != "second" || da.Values()[1] != int64(5) || da.Values()[2] != "old" {
		t.Fatalf("unexpected set args: %#v", da.Values())
	}
}

func TestRuntimeOrderDir(t *testing.T) {
	ord := sqlc.NewOrder[testScope]("created_at")

	tests := []struct {
		name      string
		dir       sqlc.OrderDir
		wantSQL   string
		wantOrder sqlc.Order[testScope]
	}{
		{
			name:      "Asc",
			dir:       sqlc.Asc,
			wantSQL:   " ORDER BY created_at ASC ",
			wantOrder: ord.Asc(),
		},
		{
			name:      "Desc",
			dir:       sqlc.Desc,
			wantSQL:   " ORDER BY created_at DESC ",
			wantOrder: ord.Desc(),
		},
		{
			name:      "AscNullsFirst",
			dir:       sqlc.AscNullsFirst,
			wantSQL:   " ORDER BY created_at ASC NULLS FIRST ",
			wantOrder: ord.AscNullsFirst(),
		},
		{
			name:      "AscNullsLast",
			dir:       sqlc.AscNullsLast,
			wantSQL:   " ORDER BY created_at ASC NULLS LAST ",
			wantOrder: ord.AscNullsLast(),
		},
		{
			name:      "DescNullsFirst",
			dir:       sqlc.DescNullsFirst,
			wantSQL:   " ORDER BY created_at DESC NULLS FIRST ",
			wantOrder: ord.DescNullsFirst(),
		},
		{
			name:      "DescNullsLast",
			dir:       sqlc.DescNullsLast,
			wantSQL:   " ORDER BY created_at DESC NULLS LAST ",
			wantOrder: ord.DescNullsLast(),
		},
		{
			name:      "UnknownDefaultsToAsc",
			dir:       sqlc.OrderDir(99),
			wantSQL:   " ORDER BY created_at ASC ",
			wantOrder: ord.Asc(),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ord.Order(tc.dir)
			if got != tc.wantOrder {
				t.Fatalf("ord.Order(%d) = %#v, want %#v", tc.dir, got, tc.wantOrder)
			}
			if sqlStr := sqlc.AssembleOrder([]sqlc.Order[testScope]{got}, ""); sqlStr != tc.wantSQL {
				t.Fatalf("AssembleOrder = %q, want %q", sqlStr, tc.wantSQL)
			}
		})
	}
}

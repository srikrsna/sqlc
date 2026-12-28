package sqlcx_test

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
	var comb sqlcx.Combinators[testScope]
	id := sqlcx.NewText[testScope]("id")
	score := sqlcx.NewOrdered[testScope, int64]("score")
	flag := sqlcx.NewEq[testScope, bool]("flag")
	nullable := sqlcx.NewNull[testScope]("deleted_at")
	tags := sqlcx.NewArray[testScope, string]("tags", "text")
	matrix := sqlcx.NewArrayEq[testScope, [][]string]("matrix")
	plain := sqlcx.NewPlainJSON[testScope]("meta")
	jb := sqlcx.NewJSON[testScope, []byte]("attrs")

	// Zero-value filter fails closed.
	var da sqlcx.Args
	if got := sqlcx.BuildWhere(sqlcx.Filter[testScope]{}, da.Add); got != "FALSE" {
		t.Fatalf("empty filter: got %q, want FALSE", got)
	}

	// Empty Or() fails closed even inside And().
	da = sqlcx.NewArgs("static")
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
		sqlcx.Filter[testScope]{},
	)
	got := sqlcx.BuildWhere(pred, da.Add)
	if !strings.Contains(got, "ESCAPE '\\'") ||
		!strings.Contains(got, "json_extract_path_text(meta,") ||
		!strings.Contains(got, "jsonb_extract_path_text(attrs,") ||
		!strings.Contains(got, "AND (FALSE)") ||
		!strings.Contains(got, "NOT (FALSE)") {
		t.Fatalf("unexpected WHERE SQL:\n%s", got)
	}
	// Top-level generic combinators work across any query Scope.
	da2 := sqlcx.NewArgs()
	genericPred := sqlcx.And(sqlcx.True[testScope](), sqlcx.Not(sqlcx.False[testScope]()), sqlcx.Or(id.Eq("x")))
	if got2 := sqlcx.BuildWhere(genericPred, da2.Add); got2 != "((TRUE) AND (NOT (FALSE)) AND (id = $1))" {
		t.Fatalf("generic combinators: got %q", got2)
	}
}

func TestRuntimeTupleComparisons(t *testing.T) {
	var comb sqlcx.Combinators[testScope]
	id := sqlcx.NewText[testScope]("id")
	score := sqlcx.NewOrdered[testScope, int64]("score")

	// Multi-column tuple comparisons.
	tests := []struct {
		name     string
		pred     sqlcx.Filter[testScope]
		wantSQL  string
		wantArgs []any
	}{
		{
			name:     "TupleGt",
			pred:     sqlcx.TupleGt(score.Bind(10), id.Bind("a")),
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
			pred:     sqlcx.TupleLt(score.Bind(10), id.Bind("a")),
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
			pred:    sqlcx.TupleGt[testScope](),
			wantSQL: "FALSE",
		},
		{
			name:    "ZeroValueFailsClosed",
			pred:    sqlcx.TupleLt(score.Bind(1), sqlcx.TupleValue[testScope]{}),
			wantSQL: "FALSE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			da := sqlcx.NewArgs()
			got := sqlcx.BuildWhere(tc.pred, da.Add)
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
	vals := []sqlcx.TupleValue[testScope]{score.Bind(1), id.Bind("a")}
	pred := sqlcx.TupleGt(vals...)
	vals[0] = score.Bind(999)
	da := sqlcx.NewArgs()
	_ = sqlcx.BuildWhere(pred, da.Add)
	if da.Values()[0] != int64(1) {
		t.Fatalf("expected defensive copy, got %#v", da.Values())
	}
}

func TestRuntimePaginate(t *testing.T) {
	var comb sqlcx.Combinators[testScope]
	id := sqlcx.NewPage[testScope, string]("id")
	score := sqlcx.NewPage[testScope, int64]("score")
	optScore := sqlcx.NewNullPage[testScope, int64]("opt_score")
	v10 := int64(10)

	tests := []struct {
		name     string
		pred     sqlcx.Filter[testScope]
		wantSQL  string
		wantArgs []any
	}{
		{
			name:    "Empty",
			pred:    sqlcx.Paginate[testScope](),
			wantSQL: "(TRUE)",
		},
		{
			name:     "AllAscTuple",
			pred:     comb.Paginate(score.PageAsc(10), id.PageAsc("a")),
			wantSQL:  "((score, id) > ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "AllDescTuple",
			pred:     sqlcx.Paginate(score.PageDesc(10), id.PageDesc("a")),
			wantSQL:  "((score, id) < ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "MixedDescAsc",
			pred:     sqlcx.Paginate(score.Page(10, sqlcx.Desc), id.Page("a", sqlcx.Asc)),
			wantSQL:  "((score < $1) OR ((score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "ThreeColumnMixed",
			pred:     sqlcx.Paginate(score.PageAsc(1), score.PageDesc(2), id.PageAsc("x")),
			wantSQL:  "((score > $1) OR ((score = $2) AND (score < $3)) OR ((score = $4) AND (score = $5) AND (id > $6)))",
			wantArgs: []any{int64(1), int64(1), int64(2), int64(1), int64(2), "x"},
		},
		{
			name:     "NullableAscNonNull",
			pred:     sqlcx.Paginate(optScore.PageAsc(&v10), id.PageAsc("a")),
			wantSQL:  "(((opt_score > $1) OR (opt_score IS NULL)) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "NullableAscNil",
			pred:     sqlcx.Paginate(optScore.PageAsc(nil), id.PageAsc("a")),
			wantSQL:  "((opt_score IS NULL) AND (id > $1))",
			wantArgs: []any{"a"},
		},
		{
			name:    "NullableAscNilSingle",
			pred:    sqlcx.Paginate(optScore.PageAsc(nil)),
			wantSQL: "(FALSE)",
		},
		{
			name:     "NullableDescNonNull",
			pred:     sqlcx.Paginate(optScore.PageDesc(&v10), id.PageAsc("a")),
			wantSQL:  "((opt_score < $1) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "NullableDescNil",
			pred:     sqlcx.Paginate(optScore.PageDesc(nil), id.PageAsc("a")),
			wantSQL:  "((opt_score IS NOT NULL) OR ((opt_score IS NULL) AND (id > $1)))",
			wantArgs: []any{"a"},
		},
		{
			name:     "NullableAscNullsFirstNil",
			pred:     sqlcx.Paginate(optScore.Page(nil, sqlcx.AscNullsFirst), id.PageAsc("a")),
			wantSQL:  "((opt_score IS NOT NULL) OR ((opt_score IS NULL) AND (id > $1)))",
			wantArgs: []any{"a"},
		},
		{
			name:     "NullableDescNullsLastNonNull",
			pred:     sqlcx.Paginate(optScore.Page(&v10, sqlcx.DescNullsLast), id.PageAsc("a")),
			wantSQL:  "(((opt_score < $1) OR (opt_score IS NULL)) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:    "ZeroTokenFailsClosed",
			pred:    sqlcx.Paginate(score.PageAsc(1), sqlcx.PageToken[testScope]{}),
			wantSQL: "FALSE",
		},
		{
			name:    "ZeroHandleFailsClosed",
			pred:    sqlcx.Paginate((sqlcx.PageOps[testScope, int64]{}).PageAsc(1), (sqlcx.NullPageOps[testScope, int64]{}).PageDesc(nil)),
			wantSQL: "FALSE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			da := sqlcx.NewArgs()
			got := sqlcx.BuildWhere(tc.pred, da.Add)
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
	hID := sqlcx.NewSelect[testScope, string](colID)
	hName := sqlcx.NewSelect[testScope, string](colName)
	hBad := sqlcx.NewSelect[testScope, string](99)

	// Select default, subset (passing handles directly without .Col()), nil, and invalid column error.
	if s, err := sqlcx.AssembleSelect[testScope](nil, exprs[:], "id, name", "Q"); err != nil || s != "id, name" {
		t.Fatalf("default select: got %q, %v", s, err)
	}
	if s, err := sqlcx.AssembleSelect([]sqlcx.Column[testScope]{hName, hID}, exprs[:], "id, name", "Q"); err != nil || s != "name, id" {
		t.Fatalf("subset select: got %q, %v", s, err)
	}
	if _, err := sqlcx.AssembleSelect([]sqlcx.Column[testScope]{nil}, exprs[:], "id, name", "Q"); err == nil {
		t.Fatal("expected error for nil column")
	}
	if _, err := sqlcx.AssembleSelect([]sqlcx.Column[testScope]{hBad}, exprs[:], "id, name", "Q"); err == nil {
		t.Fatal("expected invalid column error")
	}

	// ColID extraction.
	if sqlcx.ColID[testScope](hName) != colName || sqlcx.ColID[testScope](nil) != 0 {
		t.Fatalf("unexpected ColID: %v", sqlcx.ColID[testScope](hName))
	}

	// Order assembly.
	ord := sqlcx.NewOrder[testScope]("name")
	if got := sqlcx.AssembleOrder[testScope](nil, "ORDER BY id ASC"); got != "ORDER BY id ASC" {
		t.Fatalf("fallback order: got %q", got)
	}
	if got := sqlcx.AssembleOrder([]sqlcx.Order[testScope]{ord.AscNullsFirst(), ord.DescNullsLast()}, ""); got != " ORDER BY name ASC NULLS FIRST, name DESC NULLS LAST " {
		t.Fatalf("dynamic order: got %q", got)
	}

	// Set assembly: empty error, last-write-wins, lazy fixed set override.
	setName := sqlcx.NewSet[testScope, string]("name")
	clearBio := sqlcx.NewClear[testScope]("bio")
	addCount := sqlcx.NewAdd[testScope, int64]("count")
	rmKey := sqlcx.NewJSONSet[testScope]("attrs")

	var da sqlcx.Args
	if _, err := sqlcx.AssembleSet[testScope](nil, nil, da.Add); !errors.Is(err, sqlcx.ErrEmptyUpdate) {
		t.Fatalf("expected ErrEmptyUpdate, got %v", err)
	}

	lazyCalled := false
	fixed := []sqlcx.FixedSet{
		{Col: "updated_at", Expr: "updated_at = now()"},
		{Col: "name", Build: func(nextArg func(any) string) string {
			lazyCalled = true
			return "name = " + nextArg("fixed")
		}},
	}
	gotSet, err := sqlcx.AssembleSet(fixed, []sqlcx.Set[testScope]{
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
	ord := sqlcx.NewOrder[testScope]("created_at")

	tests := []struct {
		name      string
		dir       sqlcx.OrderDir
		wantSQL   string
		wantOrder sqlcx.Order[testScope]
	}{
		{
			name:      "Asc",
			dir:       sqlcx.Asc,
			wantSQL:   " ORDER BY created_at ASC ",
			wantOrder: ord.Asc(),
		},
		{
			name:      "Desc",
			dir:       sqlcx.Desc,
			wantSQL:   " ORDER BY created_at DESC ",
			wantOrder: ord.Desc(),
		},
		{
			name:      "AscNullsFirst",
			dir:       sqlcx.AscNullsFirst,
			wantSQL:   " ORDER BY created_at ASC NULLS FIRST ",
			wantOrder: ord.AscNullsFirst(),
		},
		{
			name:      "AscNullsLast",
			dir:       sqlcx.AscNullsLast,
			wantSQL:   " ORDER BY created_at ASC NULLS LAST ",
			wantOrder: ord.AscNullsLast(),
		},
		{
			name:      "DescNullsFirst",
			dir:       sqlcx.DescNullsFirst,
			wantSQL:   " ORDER BY created_at DESC NULLS FIRST ",
			wantOrder: ord.DescNullsFirst(),
		},
		{
			name:      "DescNullsLast",
			dir:       sqlcx.DescNullsLast,
			wantSQL:   " ORDER BY created_at DESC NULLS LAST ",
			wantOrder: ord.DescNullsLast(),
		},
		{
			name:      "UnknownDefaultsToAsc",
			dir:       sqlcx.OrderDir(99),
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
			if sqlStr := sqlcx.AssembleOrder([]sqlcx.Order[testScope]{got}, ""); sqlStr != tc.wantSQL {
				t.Fatalf("AssembleOrder = %q, want %q", sqlStr, tc.wantSQL)
			}
		})
	}
}

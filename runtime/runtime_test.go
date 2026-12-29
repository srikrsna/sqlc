package runtime_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/srikrsna/sqlc/runtime"
)

type testScope struct{}

const (
	colID uint16 = iota + 1
	colName
)

func TestRuntimeFiltersAndCombinators(t *testing.T) {
	var comb runtime.Combinators[testScope]
	id := runtime.NewText[testScope]("id")
	score := runtime.NewOrdered[testScope, int64]("score")
	flag := runtime.NewEq[testScope, bool]("flag")
	nullable := runtime.NewNull[testScope]("deleted_at")
	tags := runtime.NewArray[testScope, string]("tags", "text")
	matrix := runtime.NewArrayEq[testScope, [][]string]("matrix")
	plain := runtime.NewPlainJSON[testScope]("meta")
	jb := runtime.NewJSON[testScope, []byte]("attrs")

	// Zero-value filter fails closed.
	var da runtime.Args
	if got := runtime.BuildWhere(runtime.Filter[testScope]{}, da.Add); got != "FALSE" {
		t.Fatalf("empty filter: got %q, want FALSE", got)
	}

	// Empty Or() fails closed even inside And().
	da = runtime.NewArgs("static")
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
		runtime.Filter[testScope]{},
	)
	got := runtime.BuildWhere(pred, da.Add)
	if !strings.Contains(got, "ESCAPE '\\'") ||
		!strings.Contains(got, "json_extract_path_text(meta,") ||
		!strings.Contains(got, "jsonb_extract_path_text(attrs,") ||
		!strings.Contains(got, "AND (FALSE)") ||
		!strings.Contains(got, "NOT (FALSE)") {
		t.Fatalf("unexpected WHERE SQL:\n%s", got)
	}
	// Top-level generic combinators work across any query Scope.
	da2 := runtime.NewArgs()
	genericPred := runtime.And(runtime.True[testScope](), runtime.Not(runtime.False[testScope]()), runtime.Or(id.Eq("x")))
	if got2 := runtime.BuildWhere(genericPred, da2.Add); got2 != "((TRUE) AND (NOT (FALSE)) AND (id = $1))" {
		t.Fatalf("generic combinators: got %q", got2)
	}
}

func TestRuntimeTupleComparisons(t *testing.T) {
	var comb runtime.Combinators[testScope]
	id := runtime.NewText[testScope]("id")
	score := runtime.NewOrdered[testScope, int64]("score")

	// Multi-column tuple comparisons.
	tests := []struct {
		name     string
		pred     runtime.Filter[testScope]
		wantSQL  string
		wantArgs []any
	}{
		{
			name:     "TupleGt",
			pred:     runtime.TupleGt(score.Bind(10), id.Bind("a")),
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
			pred:     runtime.TupleLt(score.Bind(10), id.Bind("a")),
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
			pred:    runtime.TupleGt[testScope](),
			wantSQL: "FALSE",
		},
		{
			name:    "ZeroValueFailsClosed",
			pred:    runtime.TupleLt(score.Bind(1), runtime.TupleValue[testScope]{}),
			wantSQL: "FALSE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			da := runtime.NewArgs()
			got := runtime.BuildWhere(tc.pred, da.Add)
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
	vals := []runtime.TupleValue[testScope]{score.Bind(1), id.Bind("a")}
	pred := runtime.TupleGt(vals...)
	vals[0] = score.Bind(999)
	da := runtime.NewArgs()
	_ = runtime.BuildWhere(pred, da.Add)
	if da.Values()[0] != int64(1) {
		t.Fatalf("expected defensive copy, got %#v", da.Values())
	}
}

func TestRuntimePaginate(t *testing.T) {
	var comb runtime.Combinators[testScope]
	id := runtime.NewPage[testScope, string]("id")
	score := runtime.NewPage[testScope, int64]("score")
	optScore := runtime.NewNullPage[testScope, int64]("opt_score")
	v10 := int64(10)

	tests := []struct {
		name     string
		pred     runtime.Filter[testScope]
		wantSQL  string
		wantArgs []any
	}{
		{
			name:    "Empty",
			pred:    runtime.Paginate[testScope](),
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
			pred:     runtime.Paginate(score.PageDesc(10), id.PageDesc("a")),
			wantSQL:  "((score, id) < ($1, $2))",
			wantArgs: []any{int64(10), "a"},
		},
		{
			name:     "MixedDescAsc",
			pred:     runtime.Paginate(score.Page(10, runtime.Desc), id.Page("a", runtime.Asc)),
			wantSQL:  "((score < $1) OR ((score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "ThreeColumnMixed",
			pred:     runtime.Paginate(score.PageAsc(1), score.PageDesc(2), id.PageAsc("x")),
			wantSQL:  "((score > $1) OR ((score = $2) AND (score < $3)) OR ((score = $4) AND (score = $5) AND (id > $6)))",
			wantArgs: []any{int64(1), int64(1), int64(2), int64(1), int64(2), "x"},
		},
		{
			name:     "NullableAscNonNull",
			pred:     runtime.Paginate(optScore.PageAsc(&v10), id.PageAsc("a")),
			wantSQL:  "(((opt_score > $1) OR (opt_score IS NULL)) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "NullableAscNil",
			pred:     runtime.Paginate(optScore.PageAsc(nil), id.PageAsc("a")),
			wantSQL:  "((opt_score IS NULL) AND (id > $1))",
			wantArgs: []any{"a"},
		},
		{
			name:    "NullableAscNilSingle",
			pred:    runtime.Paginate(optScore.PageAsc(nil)),
			wantSQL: "(FALSE)",
		},
		{
			name:     "NullableDescNonNull",
			pred:     runtime.Paginate(optScore.PageDesc(&v10), id.PageAsc("a")),
			wantSQL:  "((opt_score < $1) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:     "NullableDescNil",
			pred:     runtime.Paginate(optScore.PageDesc(nil), id.PageAsc("a")),
			wantSQL:  "((opt_score IS NOT NULL) OR ((opt_score IS NULL) AND (id > $1)))",
			wantArgs: []any{"a"},
		},
		{
			name:     "NullableAscNullsFirstNil",
			pred:     runtime.Paginate(optScore.Page(nil, runtime.AscNullsFirst), id.PageAsc("a")),
			wantSQL:  "((opt_score IS NOT NULL) OR ((opt_score IS NULL) AND (id > $1)))",
			wantArgs: []any{"a"},
		},
		{
			name:     "NullableDescNullsLastNonNull",
			pred:     runtime.Paginate(optScore.Page(&v10, runtime.DescNullsLast), id.PageAsc("a")),
			wantSQL:  "(((opt_score < $1) OR (opt_score IS NULL)) OR ((opt_score = $2) AND (id > $3)))",
			wantArgs: []any{int64(10), int64(10), "a"},
		},
		{
			name:    "ZeroTokenFailsClosed",
			pred:    runtime.Paginate(score.PageAsc(1), runtime.PageToken[testScope]{}),
			wantSQL: "FALSE",
		},
		{
			name:    "ZeroHandleFailsClosed",
			pred:    runtime.Paginate((runtime.PageOps[testScope, int64]{}).PageAsc(1), (runtime.NullPageOps[testScope, int64]{}).PageDesc(nil)),
			wantSQL: "FALSE",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			da := runtime.NewArgs()
			got := runtime.BuildWhere(tc.pred, da.Add)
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
	hID := runtime.NewSelect[testScope, string](colID)
	hName := runtime.NewSelect[testScope, string](colName)
	hBad := runtime.NewSelect[testScope, string](99)

	// Select default, subset (passing handles directly without .Col()), nil, and invalid column error.
	if s, err := runtime.AssembleSelect[testScope](nil, exprs[:], "id, name", "Q"); err != nil || s != "id, name" {
		t.Fatalf("default select: got %q, %v", s, err)
	}
	if s, err := runtime.AssembleSelect([]runtime.Column[testScope]{hName, hID}, exprs[:], "id, name", "Q"); err != nil || s != "name, id" {
		t.Fatalf("subset select: got %q, %v", s, err)
	}
	if _, err := runtime.AssembleSelect([]runtime.Column[testScope]{nil}, exprs[:], "id, name", "Q"); err == nil {
		t.Fatal("expected error for nil column")
	}
	if _, err := runtime.AssembleSelect([]runtime.Column[testScope]{hBad}, exprs[:], "id, name", "Q"); err == nil {
		t.Fatal("expected invalid column error")
	}

	// ColID extraction.
	if runtime.ColID[testScope](hName) != colName || runtime.ColID[testScope](nil) != 0 {
		t.Fatalf("unexpected ColID: %v", runtime.ColID[testScope](hName))
	}

	// Order assembly.
	ord := runtime.NewOrder[testScope]("name")
	if got := runtime.AssembleOrder[testScope](nil, "ORDER BY id ASC"); got != "ORDER BY id ASC" {
		t.Fatalf("fallback order: got %q", got)
	}
	if got := runtime.AssembleOrder([]runtime.Order[testScope]{ord.AscNullsFirst(), ord.DescNullsLast()}, ""); got != " ORDER BY name ASC NULLS FIRST, name DESC NULLS LAST " {
		t.Fatalf("dynamic order: got %q", got)
	}

	// Set assembly: empty error, last-write-wins, lazy fixed set override.
	setName := runtime.NewSet[testScope, string]("name")
	clearBio := runtime.NewClear[testScope]("bio")
	addCount := runtime.NewAdd[testScope, int64]("count")
	rmKey := runtime.NewJSONSet[testScope]("attrs")

	var da runtime.Args
	if _, err := runtime.AssembleSet[testScope](nil, nil, da.Add); !errors.Is(err, runtime.ErrEmptyUpdate) {
		t.Fatalf("expected ErrEmptyUpdate, got %v", err)
	}

	lazyCalled := false
	fixed := []runtime.FixedSet{
		{Col: "updated_at", Expr: "updated_at = now()"},
		{Col: "name", Build: func(nextArg func(any) string) string {
			lazyCalled = true
			return "name = " + nextArg("fixed")
		}},
	}
	gotSet, err := runtime.AssembleSet(fixed, []runtime.Set[testScope]{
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
	ord := runtime.NewOrder[testScope]("created_at")

	tests := []struct {
		name      string
		dir       runtime.OrderDir
		wantSQL   string
		wantOrder runtime.Order[testScope]
	}{
		{
			name:      "Asc",
			dir:       runtime.Asc,
			wantSQL:   " ORDER BY created_at ASC ",
			wantOrder: ord.Asc(),
		},
		{
			name:      "Desc",
			dir:       runtime.Desc,
			wantSQL:   " ORDER BY created_at DESC ",
			wantOrder: ord.Desc(),
		},
		{
			name:      "AscNullsFirst",
			dir:       runtime.AscNullsFirst,
			wantSQL:   " ORDER BY created_at ASC NULLS FIRST ",
			wantOrder: ord.AscNullsFirst(),
		},
		{
			name:      "AscNullsLast",
			dir:       runtime.AscNullsLast,
			wantSQL:   " ORDER BY created_at ASC NULLS LAST ",
			wantOrder: ord.AscNullsLast(),
		},
		{
			name:      "DescNullsFirst",
			dir:       runtime.DescNullsFirst,
			wantSQL:   " ORDER BY created_at DESC NULLS FIRST ",
			wantOrder: ord.DescNullsFirst(),
		},
		{
			name:      "DescNullsLast",
			dir:       runtime.DescNullsLast,
			wantSQL:   " ORDER BY created_at DESC NULLS LAST ",
			wantOrder: ord.DescNullsLast(),
		},
		{
			name:      "UnknownDefaultsToAsc",
			dir:       runtime.OrderDir(99),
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
			if sqlStr := runtime.AssembleOrder([]runtime.Order[testScope]{got}, ""); sqlStr != tc.wantSQL {
				t.Fatalf("AssembleOrder = %q, want %q", sqlStr, tc.wantSQL)
			}
		})
	}
}

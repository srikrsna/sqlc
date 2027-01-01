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

	// Empty In() must evaluate to FALSE; empty NotIn() must evaluate to TRUE.
	da3 := runtime.NewArgs()
	if gotIn := runtime.BuildWhere(score.In(), da3.Add); gotIn != "(FALSE)" {
		t.Fatalf("empty In(): got %q, want (FALSE)", gotIn)
	}
	if gotNotIn := runtime.BuildWhere(score.NotIn(), da3.Add); gotNotIn != "(TRUE)" {
		t.Fatalf("empty NotIn(): got %q, want (TRUE)", gotNotIn)
	}
	if len(da3.Values()) != 0 {
		t.Fatalf("empty In()/NotIn() should bind 0 args, got %#v", da3.Values())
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
			name:     "SingleAsc",
			pred:     comb.Paginate(id.PageAsc("z")),
			wantSQL:  "(id > $1)",
			wantArgs: []any{"z"},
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
			wantSQL: "(FALSE)",
		},
		{
			name:     "ZeroTokenFailsClosedInsideAnd",
			pred:     runtime.And(runtime.NewText[testScope]("name").Eq("a"), runtime.Paginate(score.PageAsc(1), runtime.PageToken[testScope]{})),
			wantSQL:  "((name = $1) AND (FALSE))",
			wantArgs: []any{"a"},
		},
		{
			name:    "ZeroHandleFailsClosed",
			pred:    runtime.Paginate((runtime.PageOps[testScope, int64]{}).PageAsc(1), (runtime.NullPageOps[testScope, int64]{}).PageDesc(nil)),
			wantSQL: "(FALSE)",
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

	// NullPtrPageOps must pass *T directly without dereferencing (for pointer-only Valuer / noCopy types).
	type ptrCursor struct{ label string }
	optPtr := runtime.NewNullPtrPage[testScope, ptrCursor]("opt_ptr")
	cur := &ptrCursor{label: "k1"}
	{
		da := runtime.NewArgs()
		got := runtime.BuildWhere(runtime.Paginate(optPtr.PageAsc(cur), id.PageAsc("a")), da.Add)
		want := "(((opt_ptr > $1) OR (opt_ptr IS NULL)) OR ((opt_ptr = $2) AND (id > $3)))"
		if got != want {
			t.Fatalf("NullPtrPageOps Asc non-nil: got %q, want %q", got, want)
		}
		args := da.Values()
		if len(args) != 3 || args[0] != cur || args[1] != cur || args[2] != "a" {
			t.Fatalf("NullPtrPageOps Asc args should retain *ptrCursor pointer: %#v", args)
		}
	}
	{
		da := runtime.NewArgs()
		got := runtime.BuildWhere(runtime.Paginate(optPtr.PageDesc(cur), id.PageAsc("a")), da.Add)
		want := "((opt_ptr < $1) OR ((opt_ptr = $2) AND (id > $3)))"
		if got != want {
			t.Fatalf("NullPtrPageOps Desc non-nil: got %q, want %q", got, want)
		}
		if args := da.Values(); len(args) != 3 || args[0] != cur || args[1] != cur {
			t.Fatalf("NullPtrPageOps Desc args: %#v", args)
		}
	}
	{
		da := runtime.NewArgs()
		got := runtime.BuildWhere(runtime.Paginate(optPtr.PageDesc(nil), id.PageAsc("a")), da.Add)
		want := "((opt_ptr IS NOT NULL) OR ((opt_ptr IS NULL) AND (id > $1)))"
		if got != want {
			t.Fatalf("NullPtrPageOps Desc nil: got %q, want %q", got, want)
		}
	}
	{
		da := runtime.NewArgs()
		got := runtime.BuildWhere(runtime.Paginate(optPtr.PageAsc(nil), id.PageAsc("a")), da.Add)
		want := "((opt_ptr IS NULL) AND (id > $1))"
		if got != want {
			t.Fatalf("NullPtrPageOps Asc nil: got %q, want %q", got, want)
		}
	}
	{
		da := runtime.NewArgs()
		got := runtime.BuildWhere(runtime.Paginate((runtime.NullPtrPageOps[testScope, ptrCursor]{}).PageAsc(cur)), da.Add)
		if got != "(FALSE)" {
			t.Fatalf("NullPtrPageOps zero handle: got %q, want (FALSE)", got)
		}
	}
}

func TestRuntimeSelectOrderSet(t *testing.T) {
	exprs := [...]string{
		colID:   "id",
		colName: "name",
	}
	hID := runtime.NewSelect[testScope](colID)
	hName := runtime.NewSelect[testScope](colName)
	hBad := runtime.NewSelect[testScope](99)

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

	// Lazy parameter SELECT and ORDER BY builders.
	selExprs := [...]runtime.SelectExpr{
		colID:   {Expr: "id"},
		colName: {Build: func(nextArg func(any) string) string { return "(name = " + nextArg("needle") + ") AS hit" }},
	}
	var daSel runtime.Args
	if s, err := runtime.AssembleSelectExpr([]runtime.Column[testScope]{hID}, selExprs[:], func(nextArg func(any) string) string {
		return "id, (name = " + nextArg("needle") + ") AS hit"
	}, daSel.Add, "Q"); err != nil || s != "id" || len(daSel.Values()) != 0 {
		t.Fatalf("AssembleSelectExpr omitting lazy col: sql=%q args=%v err=%v", s, daSel.Values(), err)
	}
	if s, err := runtime.AssembleSelectExpr([]runtime.Column[testScope]{hID, hName}, selExprs[:], func(nextArg func(any) string) string {
		return "id, (name = " + nextArg("needle") + ") AS hit"
	}, daSel.Add, "Q"); err != nil || s != "id, (name = $1) AS hit" || len(daSel.Values()) != 1 {
		t.Fatalf("AssembleSelectExpr including lazy col: sql=%q args=%v err=%v", s, daSel.Values(), err)
	}
	if s, err := runtime.AssembleSelectExpr[testScope](nil, selExprs[:], func(nextArg func(any) string) string {
		return "id, (name = " + nextArg("needle") + ") AS hit"
	}, daSel.Add, "Q"); err != nil || s != "id, (name = $2) AS hit" || len(daSel.Values()) != 2 {
		t.Fatalf("AssembleSelectExpr default: sql=%q args=%v err=%v", s, daSel.Values(), err)
	}
	if _, err := runtime.AssembleSelectExpr([]runtime.Column[testScope]{hBad}, selExprs[:], func(func(any) string) string { return "" }, daSel.Add, "Q"); err == nil {
		t.Fatal("expected error for invalid column in AssembleSelectExpr")
	}

	// Order assembly.
	ord := runtime.NewOrder[testScope]("name")
	if got := runtime.AssembleOrder[testScope](nil, "ORDER BY id ASC"); got != "ORDER BY id ASC" {
		t.Fatalf("fallback order: got %q", got)
	}
	if got := runtime.AssembleOrder([]runtime.Order[testScope]{ord.AscNullsFirst(), ord.DescNullsLast()}, ""); got != " ORDER BY name ASC NULLS FIRST, name DESC NULLS LAST " {
		t.Fatalf("dynamic order: got %q", got)
	}
	var daOrd runtime.Args
	if got := runtime.AssembleOrderBuild([]runtime.Order[testScope]{ord.Asc()}, func(nextArg func(any) string) string {
		return "ORDER BY name = " + nextArg("x")
	}, daOrd.Add); got != " ORDER BY name ASC " || len(daOrd.Values()) != 0 {
		t.Fatalf("AssembleOrderBuild override should not bind fallback arg: got %q args=%v", got, daOrd.Values())
	}
	if got := runtime.AssembleOrderBuild[testScope](nil, func(nextArg func(any) string) string {
		return "ORDER BY name = " + nextArg("x")
	}, daOrd.Add); got != "ORDER BY name = $1" || len(daOrd.Values()) != 1 {
		t.Fatalf("AssembleOrderBuild fallback should bind arg: got %q args=%v", got, daOrd.Values())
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
	wantSet := "SET updated_at = now(), name = $1, bio = NULL, count = COALESCE(count, 0) + $2, attrs = attrs - $3::text"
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

func TestRuntimeArgsAddOnceAndArrayElems(t *testing.T) {
	da := runtime.NewArgs("eager")
	var slot string
	if p1 := da.AddOnce(&slot, "shared"); p1 != "$2" {
		t.Fatalf("first AddOnce = %q, want $2", p1)
	}
	if p2 := da.AddOnce(&slot, "ignored_second_call"); p2 != "$2" {
		t.Fatalf("second AddOnce = %q, want $2", p2)
	}
	if len(da.Values()) != 2 || da.Values()[0] != "eager" || da.Values()[1] != "shared" {
		t.Fatalf("unexpected Args.Values(): %#v", da.Values())
	}

	tags := runtime.NewArrayElems[testScope, string]("tags", "text")
	da2 := runtime.NewArgs()
	got := runtime.BuildWhere(runtime.And(
		tags.Eq(nil),
		tags.Eq([]string{"a", "b"}),
		tags.Neq([]string{}),
		tags.Neq([]string{"c"}),
		tags.Contains("d"),
		tags.ContainsAll(),
		tags.ContainsAll("e", "f"),
		tags.Overlap(),
		tags.Overlap("g", "h"),
	), da2.Add)
	for _, want := range []string{
		"tags = '{}'::text[]",
		"tags = ARRAY[$1, $2]::text[]",
		"tags <> '{}'::text[]",
		"tags <> ARRAY[$3]::text[]",
		"tags @> ARRAY[$4]::text[]",
		"tags @> '{}'::text[]",
		"tags @> ARRAY[$5, $6]::text[]",
		"tags && '{}'::text[]",
		"tags && ARRAY[$7, $8]::text[]",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	if len(da2.Values()) != 8 {
		t.Fatalf("got %d args, want 8: %#v", len(da2.Values()), da2.Values())
	}
}

package sqlc_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/srikrsna/sqlc"
)

type testScope struct{}
type testCol uint16

const (
	colID testCol = iota + 1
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
	if len(da.Values()) < 20 || da.Values()[0] != "static" {
		t.Fatalf("unexpected args: %#v", da.Values())
	}
}

func TestRuntimeSelectOrderSet(t *testing.T) {
	exprs := [...]string{
		colID:   "id",
		colName: "name",
	}
	// Select default, subset, and invalid column error.
	if s, err := sqlc.AssembleSelect[testCol](nil, exprs[:], "id, name", "Q"); err != nil || s != "id, name" {
		t.Fatalf("default select: got %q, %v", s, err)
	}
	if s, err := sqlc.AssembleSelect([]testCol{colName}, exprs[:], "id, name", "Q"); err != nil || s != "name" {
		t.Fatalf("subset select: got %q, %v", s, err)
	}
	if _, err := sqlc.AssembleSelect([]testCol{99}, exprs[:], "id, name", "Q"); err == nil {
		t.Fatal("expected invalid column error")
	}

	// SelectCol & ExtractSelectCol.
	h := sqlc.NewSelect[testCol, string](colName)
	if h.Col() != colName || sqlc.ExtractSelectCol(h) != colName {
		t.Fatalf("unexpected SelectCol token: %v", h.Col())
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

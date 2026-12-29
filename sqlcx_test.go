package sqlcx_test

import (
	"errors"
	"testing"

	sqlcx "github.com/srikrsna/sqlc"
	"github.com/srikrsna/sqlc/runtime"
)

type scope struct{}

func TestPublicAPI(t *testing.T) {
	id := runtime.NewText[scope]("id")
	score := runtime.NewOrdered[scope, int64]("score")
	scorePage := runtime.NewPage[scope, int64]("score")
	idPage := runtime.NewPage[scope, string]("id")
	ord := runtime.NewOrder[scope]("score")

	// Combinators and type aliases match runtime types identically.
	var pred sqlcx.Filter[scope] = sqlcx.And(
		sqlcx.True[scope](),
		sqlcx.Not(sqlcx.False[scope]()),
		sqlcx.Or(id.Eq("a")),
	)
	var da runtime.Args
	if got := runtime.BuildWhere(pred, da.Add); got != "((TRUE) AND (NOT (FALSE)) AND (id = $1))" {
		t.Fatalf("combinators SQL = %q", got)
	}

	// Tuple helpers.
	for _, tc := range []struct {
		name string
		f    sqlcx.Filter[scope]
		want string
	}{
		{"Gt", sqlcx.TupleGt(score.Bind(1), id.Bind("a")), "((score, id) > ($1, $2))"},
		{"Gte", sqlcx.TupleGte(score.Bind(1), id.Bind("a")), "((score, id) >= ($1, $2))"},
		{"Lt", sqlcx.TupleLt(score.Bind(1), id.Bind("a")), "((score, id) < ($1, $2))"},
		{"Lte", sqlcx.TupleLte(score.Bind(1), id.Bind("a")), "((score, id) <= ($1, $2))"},
		{"Paginate", sqlcx.Paginate(scorePage.Page(1, sqlcx.Desc), idPage.Page("a", sqlcx.Asc)), "((score < $1) OR ((score = $2) AND (id > $3)))"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a runtime.Args
			if got := runtime.BuildWhere(tc.f, a.Add); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	// OrderDir constants.
	var o sqlcx.Order[scope] = ord.Order(sqlcx.DescNullsLast)
	if got := runtime.AssembleOrder([]sqlcx.Order[scope]{o}, ""); got != " ORDER BY score DESC NULLS LAST " {
		t.Fatalf("order SQL = %q", got)
	}

	// ErrEmptyUpdate identity.
	var a runtime.Args
	if _, err := runtime.AssembleSet[scope](nil, nil, a.Add); !errors.Is(err, sqlcx.ErrEmptyUpdate) {
		t.Fatalf("expected sqlcx.ErrEmptyUpdate, got %v", err)
	}
}

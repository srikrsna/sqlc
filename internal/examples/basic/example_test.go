package basic_test

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	sqlcx "github.com/srikrsna/sqlc"
	"github.com/srikrsna/sqlc/internal/examples/basic/db"
	"github.com/srikrsna/sqlc/internal/examples/basic/types"
)

//go:embed schema.sql
var schemaSQL string

var testDB *sql.DB

func ensureDockerHost() {
	if os.Getenv("DOCKER_HOST") != "" {
		return
	}
	if _, err := os.Stat("/var/run/docker.sock"); err == nil {
		return
	}
	out, err := exec.Command("docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
	if err == nil {
		if host := strings.TrimSpace(string(out)); host != "" {
			_ = os.Setenv("DOCKER_HOST", host)
		}
	}
}

func TestMain(m *testing.M) {
	ensureDockerHost()
	ctx := context.Background()

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_USER":     "test",
				"POSTGRES_PASSWORD": "test",
				"POSTGRES_DB":       "testdb",
			},
			WaitingFor: wait.ForAll(
				wait.ForListeningPort("5432/tcp"),
				wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
			).WithDeadline(60 * time.Second),
		},
		Started: true,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "start postgres container: %v\n", err)
		os.Exit(1)
	}

	var code int
	defer func() {
		if testDB != nil {
			_ = testDB.Close()
		}
		_ = container.Terminate(context.Background())
		os.Exit(code)
	}()

	host, err := container.Host(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "postgres host: %v\n", err)
		code = 1
		return
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		fmt.Fprintf(os.Stderr, "postgres port: %v\n", err)
		code = 1
		return
	}

	dsn := fmt.Sprintf("postgres://test:test@%s:%s/testdb?sslmode=disable", host, port.Port())
	testDB, err = sql.Open("pgx", dsn)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sql.Open: %v\n", err)
		code = 1
		return
	}
	if err := testDB.PingContext(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "db ping: %v\n", err)
		code = 1
		return
	}
	if _, err := testDB.ExecContext(ctx, schemaSQL); err != nil {
		fmt.Fprintf(os.Stderr, "apply schema.sql: %v\n", err)
		code = 1
		return
	}

	code = m.Run()
}

func resetTables(t *testing.T) {
	t.Helper()
	if _, err := testDB.ExecContext(context.Background(), `TRUNCATE change_requests, credentials, accounts CASCADE`); err != nil {
		t.Fatalf("truncate tables: %v", err)
	}
}

func TestListAccountsProjection(t *testing.T) {
	resetTables(t)
	ctx := context.Background()
	q := db.New(testDB)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Seed accounts via generated CreateAccount + deterministic timestamps.
	seed := []struct {
		p  db.CreateAccountParams
		ts time.Time
	}{
		{
			p: db.CreateAccountParams{
				ID:       "acc_1",
				OrgName:  "100% Acme_One",
				Status:   types.AccountStatusVerified,
				Tags:     types.Tags{"enterprise", "us"},
				Metadata: types.StringMap{"region": "us"},
				Seats:    10,
			},
			ts: t0,
		},
		{
			p: db.CreateAccountParams{
				ID:       "acc_2",
				OrgName:  "100% Acme_Two",
				Status:   types.AccountStatusVerified,
				Tags:     types.Tags{"enterprise"},
				Metadata: types.StringMap{"region": "us"},
				Seats:    20,
			},
			ts: t0.Add(time.Minute),
		},
		{
			// Must NOT match ContainsFold("100% acme_") because % and _ are escaped!
			p: db.CreateAccountParams{
				ID:       "acc_3",
				OrgName:  "1000 AcmeXThree",
				Status:   types.AccountStatusVerified,
				Tags:     types.Tags{"enterprise"},
				Metadata: types.StringMap{"region": "us"},
				Seats:    30,
			},
			ts: t0.Add(2 * time.Minute),
		},
		{
			// Filtered out by status + region.
			p: db.CreateAccountParams{
				ID:       "acc_4",
				OrgName:  "100% Acme_EU",
				Status:   types.AccountStatusUnverified,
				Tags:     types.Tags{"enterprise"},
				Metadata: types.StringMap{"region": "eu"},
				Seats:    5,
			},
			ts: t0.Add(3 * time.Minute),
		},
	}
	for _, s := range seed {
		if _, err := q.CreateAccount(ctx, s.p); err != nil {
			t.Fatalf("CreateAccount(%s): %v", s.p.ID, err)
		}
		if _, err := testDB.ExecContext(ctx, `UPDATE accounts SET create_time = $1, update_time = $1 WHERE id = $2`, s.ts, s.p.ID); err != nil {
			t.Fatalf("set timestamps(%s): %v", s.p.ID, err)
		}
	}

	f := db.ListAccountsFields
	baseFilter := f.And(
		f.Status.Eq(types.AccountStatusVerified),
		f.Tags.Contains("enterprise"),
		f.Metadata.PathEq("us", "region"),
		f.OrgName.ContainsFold("100% acme_"),
	)

	// Page 1: partial select (id, org_name, create_time) with Limit 1.
	page1, err := q.ListAccounts(ctx, db.ListAccountsParams{
		Select:  []db.ListAccountsColumn{f.ID, f.OrgName, f.CreateTime},
		Filter:  baseFilter,
		OrderBy: []db.ListAccountsOrder{f.CreateTime.Asc(), f.ID.Asc()},
		Limit:   1,
	})
	if err != nil {
		t.Fatalf("ListAccounts page 1: %v", err)
	}
	if len(page1) != 1 || page1[0].ID != "acc_1" || page1[0].OrgName != "100% Acme_One" {
		t.Fatalf("unexpected page 1: %#v", page1)
	}
	if page1[0].Seats != 0 || page1[0].Status != "" {
		t.Fatalf("unselected columns should remain zero: %#v", page1[0])
	}

	// Page 2: composite tuple keyset pagination ((create_time, id) > ($..., $...)).
	page2, err := q.ListAccounts(ctx, db.ListAccountsParams{
		Select: []db.ListAccountsColumn{f.ID, f.OrgName},
		Filter: f.And(
			baseFilter,
			f.Paginate(f.CreateTime.PageAsc(page1[0].CreateTime), f.ID.PageAsc(page1[0].ID)),
		),
		OrderBy: []db.ListAccountsOrder{f.CreateTime.Asc(), f.ID.Asc()},
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("ListAccounts page 2: %v", err)
	}
	if len(page2) != 1 || page2[0].ID != "acc_2" || page2[0].OrgName != "100% Acme_Two" {
		t.Fatalf("unexpected page 2: %#v", page2)
	}
}

func TestListCredentialsWithChangeRequest(t *testing.T) {
	resetTables(t)
	ctx := context.Background()
	q := db.New(testDB)
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	expEarly := t0.Add(24 * time.Hour)
	expLate := t0.Add(48 * time.Hour)

	if _, err := q.CreateAccount(ctx, db.CreateAccountParams{
		ID: "acc_1", OrgName: "Acme", Status: types.AccountStatusVerified,
		Tags: types.Tags{}, Metadata: types.StringMap{}, Seats: 1,
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// Insert 3 credentials: one with NULL expire_time, two with distinct expire_times.
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO credentials (id, account_id, recipient_email, recipient_name, published, void, view_count, attributes, expire_time)
			 VALUES ($1, $2, $3, $4, true, false, $5, $6, $7)`,
			[]any{"crd_nil", "acc_1", "null@example.com", "NullExp", int64(1), `{"tier":"free"}`, nil},
		},
		{
			`INSERT INTO credentials (id, account_id, recipient_email, recipient_name, published, void, view_count, attributes, expire_time)
			 VALUES ($1, $2, $3, $4, true, false, $5, $6, $7)`,
			[]any{"crd_late", "acc_1", "alice@example.com", "Alice", int64(7), `{"role":"speaker"}`, expLate},
		},
		{
			`INSERT INTO credentials (id, account_id, recipient_email, recipient_name, published, void, view_count, attributes, expire_time)
			 VALUES ($1, $2, $3, $4, true, false, $5, $6, $7)`,
			[]any{"crd_early", "acc_1", "bob@example.com", "Bob", int64(2), `{}`, expEarly},
		},
		{
			`INSERT INTO change_requests (id, credential_id, subject, body)
			 VALUES ('cr_1', 'crd_late', 'Fix name', 'Please update spelling')`,
			nil,
		},
	} {
		if _, err := testDB.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed SQL: %v", err)
		}
	}

	f := db.ListCredentialsWithChangeRequestFields
	dir := sqlcx.Desc // PostgreSQL DESC defaults to NULLS FIRST.

	// First page: LIMIT 2 -> crd_nil (NULL expire_time, no CR), then crd_late (with hydrated CR).
	page1, err := q.ListCredentialsWithChangeRequest(ctx, db.ListCredentialsWithChangeRequestParams{
		AccountID: "acc_1",
		Filter:    f.And(f.C.Published.Eq(true), f.C.Void.Eq(false)),
		OrderBy:   []db.ListCredentialsWithChangeRequestOrder{f.C.ExpireTime.Order(dir), f.C.ID.Asc()},
		Limit:     2,
	})
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(page1) != 2 {
		t.Fatalf("got %d rows, want 2", len(page1))
	}
	if page1[0].Credential.ID != "crd_nil" || page1[0].Credential.ExpireTime != nil || page1[0].ChangeRequest != nil {
		t.Fatalf("unexpected page1[0]: %#v", page1[0])
	}
	if page1[1].Credential.ID != "crd_late" || page1[1].Credential.ViewCount != 7 || page1[1].Credential.Attributes["role"] != "speaker" {
		t.Fatalf("unexpected page1[1].Credential: %#v", page1[1].Credential)
	}
	if page1[1].ChangeRequest == nil || page1[1].ChangeRequest.ID != "cr_1" || page1[1].ChangeRequest.Subject != "Fix name" {
		t.Fatalf("expected hydrated ChangeRequest on page1[1], got %#v", page1[1].ChangeRequest)
	}

	// Second page using nullable DESC + non-null ASC cursor from page1[1].
	last := page1[1].Credential
	page2, err := q.ListCredentialsWithChangeRequest(ctx, db.ListCredentialsWithChangeRequestParams{
		AccountID: "acc_1",
		Filter: f.And(
			f.C.Published.Eq(true),
			f.C.Void.Eq(false),
			f.Paginate(f.C.ExpireTime.Page(last.ExpireTime, dir), f.C.ID.PageAsc(last.ID)),
		),
		OrderBy: []db.ListCredentialsWithChangeRequestOrder{f.C.ExpireTime.Order(dir), f.C.ID.Asc()},
		Limit:   2,
	})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(page2) != 1 || page2[0].Credential.ID != "crd_early" || page2[0].ChangeRequest != nil {
		t.Fatalf("unexpected page 2: %#v", page2)
	}

	// Also verify cursor starting from NULL (page1[0]) advances into non-null rows under DESC NULLS FIRST.
	afterNull, err := q.ListCredentialsWithChangeRequest(ctx, db.ListCredentialsWithChangeRequestParams{
		AccountID: "acc_1",
		Filter: f.And(
			f.C.Published.Eq(true),
			f.Paginate(f.C.ExpireTime.Page(page1[0].Credential.ExpireTime, dir), f.C.ID.PageAsc(page1[0].Credential.ID)),
		),
		OrderBy: []db.ListCredentialsWithChangeRequestOrder{f.C.ExpireTime.Order(dir), f.C.ID.Asc()},
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("afterNull: %v", err)
	}
	if len(afterNull) != 2 || afterNull[0].Credential.ID != "crd_late" || afterNull[1].Credential.ID != "crd_early" {
		t.Fatalf("unexpected afterNull rows: %#v", afterNull)
	}
}

func TestListRecipientStatsMultiSlot(t *testing.T) {
	resetTables(t)
	ctx := context.Background()
	q := db.New(testDB)

	if _, err := q.CreateAccount(ctx, db.CreateAccountParams{
		ID: "acc_1", OrgName: "Acme", Status: types.AccountStatusVerified,
		Tags: types.Tags{}, Metadata: types.StringMap{}, Seats: 1,
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	for _, c := range []struct {
		id, email string
		pub, void bool
	}{
		{"c1", "alice@example.com", true, false},
		{"c2", "alice@example.com", true, false},
		{"c3", "alice@example.com", true, false},
		{"c4", "alice@example.com", true, true},   // excluded by CTE __creds
		{"c5", "bob@example.com", true, false},    // count=1, excluded by HAVING __agg
		{"c6", "carol@example.com", false, false}, // excluded by CTE __creds
		{"c7", "carol@example.com", true, false},
		{"c8", "carol@example.com", true, false},
	} {
		if _, err := testDB.ExecContext(ctx,
			`INSERT INTO credentials (id, account_id, recipient_email, recipient_name, published, void) VALUES ($1, 'acc_1', $2, 'Name', $3, $4)`,
			c.id, c.email, c.pub, c.void,
		); err != nil {
			t.Fatalf("seed credential %s: %v", c.id, err)
		}
	}

	cf := db.ListRecipientStatsCredsFields
	af := db.ListRecipientStatsAggFields
	sf := db.ListRecipientStatsFields

	rows, err := q.ListRecipientStats(ctx, db.ListRecipientStatsParams{
		Select:  []db.ListRecipientStatsColumn{sf.RecipientEmail, sf.TotalCount},
		Creds:   cf.And(cf.Published.Eq(true), cf.Void.Eq(false)),
		Agg:     af.TotalCount.Gte(2),
		OrderBy: []db.ListRecipientStatsOrder{sf.TotalCount.Desc(), sf.RecipientEmail.Asc()},
		Limit:   10,
	})
	if err != nil {
		t.Fatalf("ListRecipientStats: %v", err)
	}
	if len(rows) != 2 ||
		rows[0].RecipientEmail != "alice@example.com" || rows[0].TotalCount != 3 ||
		rows[1].RecipientEmail != "carol@example.com" || rows[1].TotalCount != 2 {
		t.Fatalf("unexpected stats rows: %#v", rows)
	}
}

func TestUpdateAccountAndDeleteCredentials(t *testing.T) {
	resetTables(t)
	ctx := context.Background()
	q := db.New(testDB)

	created, err := q.CreateAccount(ctx, db.CreateAccountParams{
		ID:       "acc_1",
		OrgName:  "Initial",
		Status:   types.AccountStatusUnverified,
		Tags:     types.Tags{"starter"},
		Metadata: types.StringMap{"legacy": "old", "keep": "yes"},
		Seats:    1,
	})
	if err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	if _, err := testDB.ExecContext(ctx, `UPDATE accounts SET verified_at = now() WHERE id = 'acc_1'`); err != nil {
		t.Fatalf("set verified_at: %v", err)
	}

	t.Run("dynamic update(*) merges fixed update_time with Set/Clear/Add/RemoveKey", func(t *testing.T) {
		f := db.UpdateAccountFields
		acc, err := q.UpdateAccount(ctx, db.UpdateAccountParams{
			Filter: f.ID.Eq("acc_1"),
			Set: []db.UpdateAccountSet{
				f.OrgName.Set("Ignored"),
				f.OrgName.Set("Acme"), // last-write-wins
				f.Status.Set(types.AccountStatusVerified),
				f.Seats.Add(5),
				f.VerifiedAt.Clear(),
				f.Metadata.RemoveKey("legacy"),
			},
		})
		if err != nil {
			t.Fatalf("UpdateAccount: %v", err)
		}
		if acc.OrgName != "Acme" || acc.Status != types.AccountStatusVerified || acc.Seats != 6 || acc.VerifiedAt != nil {
			t.Fatalf("unexpected returned account: %#v", acc)
		}
		if acc.Metadata["keep"] != "yes" || acc.Metadata["legacy"] != "" {
			t.Fatalf("unexpected metadata after RemoveKey: %#v", acc.Metadata)
		}
		if !acc.UpdateTime.After(created.UpdateTime) {
			t.Fatalf("expected fixed clock_timestamp() to advance update_time: before=%v after=%v", created.UpdateTime, acc.UpdateTime)
		}

		// Confirm persistence via standard sqlc GetAccountByID.
		got, err := q.GetAccountByID(ctx, "acc_1")
		if err != nil {
			t.Fatalf("GetAccountByID: %v", err)
		}
		if got.OrgName != "Acme" || got.Seats != 6 || got.VerifiedAt != nil {
			t.Fatalf("persisted account mismatch: %#v", got)
		}
	})

	t.Run("empty dynamic update returns sqlcx.ErrEmptyUpdate", func(t *testing.T) {
		f := db.UpdateAccountFields
		_, err := q.UpdateAccount(ctx, db.UpdateAccountParams{
			Filter: f.ID.Eq("acc_1"),
		})
		if !errors.Is(err, sqlcx.ErrEmptyUpdate) {
			t.Fatalf("got err %v, want sqlcx.ErrEmptyUpdate", err)
		}
	})

	t.Run("dynamic delete fails closed on zero-value filter", func(t *testing.T) {
		if _, err := testDB.ExecContext(ctx,
			`INSERT INTO credentials (id, account_id, recipient_email, recipient_name) VALUES ('crd_keep', 'acc_1', 'keep@example.com', 'Keep')`,
		); err != nil {
			t.Fatalf("seed credential: %v", err)
		}

		n, err := q.DeleteCredentials(ctx, db.DeleteCredentialsParams{})
		if err != nil {
			t.Fatalf("DeleteCredentials: %v", err)
		}
		if n != 0 {
			t.Fatalf("expected 0 rows deleted on empty filter (WHERE FALSE), got %d", n)
		}
	})
}

// searchPrefix demonstrates writing a small cross-query generic helper over
// sqlcx.Filter[S] using structural column interfaces without naming unexported scopes.
func searchPrefix[S any](prefix string, cols ...interface {
	HasPrefix(string) sqlcx.Filter[S]
}) sqlcx.Filter[S] {
	preds := make([]sqlcx.Filter[S], 0, len(cols))
	for _, col := range cols {
		preds = append(preds, col.HasPrefix(prefix))
	}
	return sqlcx.Or(preds...)
}

func TestReusableGenericFilterHelper(t *testing.T) {
	resetTables(t)
	ctx := context.Background()
	q := db.New(testDB)

	if _, err := q.CreateAccount(ctx, db.CreateAccountParams{
		ID: "acc_1", OrgName: "Acme", Status: types.AccountStatusVerified,
		Tags: types.Tags{}, Metadata: types.StringMap{}, Seats: 1,
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}
	for _, c := range []struct {
		id, email, name string
		pub             bool
	}{
		{"c1", "test_user@example.com", "Alice", false}, // deleted (email prefix)
		{"c2", "bob@example.com", "test_Bob", false},    // deleted (name prefix)
		{"c3", "test_pub@example.com", "Carol", true},   // kept (published = true)
		{"c4", "testX@example.com", "Dave", false},      // kept (_ is escaped!)
	} {
		if _, err := testDB.ExecContext(ctx,
			`INSERT INTO credentials (id, account_id, recipient_email, recipient_name, published) VALUES ($1, 'acc_1', $2, $3, $4)`,
			c.id, c.email, c.name, c.pub,
		); err != nil {
			t.Fatalf("seed credential %s: %v", c.id, err)
		}
	}

	f := db.DeleteCredentialsFields
	n, err := q.DeleteCredentials(ctx, db.DeleteCredentialsParams{
		Filter: f.And(
			f.Published.Eq(false),
			searchPrefix("test_", f.RecipientEmail, f.RecipientName),
		),
	})
	if err != nil {
		t.Fatalf("DeleteCredentials: %v", err)
	}
	if n != 2 {
		t.Fatalf("got rowsAffected=%d, want 2", n)
	}

	var remaining int
	if err := testDB.QueryRowContext(ctx, `SELECT count(*) FROM credentials`).Scan(&remaining); err != nil {
		t.Fatalf("count remaining: %v", err)
	}
	if remaining != 2 {
		t.Fatalf("expected 2 remaining credentials, got %d", remaining)
	}
}

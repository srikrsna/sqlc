package e2e_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

var (
	pgHost    string
	pgPort    string
	sqlcBin   string
	pluginBin string
	repoRoot  string
	dbSeq     atomic.Int64
)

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

	var err error
	repoRoot, err = filepath.Abs("../..")
	if err != nil {
		fmt.Fprintf(os.Stderr, "resolve repoRoot: %v\n", err)
		os.Exit(1)
	}

	binDir, err := os.MkdirTemp("", "sqlc-dyn-e2e-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mkdtemp: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(binDir)

	// Build sqlc-gen-dyn once for all E2E cases.
	pluginBin = filepath.Join(binDir, "sqlc-gen-dyn")
	buildPlugin := exec.Command("go", "build", "-o", pluginBin, "github.com/srikrsna/sqlc/cmd/sqlc-gen-dyn")
	if out, err := buildPlugin.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build sqlc-gen-dyn: %v\n%s\n", err, out)
		os.Exit(1)
	}

	// Build sqlc once from go.mod tool dependency so tests never depend on PATH.
	sqlcBin = filepath.Join(binDir, "sqlc")
	buildSQLC := exec.Command("go", "build", "-o", sqlcBin, "github.com/sqlc-dev/sqlc/cmd/sqlc")
	if out, err := buildSQLC.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build sqlc: %v\n%s\n", err, out)
		os.Exit(1)
	}

	// Boot one shared PostgreSQL 16 container for all E2E suites.
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_USER":     "test",
				"POSTGRES_PASSWORD": "test",
				"POSTGRES_DB":       "postgres",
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
		_ = container.Terminate(context.Background())
		os.Exit(code)
	}()

	pgHost, err = container.Host(ctx)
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
	pgPort = port.Port()

	code = m.Run()
}

// createTestDatabase creates an isolated PostgreSQL database inside the shared
// testcontainer, applies schemaSQL, and returns its connection DSN.
func createTestDatabase(t *testing.T, prefix, schemaSQL string) string {
	t.Helper()
	ctx := context.Background()

	adminDSN := fmt.Sprintf("postgres://test:test@%s:%s/postgres?sslmode=disable", pgHost, pgPort)
	adminConn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin postgres: %v", err)
	}
	defer adminConn.Close(ctx)

	dbName := fmt.Sprintf("%s_%d", prefix, dbSeq.Add(1))
	if _, err := adminConn.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatalf("CREATE DATABASE %s: %v", dbName, err)
	}

	dsn := fmt.Sprintf("postgres://test:test@%s:%s/%s?sslmode=disable", pgHost, pgPort, dbName)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect database %s: %v", dbName, err)
	}
	defer conn.Close(ctx)

	if _, err := conn.Exec(ctx, schemaSQL); err != nil {
		t.Fatalf("apply schema to %s: %v", dbName, err)
	}
	return dsn
}

// runGeneratedPackageTests tidies and executes `go test -v ./...` in projDir
// with TEST_PG_DSN set and GOWORK=off so the temp module compiles cleanly in isolation.
func runGeneratedPackageTests(t *testing.T, projDir, dsn string) {
	t.Helper()
	env := append(os.Environ(), "GOWORK=off", "TEST_PG_DSN="+dsn)

	tidyCmd := exec.Command("go", "mod", "tidy")
	tidyCmd.Dir = projDir
	tidyCmd.Env = env
	if out, err := tidyCmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy failed: %v\n%s", err, out)
	}

	testCmd := exec.Command("go", "test", "-v", "./...")
	testCmd.Dir = projDir
	testCmd.Env = env
	if out, err := testCmd.CombinedOutput(); err != nil {
		genSrc, _ := os.ReadFile(filepath.Join(projDir, "db", "queries_dyn.sql.go"))
		t.Fatalf("go test on generated package failed: %v\n%s\n--- queries_dyn.sql.go ---\n%s", err, out, genSrc)
	}
}

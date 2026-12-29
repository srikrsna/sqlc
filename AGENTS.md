# Repository Guidelines

## Project Overview

`github.com/srikrsna/sqlc` is a standalone Go process plugin (`sqlc-gen-dyn`) for `sqlc` targeting PostgreSQL. It runs alongside `sqlc`'s built-in Go code generator and emits query-scoped, compile-time-typed dynamic SQL builders (`SELECT` projection, `WHERE`/`HAVING`/`JOIN` filter predicates, `ORDER BY`, and `UPDATE SET`) that reuse the exact `Queries`, `DBTX`, and model structs emitted by `sqlc`.

Static queries without `-- dynamic: ...` directives or filter-prefixed parameters are ignored, producing zero extra output.

## Architecture & Data Flow

The plugin is a single-process, sequential protobuf stdin/stdout pipeline (`cmd/sqlc-gen-dyn/main.go` → `codegen.Run(dyn.Generate)`):

```
sqlc generate (protobuf GenerateRequest on stdin)
  └─ dyn.Generate (dyn/codegen.go)
       1. ParseOptions (dyn/options.go)         — merge GlobalOptions + PluginOptions JSON
       2. BuildCatalogIndex (dyn/types.go)      — index non-system schemas, enums, sqlc-compatible Go models
       3. AnalyzeQuery (dyn/analyzer.go)        — per query:
            a. ParseDirectives (dyn/directives.go) — parse `-- dynamic: ...` comments
            b. Fast-skip queries with no directives and no filter-prefix params
            c. pg_query.Parse + pg_query.Scan      — walk AST (CTEs, JOINs, subqueries, HAVING, UPDATE/DELETE/INSERT)
            d. Resolve in-scope tables/columns, return type, clause byte spans, and renumbered static params
            e. Split SQL into ordered []SQLSegment (SegText, SegSelect, SegSet, SegFilter, SegOrder)
       4. Code generation (dyn/codegen.go)
            a. Emit <stem><output_files_suffix>.sql.go per source .sql file importing root package `github.com/srikrsna/sqlc`
            b. Prune unused imports via go/parser AST inspection and format via go/format.Source
  └─ protobuf GenerateResponse on stdout
```

### Query Annotation & SQL Contract

- **Directives** (`dyn/directives.go`): `-- dynamic: select, order, update, update(*), filter_prefix=<prefix>` (comma-separated, case-insensitive).
- **Dynamic filters**: Boolean-position named parameters matching `FilterPrefix` (default `__`, e.g., `WHERE sqlc.arg('__filter')` or `CAST($1 AS bool)`). Empty/nil filters fail closed to `FALSE`.
- **Dynamic updates**: `-- dynamic: update` marks self-assignments (`col = col`) as dynamically editable while preserving fixed assignments; `-- dynamic: update(*)` exposes all table columns. Duplicate sets use last-write-wins (overriding fixed assignments on the same column); empty sets return `ErrEmptyUpdate`.
- **Zero-parse runtime assembly**: SQL is pre-segmented at codegen time; generated builders concatenate segments and emit sequential `$N` placeholders with `LIKE`/`ILIKE` metacharacter escaping (`dynEscapeLike`).

## Key Directories

- `sqlcx.go` / `sqlcx_test.go` — Zero-dependency user-facing root package (`package sqlcx`, imported as `github.com/srikrsna/sqlc`) exporting only application-facing types (`ErrEmptyUpdate`, `Filter[S]`, `Order[S]`, `OrderDir`, `Set[S]`, `Column[S]`, `TypedSelect[T]`, `TupleValue[S]`, `PageToken[S]`) and top-level combinators (`And`/`Or`/`Not`/`True`/`False`/`TupleGt`/`TupleGte`/`TupleLt`/`TupleLte`/`Paginate`).
- `runtime/` — Generated-code-only subpackage (`package runtime`, imported as `github.com/srikrsna/sqlc/runtime`) owning `Combinators[S]`, operator handle structs (`*Ops`, `PageOps`, `NullPageOps`, `SelectCol`), `New*` constructors, `Args`, `FixedSet`, `ColID`, `BuildWhere`, and `AssembleSelect`/`Set`/`Order`.
- `cmd/sqlc-gen-dyn/` — Thin plugin binary entrypoint (`main.go`) invoking `plugin-sdk-go/codegen.Run(dyn.Generate)`.
- `dyn/` — Core codegen library package implementing directive parsing, option loading, catalog/type resolution, PostgreSQL AST analysis, Go code generation, and all tests (`package dyn_test`).
- `.bin/` *(gitignored via `.git/info/exclude`)* — Local build output target for the plugin binary.

## Development Commands

There is no `Makefile`, `scripts/`, or CI workflow; use standard Go commands directly:

```bash
# Build plugin binary
go build -o .bin/sqlc-gen-dyn ./cmd/sqlc-gen-dyn

# Run all tests (in-process + end-to-end sqlc generate)
go test ./...

# Race detector and coverage
go test -race ./...
go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out

# Format and static analysis
gofmt -w .
go vet ./...
```

Using the plugin in a consumer's `sqlc.yaml`:

```yaml
plugins:
  - name: dyn
    process:
      cmd: /path/to/sqlc-gen-dyn
sql:
  - engine: postgresql
    schema: schema.sql
    queries: internal/sqlc/queries
    gen:
      go:
        package: sqlc
        out: internal/gen/sqlc
        sql_package: database/sql # or pgx/v5
  - engine: postgresql
    schema: schema.sql
    queries: internal/sqlc/dynqueries
    codegen:
      - out: internal/gen/sqlc
        plugin: dyn
        options:
          package: sqlc
          sql_package: database/sql # or pgx/v5
```

## Code Conventions & Common Patterns

- **Mirror `sqlc` Go conventions exactly**: `Options` JSON tags (`dyn/options.go`), `StructName`, `singularize`, `MatchModelStruct`, and `ResolveColumnType` (`dyn/types.go`) must stay aligned with `sqlc`'s built-in Go plugin (`emit_exact_table_names`, `emit_pointers_for_null_types`, `emit_methods_with_db_argument`, `emit_params_struct_pointers`, `emit_result_struct_pointers`, `emit_empty_slices`, `overrides`, `rename`, `initialisms`) so generated `*_dyn.sql.go` files compile cleanly alongside `sqlc`'s `db.go`, `models.go`, and `*.sql.go`.
- **Deterministic output & sequential state**: Keep generation strictly single-threaded with no goroutines or global mutable state. Sort map keys (`sort.Slice`, `sort.Strings`) before emitting code so output is byte-for-byte deterministic.
- **Protobuf nil-safety**: Always read `plugin.*` fields through generated getters (`GetName()`, `GetText()`, `GetColumns()`, etc.) and use `sdk.SameTableName` / `sdk.DataType` from `plugin-sdk-go/sdk`.
- **Driver branching**: Gate driver differences (`database/sql` vs `pgx/v5`) via `opts.isPGX()` — covering method names (`QueryContext` vs `Query`), nullable types (`sql.Null*` vs `pgtype.*` vs pointers), `pq.Array` wrapping (stdlib only), and `:execresult` return types (`sql.Result` vs `pgconn.CommandTag`).
- **Parameter collision avoidance**: `assignParamsStructFieldNames` in `dyn/analyzer.go` resolves collision-free dynamic param field names (`Select`, `OrderBy`, `Set`, filter slots) once during analysis, prefixing with `Dyn` whenever a prior field already claims that Go identifier.
- **Error handling**: Return contextual errors formatted as `fmt.Errorf("query %q: ...", queryName, ...)` with `%w` wrapping; avoid panics in library paths.
- **Formatting & imports**: Assemble generated Go in `bytes.Buffer`, prune unused imports (`importUsedInBody`), and always pass output through `go/format.Source`.
- **Dependency injection**: `dyn.Generate` takes `(ctx context.Context, req *plugin.GenerateRequest)` with no external service dependencies; generated methods attach to `(q *Queries)` (or accept `db DBTX` when `emit_methods_with_db_argument` is set).

## Important Files

- `go.mod` — Single root module `github.com/srikrsna/sqlc` (`go 1.27.3`); direct deps: `pg_query_go/v6`, `plugin-sdk-go`, `jinzhu/inflection`.
- `cmd/sqlc-gen-dyn/main.go` — Process plugin entrypoint.
- `dyn/directives.go` — `-- dynamic: ...` comment parser (`Directives`, `ParseDirectives`).
- `dyn/options.go` — Plugin/global JSON options, `GoTypeSpec` custom unmarshaler, defaults (`filter_prefix="__"`, `output_files_suffix="_dyn"`, `sql_package="database/sql"`).
- `dyn/types.go` — `CatalogIndex`, `BuildCatalogIndex`, `ResolveColumnType`, `MatchModelStruct`, naming/inflection helpers.
- `dyn/analyzer.go` — `AnalyzedQuery` IR, `AnalyzeQuery`, `astWalker`, clause span extraction, SQL segmentation, and static parameter renumbering.
- `sqlcx.go` — User-facing API facade (`package sqlcx`) aliasing core query-scoped types and combinators from `runtime/`.
- `runtime/runtime.go` — Stdlib-only runtime library (`package runtime`) imported by generated `*_dyn.sql.go` files (`Combinators`, operator handles, `New*` constructors, `Args`, `BuildWhere`, `AssembleSelect`/`Set`/`Order`).
- `dyn/codegen.go` — `Generate` and per-file `*_dyn.sql.go` emitter (phantom scope tags, type aliases, custom `<QueryName>Row` structs, typed field namespaces, builders, row scanners, generic `*Col[T]` helpers).
- `dyn/dyn_test.go` — Unit tests for directives/options/types/errors plus `TestEndToEndSqlcGenerate` (full `sqlc generate` + `go test` for `database/sql` and `pgx/v5`).
- `dyn/codegen_test.go` — In-process `TestInProcessGenerateComprehensive` covering complex SQL constructs across 4 option/driver matrices.

## Runtime & Tooling Preferences

- **Go `1.27.3+`** required by `go.mod`; standard `go` toolchain only (no `go.work`, no `buf`/`protoc`, no `golangci-lint`).
- **CGO is mandatory (`CGO_ENABLED=1`)**: `github.com/pganalyze/pg_query_go/v6` links `libpg_query` via CGO, so a C compiler toolchain is required to build and test.
- **Native process plugin**: Executed by `sqlc` via stdin/stdout protobuf (`plugin-sdk-go`), not WASM.
- **PostgreSQL only**: No MySQL or SQLite parser support.

## Testing & QA

- **Framework**: Go standard library `testing` only in external test package `package dyn_test` (no third-party assertion/mock libraries, no golden files or `-update` flags, no build tags, no live PostgreSQL server needed).
- **Two test tiers**:
  1. **In-process unit & codegen tests** (`dyn/dyn_test.go`, `dyn/codegen_test.go`): construct `*plugin.GenerateRequest` fixtures in memory and assert generated Go output, option matrices (`stdlib_default`, `stdlib_all_flags`, `pgx_v5_pointers`), and analyzer error handling.
  2. **End-to-end plugin test** (`TestEndToEndSqlcGenerate` in `dyn/dyn_test.go`): compiles `./cmd/sqlc-gen-dyn` into `t.TempDir()`, invokes the `sqlc` binary (`PATH` or `~/go/bin/sqlc`; skips if missing), generates a temp Go module for both `database/sql` and `pgx/v5`, runs `go mod tidy`, and executes `go test -v ./...` on the generated package to verify compilation, type inference, SQL assembly, and parameter numbering.
- **Targeted test commands**:
  ```bash
  # Fast unit + in-process codegen tests (no external sqlc binary or network needed)
  go test -v ./dyn -run 'Test(ParseDirectives|ParseOptions|TypeResolutionAndModelMatching|AnalyzerErrorCases|GenerateSkipsStaticQueries|JSONRoundTripOptions|InProcessGenerateComprehensive)'

  # End-to-end sqlc integration test (both drivers or single driver)
  go test -v ./dyn -run TestEndToEndSqlcGenerate
  go test -v ./dyn -run TestEndToEndSqlcGenerate/pgx_v5
  ```
- **E2E cache caveat**: `TestEndToEndSqlcGenerate` runs `go mod tidy` in a temp module pinned to `github.com/jackc/pgx/v5`, `github.com/lib/pq`, and `github.com/sqlc-dev/pqtype`; if not cached locally, it requires `GOPROXY`/network access.
- **Coverage expectation**: Maintain high unit + E2E coverage across `dyn/` (`go test -cover ./...`) and verify both `database/sql` and `pgx/v5` codegen paths whenever modifying `dyn/types.go`, `dyn/analyzer.go`, or `dyn/codegen.go`.

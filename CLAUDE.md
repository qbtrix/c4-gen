# c4-gen

C4 architecture diagram generator. Single-file Go CLI, no frameworks.

## Structure

- `c4.go` — All logic in one file (scan, refine, views, link, show, stats, clear)
- `c4_test.go` — Comprehensive tests
- `go.mod` — Module: `github.com/pocketpaw/c4-gen`, Go 1.25.0

## Commands

```bash
go build -o c4 .
go test -v ./...

# Usage
c4 scan <path> --scope <name>           # Heuristic AST scan
c4 scan <path> --scope <name> --force   # Force scan even when authored:true
c4 refine --scope <name>                # LLM refinement (needs ANTHROPIC_API_KEY)
c4 views --scope <name>                 # Generate view files
c4 link --scope <name>                  # Link to KB wiki articles
c4 show --scope <name>                  # Print model
c4 stats --scope <name>                 # Model statistics
c4 clear --scope <name>                 # Delete C4 data
```

## Authored model guard

Set `"authored": true` in a model.json to opt out of scan overwrites.
`c4 scan` detects this field and exits 0 without touching the file.
`--force` bypasses the guard. The freshly scanned model does not carry
the `authored` flag — re-set it manually if needed.

## Patterns

- Single-file CLI, same as kb-go
- Manual CLI arg parsing (no cobra/urfave)
- Direct HTTP to Anthropic API (no SDK)
- Storage: `~/.knowledge-base/{scope}/c4/`
- Content hash caching (SHA256) for incremental rebuilds
- AST parsing: Go via go/ast, Python via regex, TS/JS via regex
- `--json` flag for machine-readable output on all commands

## Testing

Tests cover: scanning, model assembly, view generation, KB linking, caching, serialization, CLI parsing, Docker detection, framework detection.

```bash
go test -v ./...
```

No external test dependencies. Tests create temp directories with mock project structures.

## Relationship to kb-go

Shares the `~/.knowledge-base/{scope}/` directory. kb-go writes to `wiki/`, c4-gen writes to `c4/`. The `link` command cross-references between them.

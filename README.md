# c4-gen

Single-binary CLI that generates C4 architecture diagrams from source code. Hybrid approach: a heuristic AST scan builds a draft model, then an optional LLM pass refines it. Output renders as JSON or native Mermaid.

Designed to pair with [kb-go](https://github.com/qbtrix/kb-go) — both tools share a knowledge directory at `~/.knowledge-base/{scope}/`, and `c4 link` cross-references model elements against kb-go's compiled wiki articles. Using kb-go is optional; c4-gen works standalone.

## Install

```bash
go build -o c4 .
```

Go 1.25+. No external dependencies — stdlib only.

## Quick Start

```bash
# Scan your project
c4 scan ./src/myapp --scope myapp

# Refine with an LLM (API-key mode)
export ANTHROPIC_API_KEY=sk-...
c4 refine --scope myapp

# Generate per-level views as Mermaid (or JSON)
c4 views --scope myapp --format mermaid

# See what was generated
c4 show --scope myapp
c4 stats --scope myapp
```

## Commands

| Command | What it does |
|---------|-------------|
| `c4 scan <path>` | Parse source code heuristically into a draft C4 model |
| `c4 refine` | LLM pass: Claude improves names, descriptions, adds people |
| `c4 refine --prepare` | Agent-mode: emit refinement prompts as JSON (no API key needed) |
| `c4 refine --accept` | Agent-mode companion: read refined model from stdin |
| `c4 views` | Generate per-level view files (context, container, component) |
| `c4 link` | Match model elements to [kb-go](https://github.com/qbtrix/kb-go) wiki articles |
| `c4 show` | Print the current C4 model |
| `c4 stats` | Show model statistics |
| `c4 clear` | Delete generated C4 data for a scope |

## Flags

| Flag | Description | Default |
|------|-------------|---------|
| `--scope NAME` | Knowledge scope (directory under `~/.knowledge-base/`, shared with [kb-go](https://github.com/qbtrix/kb-go)) | directory name |
| `--format json\|mermaid` | Output format for `views` | `json` |
| `--json` | Machine-readable JSON for other commands | off |
| `--model MODEL` | LLM model for refinement | `claude-haiku-4-5-20251001` |
| `--force` | Bypass refine cache; override authored model guard on `scan` | off |
| `--max-concurrent N` | Parallel API calls during refinement | 5 |

## Two ways to refine

**API-key mode** (fastest, costs a few cents per scope):

```bash
export ANTHROPIC_API_KEY=sk-...
c4 refine --scope myapp
```

**Agent-mode** (no API key — your LLM agent does the work):

```bash
# Emit refinement prompts
c4 refine --scope myapp --prepare > /tmp/prompts.json

# ... agent or human compiles prompts into a refined model JSON ...

# Feed the result back
c4 refine --scope myapp --accept < /tmp/refined.json
```

Agent-mode is how the tool integrates cleanly with Claude Code, Cursor, or any other coding agent that can run CLIs.

## What gets detected

The heuristic scanner infers C4 elements from code structure:

| Code signal | C4 element |
|------------|-----------|
| `go.mod`, `package.json`, `pyproject.toml` | Container boundary |
| `__init__.py` packages, sub-directories | Components |
| Import statements between modules | Relationships |
| `sqlalchemy`, `mongo`, `redis`, `pg` | Container tagged `database` |
| `fastapi`, `express`, `gin`, `flask` | Container tagged `web` |
| `celery`, `rabbitmq`, `kafka`, `nats` | Container tagged `queue` |
| `Dockerfile`, `docker-compose.yml` | Container boundaries |
| `anthropic`, `stripe`, `telegram` | External systems |

## Hand-authored models

If you maintain a model.json by hand rather than generating it from source code, set `"authored": true` in the top-level object:

```json
{
  "version": "1.0",
  "scope": "myapp",
  "authored": true,
  "model": { ... }
}
```

`c4 scan` checks for this flag before doing anything. When `authored:true` is present it prints a message to stderr and exits 0 — downstream steps (`views`, `link`) still run on the existing model. Pass `--force` to override the guard and let scan overwrite the file. The freshly scanned model will not carry the `authored` flag, so subsequent runs will scan normally unless you set it again.

## Storage

All data lives under `~/.knowledge-base/{scope}/c4/`:

```
~/.knowledge-base/{scope}/
├── wiki/           <- kb-go's compiled articles (optional; c4 link reads here)
├── c4/             <- c4-gen writes here
│   ├── model.json  <- Master model (all elements + relationships)
│   ├── views/
│   │   ├── system-context.json (or .md with --format=mermaid)
│   │   ├── containers.json     (or .md with --format=mermaid)
│   │   └── components/
│   │       └── {container-id}.json (or .md)
│   └── cache/      <- Content hash cache for incremental rebuilds
```

If [kb-go](https://github.com/qbtrix/kb-go) isn't installed, `c4 link` is a no-op — everything else works normally.

## Workflow

1. **Scan** — parse source code, detect container boundaries, extract imports, build draft model
2. **Refine** — Claude (or your agent) polishes names, writes descriptions, identifies people actors
3. **Views** — slice the master model into per-level view files as JSON or Mermaid
4. **Link** — cross-reference elements with [kb-go](https://github.com/qbtrix/kb-go) wiki articles (optional)

Steps 2–4 are optional. The scan alone produces a usable model.

## Environment

| Variable | Required for | Description |
|----------|-------------|-------------|
| `ANTHROPIC_API_KEY` | `refine` (API-key mode only) | Anthropic API key |

## Supported languages

- Go — stdlib `go/ast` parser
- Python — regex-based
- TypeScript / JavaScript — regex-based

## Testing

```bash
go test -v ./...
```

## Related

- [kb-go](https://github.com/qbtrix/kb-go) — LLM-compiled knowledge base that shares the `~/.knowledge-base/{scope}/` directory. `c4 link` reads kb-go's wiki articles to cross-reference C4 elements with narrative docs.
- [C4 model](https://c4model.com/) — architecture notation this tool emits.
- [Mermaid](https://mermaid.js.org/syntax/flowchart.html) — diagram syntax for the `--format=mermaid` output.

## License

See [LICENSE](./LICENSE).

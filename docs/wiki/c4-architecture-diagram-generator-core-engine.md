---
{
  "title": "C4 Architecture Diagram Generator — Core Engine",
  "summary": "Single-file Go tool that converts a source code repository into a C4 model (people, systems, containers, components) using heuristic AST scanning and optional LLM refinement. Produces level-specific views in both JSON and Mermaid formats, stored under ~/.knowledge-base/{scope}/c4/.",
  "concepts": [
    "C4 model",
    "heuristic AST scan",
    "LLM refinement",
    "Mermaid diagram",
    "goroutine worker pool",
    "content hash caching",
    "relationship lifting",
    "ID deduplication",
    "agent mode prepare/accept",
    "Structurizr-compatible JSON",
    "kb_article linking",
    "incremental rebuild",
    "async relationship detection",
    "framework pattern detection",
    "scope-based storage"
  ],
  "categories": [
    "architecture",
    "cli",
    "diagrams",
    "knowledge-base"
  ],
  "source_docs": [
    "e681cdfeec020a64"
  ],
  "backlinks": null,
  "word_count": 873,
  "compiled_at": "2026-04-23T17:27:59Z",
  "compiled_with": "agent",
  "version": 1,
  "audience": "human",
  "depth": "deep",
  "target_words": 500
}
---

## Purpose

This is the main engine for `c4-gen`, a self-contained CLI that generates [C4 model](https://c4model.com/) architecture diagrams directly from source code. It avoids requiring any external dependencies by using only Go's standard library, which matters because it must run inside CI pipelines and constrained environments without a build step.

The design is intentionally two-phase: first a fast heuristic scan identifies containers and components from directory structure and import patterns, then an optional LLM call (via the Anthropic API) enriches names and descriptions. This lets teams get a baseline diagram immediately, then refine it incrementally.

## Commands

| Command | What it does |
|---|---|
| `scan` | Walk the source tree, parse files, assemble and save a `model.json` |
| `refine` | Call the LLM to improve names and descriptions in the saved model |
| `views` | Slice the master model into level-specific view files (context, container, component) |
| `link` | Match model elements to wiki KB articles and set `kb_article` fields |
| `show` | Print the saved model as JSON |
| `stats` | Print element counts |
| `clear` | Delete all stored C4 data for a scope |

## Data Flow

```
source tree
  → heuristicScan (AST + regex)
  → assembleModel (dedup, ID collision fix, async tagging)
  → saveModel → ~/.knowledge-base/{scope}/c4/model.json
  → refineLLM / refineModelParallel (goroutine pool, content-hash cache)
  → generateViews → views/{context,container}.json + components/{id}.json
                 → views/{context,container}.md (Mermaid format)
  → linkKBArticles → kb_article fields written back into model
```

## Storage Layout

All data lives under `~/.knowledge-base/{scope}/`:

- `c4/model.json` — master C4 model
- `c4/views/` — context and container view files
- `c4/views/components/` — one view file per container
- `c4/cache/hashes.json` — per-file SHA-256 hashes for incremental scan rebuilds
- `c4/cache/refine-cache.json` — per-container refinement results keyed by structural content hash
- `wiki/` — KB articles used by `link`

## Key Patterns

### Heuristic Scanning

`heuristicScan` walks the directory tree and classifies directories as container roots (presence of `pyproject.toml`, `go.mod`, `package.json`, `Dockerfile`) or Python packages (`__init__.py`). It calls per-language parsers — Go uses `go/ast` (the stdlib AST), Python and TypeScript/JS use regex. This tiered approach handles the reality that most real projects mix languages.

`detectTags` and `detectExternalSystems` scan import lists against hardcoded pattern tables (`frameworkPatterns`, `externalServicePatterns`, `asyncPatterns`) to tag containers automatically. For example, a container importing `celery` gets tagged `queue` and any relationships from it get `style: async`.

### ID Deduplication

When a container's auto-generated ID collides with its parent system's ID (e.g., a mono-repo where the app and the system share a name), `assembleModel` appends `-core` or `-module` to resolve the collision. A final dedup pass removes any still-duplicated IDs. This prevents broken Mermaid output and JSON view lookups that would silently return wrong elements.

### Relationship Lifting

`generateViews` lifts lower-level relationships upward so higher-level views remain meaningful. Component-to-external relationships are promoted to the system context view; component-to-component relationships across containers are promoted to the container view. A dedup pass removes repeated lifted edges, and self-referential edges (source == target after promotion) are filtered out — both would produce confusing or invalid diagram output.

### Parallel LLM Refinement

`refineModelParallel` uses a goroutine worker pool (default 5 concurrent, configurable via `--max-concurrent`) to call the Anthropic API for each container in parallel. Results are cached in `refine-cache.json` keyed by a structural content hash of the container (components sorted by ID, excluding name/description). If the hash matches, the cached refinement is reused, so unchanged containers are never re-sent to the API. The `--force` flag bypasses the cache.

The content hash deliberately excludes `name` and `description` fields because those are exactly what refinement changes — hashing them would always produce a cache miss after the first refinement.

### Agent Mode

`--prepare` mode emits all refinement prompts as a JSON document without making any API calls, enabling external agents or batch systems to handle the LLM calls independently. `--accept` reads the compiled refinements from stdin and merges them back into the model and cache. The `buildRefinePrompt` function is extracted as a pure helper used by both live and agent-mode paths, ensuring identical prompts regardless of execution mode.

### Mermaid Output

The `--format=mermaid` flag on `views` produces Markdown files with `graph TB` blocks. Node shapes encode C4 level: rectangles for system context, rounded rectangles for containers, circles for components. Node IDs are sanitized (hyphens, dots, spaces → underscores), and ID collisions are resolved with a 6-character SHA-256 suffix with a stderr warning. Label strings containing double quotes are escaped to `&quot;` to prevent Mermaid parse errors.

### KB Linking

`linkKBArticles` reads wiki articles from `~/.knowledge-base/{scope}/wiki/`, scores each model element against each article using a simple keyword overlap on IDs, names, descriptions, and concepts, and writes back the best-matching article ID into the element's `kb_article` field. This cross-links the architecture diagram with the knowledge base articles compiled by `kb-go`.

## Known Gaps

- The Python and TypeScript parsers are regex-based, not AST-based. Complex decorator patterns, dynamic imports, and multiline expressions may not be captured correctly.
- `refinePeopleAndExternals` batches all people and external systems into a single LLM call with no caching, unlike containers which have per-entry cache entries.
- `matchScore` for KB linking uses a simple substring check — no TF-IDF, no embedding similarity. False matches are possible for elements with generic names.
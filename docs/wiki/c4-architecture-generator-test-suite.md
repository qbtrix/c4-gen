---
{
  "title": "C4 Architecture Generator — Test Suite",
  "summary": "Comprehensive test suite for the c4-gen tool covering heuristic scanning, model assembly, view generation, LLM refinement caching, agent-mode prepare/accept, Mermaid rendering, and KB article linking. Tests are organized around the full pipeline — from raw source directories through to saved view files — using temporary directories and mock fixtures.",
  "concepts": [
    "test fixtures",
    "temporary directory isolation",
    "heuristic scan testing",
    "incremental rebuild cache",
    "ID collision resolution",
    "relationship lifting",
    "async relationship tagging",
    "parallel LLM refinement",
    "refine cache hit/miss",
    "agent mode prepare/accept",
    "Mermaid ID sanitization",
    "label escaping",
    "full pipeline test",
    "Docker Compose detection",
    "Go AST parsing"
  ],
  "categories": [
    "testing",
    "architecture",
    "diagrams",
    "cli",
    "test"
  ],
  "source_docs": [
    "4bec175c8b1cc8f6"
  ],
  "backlinks": null,
  "word_count": 883,
  "compiled_at": "2026-04-23T17:27:59Z",
  "compiled_with": "agent",
  "version": 1,
  "audience": "human",
  "depth": "deep",
  "target_words": 500
}
---

## Purpose

This test file validates every major subsystem of the C4 generator. Because `c4-gen` is a single-file tool with no external test fixtures checked in, the test suite itself synthesizes minimal source trees at runtime using `t.TempDir()`. This approach means tests are self-contained and run without any repository-level setup, which is critical for CI and for agents running the tool against arbitrary codebases.

The tests document exactly what behaviors the engine is expected to guarantee — particularly around edge cases in ID handling, relationship deduplication, and Mermaid syntax correctness — making the file a reliable specification for future contributors.

## Test Setup Helpers

Three helpers build realistic temporary source trees:

- **`setupTestDir`** — creates a Python project with `pyproject.toml`, `__init__.py` markers, a FastAPI server, a Celery worker, and a database module. This exercises the full Python parsing and framework-detection path.
- **`setupGoTestDir`** — creates a Go module with `go.mod`, multiple packages, and HTTP handler code. Exercises the `go/ast`-based parser.
- **`setupTSTestDir`** — creates a TypeScript project with `package.json`, Express routes, and a database layer. Exercises the regex TypeScript parser.

**`setupTestScope`** wires a temporary directory as the `~/.knowledge-base` base path by overriding the home directory environment variable during the test, then restores it via cleanup. This isolates each test's file I/O without touching the user's real knowledge base.

## Coverage Areas

### Utility Functions

`TestSlugify`, `TestTitleCase`, `TestContentHash`, `TestDetectLanguage`, `TestTechnologyFromLanguage`, `TestTruncate`, `TestContains`, `TestFlagStr`, `TestFlagBool` — These confirm the small helper functions behave correctly for boundary inputs (empty strings, long strings, missing flags). They exist because these helpers are used throughout the pipeline; a silent off-by-one in `truncate` or a wrong default in `flagStr` would corrupt model output without obvious failure.

### Framework and Import Detection

`TestDetectTags` and `TestDetectExternalSystems` verify that known import strings map to the right tags and external system names. `TestAsyncRelationshipDetection` specifically checks that containers importing `celery` or `kafka` produce relationships tagged `style: async`. Without this, async communication patterns would be invisible in the generated diagrams.

### Docker Discovery

`TestParseDockerCompose` validates that service names and images are extracted correctly from a multi-service compose file. This matters because Docker Compose is a primary signal for identifying containers in real polyglot repositories.

### Heuristic Scanning

`TestHeuristicScanPython`, `TestHeuristicScanGo`, `TestHeuristicScanTypeScript` run the full scanner against each language fixture and assert that containers, components, and imports are identified at the expected counts. `TestIncrementalRebuild` verifies that a second scan of an unchanged directory reuses the hash cache and does not re-parse files, preventing unnecessary work on large codebases.

### Model Assembly and Deduplication

`TestAssembleModel` checks that a scan result produces a correctly structured `C4Model`. `TestIDDeduplication` specifically creates containers and components whose names would generate colliding IDs and asserts that the `-core`/`-module` suffix logic resolves them cleanly. Without this, downstream tools consuming the JSON model would silently merge distinct elements.

### Relationship Lifting and Filtering

`TestRelationshipLifting` verifies that a component-to-external-system relationship appears in the system context view even when it was defined only at the component level. `TestRelationshipLiftingDedup` ensures the same lifted edge is not emitted twice when multiple components point to the same external. `TestSelfReferentialFiltered` confirms that promotion cannot produce an edge from a system to itself.

### Parallel Refinement and Caching

`TestParallelRefineStructure` asserts that `refineModelParallel` with a nil API key returns an error rather than panicking — preventing silent no-ops when credentials are absent. `TestRefineCacheHit` and `TestRefineCacheMiss` validate the content-hash cache logic: identical containers reuse cached results, structurally changed containers trigger a new entry. `TestRefineCacheForce` confirms `--force` bypasses the cache. `TestRefineContentHash` verifies that changing only the name (which refinement itself modifies) does not change the structural hash, preventing refinement loops.

`TestDeepCloneModel` confirms that the JSON round-trip clone produces an independent copy — necessary because `refineModelParallel` clones the model before mutating it in goroutines.

### Agent Mode

`TestRefinePrepareEmitsValidJSON` runs `cmdRefinePrepare` and parses the stdout to confirm it emits a valid `PrepareDocument` with one entry per uncached container. `TestRefinePrepareRespectsCache` verifies that already-cached containers are excluded from the prepare output. `TestRefineAcceptMergesIntoModel` writes a synthetic `AcceptDocument` to stdin and confirms the model and cache are updated correctly. `TestRefinePromptBuilderStability` asserts that `buildRefinePrompt` is deterministic — same inputs always produce the same string — which is required for the prepare/accept contract to be reliable.

### Mermaid Rendering

`TestSanitizeMermaidID` confirms that hyphens, dots, and spaces in IDs become underscores and that valid characters pass through unchanged. `TestSanitizedIDCollisionWarning` asserts that two IDs collapsing to the same sanitized form both receive hash suffixes and that a warning is printed to stderr — preventing silent diagram corruption. `TestEscapeMermaidLabel` and `TestRenderMermaidLabelQuoteEscaping` confirm that element names containing double quotes are rendered as `&quot;` rather than breaking the Mermaid block.

`TestViewsMermaidFormatValidBlock` checks that the generated `.md` file contains a valid `graph TB` block. `TestViewsMermaidFormatComponentCircles` verifies that component-level views use the double-paren `((...))` syntax. `TestViewsJSONFormatUnchanged` confirms that omitting `--format=mermaid` still produces `.json` files, ensuring the flag is additive.

## Known Gaps

- No end-to-end test covers the full `refineLLM` path with a live Anthropic API call. The parallel refinement tests stub out the LLM entirely, so any API response parsing errors would not be caught by this suite.
- `TestFullPipelinePython` and `TestFullPipelineGo` run the scan-to-views pipeline but do not assert on the content of individual view relationships, only element counts.
- The TypeScript parser tests (`TestParseTypeScriptFile`) exercise basic class and function extraction but do not cover JSX or complex decorator patterns.
// c4.go — Single-file C4 architecture diagram generator.
// Hybrid approach: heuristic AST scan + LLM refinement.
// Generates C4 model JSON from source code, with views per level.
//
// Commands: scan, refine, views, link, show, stats, clear
// AST parsing: Go (stdlib go/ast), Python (regex), TypeScript/JS (regex)
// Storage: JSON model + view files in ~/.knowledge-base/{scope}/c4/
// External deps: none (stdlib only)
//
// Changes applied:
// - Fix 1: Relationship lifting in generateViews — lifts container/component
//   relationships to system context view and component relationships to
//   container view, with dedup and self-referential filtering
// - Fix 2: ID deduplication in assembleModel — appends "-core"/"-module"
//   when container/component IDs collide with parent IDs, plus final dedup pass
// - Fix 3: Async relationship detection — detects async patterns from imports
//   and tags relationships as style "async" when appropriate
// - Fix 4: Preserve technology fields in LLM refinement prompt — explicit
//   instructions to never clear auto-detected technology values
// - Fix 5: Parallel container refinement — refines each container via separate
//   goroutines with a worker pool (max 5 concurrent), incremental refine via
//   content hash caching in refine-cache.json, --force and --max-concurrent flags
// - Fix 6: Agent mode for refine — --prepare emits per-container prompts as JSON
//   (no API calls); --accept reads compiled refinements from stdin and merges
//   into model + cache. buildRefinePrompt extracted as pure helper used by both
//   live refine and agent-mode prepare path.
// - Fix 7: Mermaid view format — adds --format=mermaid to 'c4 views'; emits
//   .md files with graph TB blocks. Level-specific shapes: rectangles for
//   system context, rounded rects for containers, circles for components.
//   Node IDs sanitized (hyphens/dots/spaces → underscores); collisions get a
//   6-char sha hash suffix with a stderr warning. Labels resolved from model;
//   label quotes escaped to &quot; so names like `API "v2"` don't break syntax.
// - Fix 8: Authored model guard — C4Model gains an `authored` bool field
//   (omitempty). When model.json carries authored:true, `c4 scan` skips the
//   overwrite and exits 0 so downstream steps (views, link) run on the
//   hand-authored model unchanged. Use --force to override the guard.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	version        = "0.1.0"
	defaultModel   = "claude-haiku-4-5-20251001"
	defaultBaseDir = ".knowledge-base"
	apiURL         = "https://api.anthropic.com/v1/messages"
	apiVersion     = "2023-06-01"
)

// --- C4 Data Models ---

// C4Model is the master model containing all elements and relationships.
type C4Model struct {
	Version     string      `json:"version"`
	Scope       string      `json:"scope"`
	GeneratedAt string      `json:"generated_at"`
	SourcePath  string      `json:"source_path"`
	Authored    bool        `json:"authored,omitempty"`
	Model       C4ModelBody `json:"model"`
}

// C4ModelBody holds people, systems, and relationships.
type C4ModelBody struct {
	People        []Person       `json:"people"`
	Systems       []System       `json:"systems"`
	Relationships []Relationship `json:"relationships"`
}

// Person represents a human actor in the C4 model.
type Person struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

// System represents a software system in the C4 model.
type System struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Tags        []string    `json:"tags"`
	Containers  []Container `json:"containers"`
}

// Container represents a deployable unit within a system.
type Container struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Technology  string      `json:"technology"`
	Tags        []string    `json:"tags"`
	KBArticle   string      `json:"kb_article,omitempty"`
	Components  []Component `json:"components"`
}

// Component represents a logical grouping within a container.
type Component struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Technology  string `json:"technology"`
	KBArticle   string `json:"kb_article,omitempty"`
}

// Relationship represents a connection between two elements.
type Relationship struct {
	Source      string `json:"source"`
	Target      string `json:"target"`
	Description string `json:"description"`
	Technology  string `json:"technology,omitempty"`
	Style       string `json:"style,omitempty"` // sync, async
}

// C4View is a level-specific slice of the master model.
type C4View struct {
	Level         string         `json:"level"`
	Title         string         `json:"title"`
	Description   string         `json:"description"`
	Elements      []string       `json:"elements"`
	Relationships []ViewRelation `json:"relationships"`
}

// ViewRelation is a simplified relationship for views.
type ViewRelation struct {
	Source      string `json:"source"`
	Target      string `json:"target"`
	Description string `json:"description"`
}

// ScanCache stores content hashes for incremental rebuilds.
type ScanCache struct {
	Version int                    `json:"version"`
	Files   map[string]CacheEntry  `json:"files"`
}

// CacheEntry tracks the hash and scan timestamp for a single file.
type CacheEntry struct {
	Hash      string `json:"hash"`
	ScannedAt string `json:"scanned_at"`
}

// --- Code Parsing Structures (shared with kb-go pattern) ---

// CodeModule holds extracted structure from a source file.
type CodeModule struct {
	Language  string     `json:"language"`
	FilePath  string     `json:"file_path"`
	Package   string     `json:"package,omitempty"`
	Imports   []string   `json:"imports,omitempty"`
	Types     []CodeType `json:"types,omitempty"`
	Functions []CodeFunc `json:"functions,omitempty"`
	Constants []string   `json:"constants,omitempty"`
	Docstring string     `json:"docstring,omitempty"`
}

// CodeType represents a struct, class, or interface.
type CodeType struct {
	Name       string     `json:"name"`
	Kind       string     `json:"kind"`
	Bases      []string   `json:"bases,omitempty"`
	Methods    []CodeFunc `json:"methods,omitempty"`
	Fields     []string   `json:"fields,omitempty"`
	Docstring  string     `json:"docstring,omitempty"`
	IsExported bool       `json:"is_exported,omitempty"`
}

// CodeFunc represents a function or method.
type CodeFunc struct {
	Name       string   `json:"name"`
	Args       []string `json:"args,omitempty"`
	Returns    string   `json:"returns,omitempty"`
	IsAsync    bool     `json:"is_async,omitempty"`
	IsExported bool     `json:"is_exported,omitempty"`
	Docstring  string   `json:"docstring,omitempty"`
}

// --- Heuristic Detection Patterns ---

// frameworkPatterns maps import patterns to container tags.
var frameworkPatterns = map[string]string{
	// Databases
	"sqlalchemy":    "database",
	"pymongo":       "database",
	"redis":         "database",
	"psycopg":       "database",
	"pg":            "database",
	"mysql":         "database",
	"sqlite3":       "database",
	"database/sql":  "database",
	"gorm":          "database",
	"prisma":        "database",
	"mongoose":      "database",
	"typeorm":       "database",
	"sequelize":     "database",
	"knex":          "database",
	// Web frameworks
	"fastapi":       "web",
	"flask":         "web",
	"django":        "web",
	"express":       "web",
	"gin":           "web",
	"fiber":         "web",
	"echo":          "web",
	"chi":           "web",
	"net/http":      "web",
	"koa":           "web",
	"hono":          "web",
	"next":          "web",
	"nuxt":          "web",
	// Message queues
	"celery":        "queue",
	"rabbitmq":      "queue",
	"kafka":         "queue",
	"nats":          "queue",
	"amqplib":       "queue",
	"bull":          "queue",
	"kombu":         "queue",
	"pika":          "queue",
	// gRPC / RPC
	"grpc":          "grpc",
	"protobuf":      "grpc",
	// Auth
	"jwt":           "auth",
	"oauth":         "auth",
	"passport":      "auth",
}

// asyncPatterns maps import/usage patterns that indicate asynchronous communication.
var asyncPatterns = map[string]bool{
	"celery":       true,
	"kombu":        true,
	"dramatiq":     true,
	"huey":         true,
	"asyncio":      true,
	"aiohttp":      true,
	"bull":         true,
	"bullmq":       true,
	"agenda":       true,
	"amqplib":      true,
	"pika":         true,
	"rabbitmq":     true,
	"kafka":        true,
	"nats":         true,
	"EventEmitter": true,
	"events":       true,
	"pubsub":       true,
	"redis":        true,
	"goroutine":    true,
	"chan":          true,
	"signal":       true,
	"dispatch":     true,
	"emit":         true,
}

// externalServicePatterns maps config/import patterns to external systems.
var externalServicePatterns = map[string]string{
	"anthropic":     "Anthropic API",
	"openai":        "OpenAI API",
	"stripe":        "Stripe Payments",
	"twilio":        "Twilio SMS",
	"sendgrid":      "SendGrid Email",
	"aws":           "AWS",
	"s3":            "AWS S3",
	"sqs":           "AWS SQS",
	"gcloud":        "Google Cloud",
	"firebase":      "Firebase",
	"telegram":      "Telegram Bot API",
	"slack":         "Slack API",
	"discord":       "Discord API",
	"github":        "GitHub API",
}

// --- Storage Paths ---

func basePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, defaultBaseDir)
}

func sanitize(s string) string {
	re := regexp.MustCompile(`[^a-zA-Z0-9_-]`)
	return re.ReplaceAllString(s, "_")
}

func scopeDir(scope string) string {
	safe := sanitize(scope)
	return filepath.Join(basePath(), safe)
}

func c4Dir(scope string) string {
	return filepath.Join(scopeDir(scope), "c4")
}

func modelPath(scope string) string {
	return filepath.Join(c4Dir(scope), "model.json")
}

func viewsDir(scope string) string {
	return filepath.Join(c4Dir(scope), "views")
}

func componentsDir(scope string) string {
	return filepath.Join(viewsDir(scope), "components")
}

func cacheDir(scope string) string {
	return filepath.Join(c4Dir(scope), "cache")
}

func wikiDir(scope string) string {
	return filepath.Join(scopeDir(scope), "wiki")
}

func ensureDirs(scope string) {
	os.MkdirAll(c4Dir(scope), 0o755)
	os.MkdirAll(viewsDir(scope), 0o755)
	os.MkdirAll(componentsDir(scope), 0o755)
	os.MkdirAll(cacheDir(scope), 0o755)
}

// --- Model I/O ---

func saveModel(scope string, model *C4Model) error {
	ensureDirs(scope)
	data, err := json.MarshalIndent(model, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(modelPath(scope), data, 0o644)
}

func loadModel(scope string) (*C4Model, error) {
	data, err := os.ReadFile(modelPath(scope))
	if err != nil {
		return nil, err
	}
	var model C4Model
	if err := json.Unmarshal(data, &model); err != nil {
		return nil, err
	}
	return &model, nil
}

// --- View I/O ---

// saveView writes a C4View to disk. When format is "json" (default), it writes
// a .json file with the indented JSON representation. When format is "mermaid",
// it calls renderMermaidView and writes a .md file (stem unchanged, extension
// replaced).
func saveView(scope, filename string, view *C4View, format string, model *C4Model) error {
	ensureDirs(scope)
	if format == "mermaid" {
		mdContent := renderMermaidView(view, model)
		stem := strings.TrimSuffix(filename, filepath.Ext(filename))
		path := filepath.Join(viewsDir(scope), stem+".md")
		return os.WriteFile(path, []byte(mdContent), 0o644)
	}
	// Default: JSON
	data, err := json.MarshalIndent(view, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(viewsDir(scope), filename)
	return os.WriteFile(path, data, 0o644)
}

// saveComponentView writes a component-level C4View to disk. Mirrors saveView
// but targets componentsDir instead of viewsDir.
func saveComponentView(scope, containerID string, view *C4View, format string, model *C4Model) error {
	ensureDirs(scope)
	if format == "mermaid" {
		mdContent := renderMermaidView(view, model)
		path := filepath.Join(componentsDir(scope), containerID+".md")
		return os.WriteFile(path, []byte(mdContent), 0o644)
	}
	data, err := json.MarshalIndent(view, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(componentsDir(scope), containerID+".json")
	return os.WriteFile(path, data, 0o644)
}

// --- Mermaid Rendering ---

// sanitizeMermaidID converts a C4 element ID to a valid Mermaid node identifier.
//
// Mermaid grammar rules:
//   - Identifiers cannot contain hyphens (-), dots (.), or spaces.
//   - Replace each of these characters with an underscore (_).
//
// Collision handling (see renderMermaidView): if two original IDs produce the
// same sanitized form, the caller appends a 6-char SHA-256 hex suffix of the
// original ID and emits a stderr warning.
func sanitizeMermaidID(id string) string {
	r := strings.NewReplacer("-", "_", ".", "_", " ", "_")
	return r.Replace(id)
}

// escapeMermaidLabel escapes characters that would break a Mermaid node or
// edge label wrapped in double quotes.
//
//   - Double quotes are replaced with the HTML entity &quot;, which Mermaid
//     renders as a literal quote inside quoted labels.
//   - Backslashes are replaced with their HTML entity to avoid Mermaid's
//     escape-handling ambiguity.
//
// Labels come from model element names and relationship descriptions, which
// are free-form strings, so any character is possible.
func escapeMermaidLabel(s string) string {
	r := strings.NewReplacer(`"`, "&quot;", `\`, "&#92;")
	return r.Replace(s)
}

// resolveNodeLabel returns the human-readable display name for a C4 element ID
// by walking the model. Resolution order:
//  1. People
//  2. Systems
//  3. Containers (inside all systems)
//  4. Components (inside all containers)
//  5. Fallback: return the id as-is
func resolveNodeLabel(id string, model *C4Model) string {
	for _, p := range model.Model.People {
		if p.ID == id {
			return p.Name
		}
	}
	for _, s := range model.Model.Systems {
		if s.ID == id {
			return s.Name
		}
		for _, c := range s.Containers {
			if c.ID == id {
				return c.Name
			}
			for _, comp := range c.Components {
				if comp.ID == id {
					return comp.Name
				}
			}
		}
	}
	return id
}

// renderMermaidView produces a complete Mermaid .md document for the given C4View.
//
// Node shape convention (matches the retired c4-to-mermaid.py bridge):
//   - system context level → id["Label"]   (rectangles)
//   - container level      → id("Label")   (rounded rectangles)
//   - component level      → id(("Label")) (circles)
//
// ID sanitization is applied via sanitizeMermaidID. When two original IDs
// collapse to the same sanitized form, the second one gets a "_<6-char-hash>"
// suffix and a warning is printed to stderr.
func renderMermaidView(view *C4View, model *C4Model) string {
	// Determine node shape wrappers based on level.
	var openShape, closeShape string
	switch view.Level {
	case "component":
		openShape, closeShape = `(("`, `"))`
	case "container":
		openShape, closeShape = `("`, `")`
	default: // "context" and anything else → rectangles
		openShape, closeShape = `["`, `"]`
	}

	// Build sanitized ID map — detect collisions.
	// sanitizedOf maps original id → sanitized id (after collision resolution).
	sanitizedOf := make(map[string]string, len(view.Elements))
	// usedSanitized maps sanitized id → first original id that claimed it.
	usedSanitized := make(map[string]string)

	for _, origID := range view.Elements {
		base := sanitizeMermaidID(origID)
		if claimedBy, collision := usedSanitized[base]; collision {
			// Two IDs collapsed to the same sanitized form.
			// Append 6-char hash suffix to disambiguate both.
			fmt.Fprintf(os.Stderr, "warning: mermaid id collision: %q and %q both sanitize to %q — appending hash suffix\n",
				claimedBy, origID, base)

			// Fix the first claimant if not already fixed.
			if sanitizedOf[claimedBy] == base {
				h := sha256.Sum256([]byte(claimedBy))
				sanitizedOf[claimedBy] = base + "_" + fmt.Sprintf("%x", h[:3])
			}
			// Fix the current id.
			h := sha256.Sum256([]byte(origID))
			sanitizedOf[origID] = base + "_" + fmt.Sprintf("%x", h[:3])
		} else {
			sanitizedOf[origID] = base
			usedSanitized[base] = origID
		}
	}

	var sb strings.Builder

	// Banner + heading
	sb.WriteString("<!-- GENERATED by c4-gen views --format=mermaid — do not edit -->\n\n")
	sb.WriteString(fmt.Sprintf("# C4 — %s — %s\n\n", view.Title, view.Level))
	if view.Description != "" {
		sb.WriteString(view.Description + "\n\n")
	}

	// Mermaid block
	sb.WriteString("```mermaid\n")
	sb.WriteString("graph TB\n")

	// Emit nodes — escape label quotes so a name like `API "v2"` doesn't
	// break the surrounding quoted shape wrapper.
	for _, origID := range view.Elements {
		safeID := sanitizedOf[origID]
		label := escapeMermaidLabel(resolveNodeLabel(origID, model))
		sb.WriteString(fmt.Sprintf("  %s%s%s%s\n", safeID, openShape, label, closeShape))
	}

	// Emit relationships
	for _, r := range view.Relationships {
		// Resolve both endpoints — if not in sanitizedOf (e.g., lifted from
		// outside the element list), build on-the-fly.
		srcSafe, ok := sanitizedOf[r.Source]
		if !ok {
			srcSafe = sanitizeMermaidID(r.Source)
		}
		tgtSafe, ok := sanitizedOf[r.Target]
		if !ok {
			tgtSafe = sanitizeMermaidID(r.Target)
		}
		label := escapeMermaidLabel(r.Description)
		if label != "" {
			sb.WriteString(fmt.Sprintf("  %s -->|\"%s\"| %s\n", srcSafe, label, tgtSafe))
		} else {
			sb.WriteString(fmt.Sprintf("  %s --> %s\n", srcSafe, tgtSafe))
		}
	}

	sb.WriteString("```\n")
	return sb.String()
}

// --- Cache I/O ---

func loadCache(scope string) *ScanCache {
	path := filepath.Join(cacheDir(scope), "hashes.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return &ScanCache{Version: 1, Files: map[string]CacheEntry{}}
	}
	var c ScanCache
	if err := json.Unmarshal(data, &c); err != nil {
		return &ScanCache{Version: 1, Files: map[string]CacheEntry{}}
	}
	if c.Files == nil {
		c.Files = map[string]CacheEntry{}
	}
	return &c
}

func saveCache(scope string, c *ScanCache) error {
	ensureDirs(scope)
	path := filepath.Join(cacheDir(scope), "hashes.json")
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func contentHash(text string) string {
	h := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", h)
}

// --- Refine Cache ---

// RefineCacheEntry stores the cached refinement result for a single container.
type RefineCacheEntry struct {
	ContentHash string    `json:"content_hash"`
	RefinedAt   string    `json:"refined_at"`
	Container   Container `json:"container"`
}

// RefineCache maps container IDs to their cached refinement entries.
type RefineCache struct {
	Entries map[string]RefineCacheEntry `json:"entries"`
}

func refineCachePath(scope string) string {
	return filepath.Join(cacheDir(scope), "refine-cache.json")
}

func loadRefineCache(scope string) *RefineCache {
	path := refineCachePath(scope)
	data, err := os.ReadFile(path)
	if err != nil {
		return &RefineCache{Entries: map[string]RefineCacheEntry{}}
	}
	var c RefineCache
	if err := json.Unmarshal(data, &c); err != nil {
		return &RefineCache{Entries: map[string]RefineCacheEntry{}}
	}
	if c.Entries == nil {
		c.Entries = map[string]RefineCacheEntry{}
	}
	return &c
}

func saveRefineCache(scope string, c *RefineCache) error {
	ensureDirs(scope)
	path := refineCachePath(scope)
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// containerContentHash computes a deterministic hash of a container's structural
// data (components sorted by ID). Excludes name/description since those are
// what refinement changes.
func containerContentHash(c Container) string {
	// Sort components by ID for determinism
	comps := make([]Component, len(c.Components))
	copy(comps, c.Components)
	sort.Slice(comps, func(i, j int) bool {
		return comps[i].ID < comps[j].ID
	})

	// Build a minimal struct with only structural data
	type minComp struct {
		ID         string `json:"id"`
		Technology string `json:"technology"`
		KBArticle  string `json:"kb_article,omitempty"`
	}
	type hashData struct {
		ID         string    `json:"id"`
		Technology string    `json:"technology"`
		Tags       []string  `json:"tags"`
		Components []minComp `json:"components"`
	}

	hd := hashData{
		ID:         c.ID,
		Technology: c.Technology,
		Tags:       c.Tags,
	}
	for _, comp := range comps {
		hd.Components = append(hd.Components, minComp{
			ID:         comp.ID,
			Technology: comp.Technology,
			KBArticle:  comp.KBArticle,
		})
	}

	data, _ := json.Marshal(hd)
	return contentHash(string(data))
}

// --- Language Detection ---

func detectLanguage(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".go":
		return "go"
	case ".py":
		return "python"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx":
		return "javascript"
	default:
		return ""
	}
}

// technologyFromLanguage returns a human-readable technology string.
func technologyFromLanguage(lang string) string {
	switch lang {
	case "go":
		return "Go"
	case "python":
		return "Python"
	case "typescript":
		return "TypeScript"
	case "javascript":
		return "JavaScript"
	default:
		return lang
	}
}

// --- Go Parser (stdlib go/ast) ---

func parseGo(path, source string) *CodeModule {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, source, parser.ParseComments)
	if err != nil {
		return nil
	}

	mod := &CodeModule{
		Language: "go",
		FilePath: path,
		Package:  f.Name.Name,
	}

	if f.Doc != nil {
		mod.Docstring = f.Doc.Text()
	}

	for _, imp := range f.Imports {
		impPath := strings.Trim(imp.Path.Value, `"`)
		mod.Imports = append(mod.Imports, impPath)
	}

	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					ct := CodeType{
						Name:       s.Name.Name,
						IsExported: ast.IsExported(s.Name.Name),
					}
					if d.Doc != nil {
						ct.Docstring = d.Doc.Text()
					}
					switch st := s.Type.(type) {
					case *ast.StructType:
						ct.Kind = "struct"
						if st.Fields != nil {
							for _, field := range st.Fields.List {
								for _, name := range field.Names {
									ct.Fields = append(ct.Fields, name.Name)
								}
							}
						}
					case *ast.InterfaceType:
						ct.Kind = "interface"
						if st.Methods != nil {
							for _, m := range st.Methods.List {
								for _, name := range m.Names {
									ct.Methods = append(ct.Methods, CodeFunc{
										Name:       name.Name,
										IsExported: ast.IsExported(name.Name),
									})
								}
							}
						}
					default:
						ct.Kind = "type"
					}
					mod.Types = append(mod.Types, ct)

				case *ast.ValueSpec:
					for _, name := range s.Names {
						if ast.IsExported(name.Name) {
							mod.Constants = append(mod.Constants, name.Name)
						}
					}
				}
			}

		case *ast.FuncDecl:
			fn := CodeFunc{
				Name:       d.Name.Name,
				IsExported: ast.IsExported(d.Name.Name),
			}
			if d.Doc != nil {
				fn.Docstring = d.Doc.Text()
			}
			if d.Type.Params != nil {
				for _, p := range d.Type.Params.List {
					for _, name := range p.Names {
						fn.Args = append(fn.Args, name.Name)
					}
				}
			}
			if d.Type.Results != nil {
				var rets []string
				for _, r := range d.Type.Results.List {
					if len(r.Names) > 0 {
						for _, name := range r.Names {
							rets = append(rets, name.Name)
						}
					} else {
						rets = append(rets, "...")
					}
				}
				fn.Returns = strings.Join(rets, ", ")
			}
			if d.Recv != nil && len(d.Recv.List) > 0 {
				recvType := exprName(d.Recv.List[0].Type)
				attached := false
				for i := range mod.Types {
					if mod.Types[i].Name == recvType {
						mod.Types[i].Methods = append(mod.Types[i].Methods, fn)
						attached = true
						break
					}
				}
				if !attached {
					mod.Types = append(mod.Types, CodeType{
						Name:    recvType,
						Kind:    "struct",
						Methods: []CodeFunc{fn},
					})
				}
			} else {
				mod.Functions = append(mod.Functions, fn)
			}
		}
	}

	return mod
}

func exprName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return exprName(e.X)
	default:
		return ""
	}
}

// --- Python Parser (regex-based) ---

var (
	pyClassRe    = regexp.MustCompile(`(?m)^class\s+(\w+)\s*(?:\(([^)]*)\))?\s*:`)
	pyFuncRe     = regexp.MustCompile(`(?m)^(\s*)(async\s+)?def\s+(\w+)\s*\(([^)]*)\)(?:\s*->\s*([^\s:]+))?\s*:`)
	pyImportRe   = regexp.MustCompile(`(?m)^(?:from\s+(\S+)\s+)?import\s+(.+)$`)
	pyDocstringRe = regexp.MustCompile(`(?m)^\s*"""((?s:.*?))"""`)
	pyConstRe    = regexp.MustCompile(`(?m)^([A-Z][A-Z0-9_]+)\s*=`)
)

func parsePython(path, source string) *CodeModule {
	mod := &CodeModule{
		Language: "python",
		FilePath: path,
	}

	lines := strings.Split(source, "\n")

	// Module docstring
	if match := pyDocstringRe.FindStringSubmatch(source); match != nil {
		idx := strings.Index(source, match[0])
		prefix := source[:idx]
		nonEmpty := 0
		for _, l := range strings.Split(prefix, "\n") {
			if strings.TrimSpace(l) != "" && !strings.HasPrefix(strings.TrimSpace(l), "#") {
				nonEmpty++
			}
		}
		if nonEmpty == 0 {
			mod.Docstring = strings.TrimSpace(match[1])
		}
	}

	// Imports
	for _, match := range pyImportRe.FindAllStringSubmatch(source, -1) {
		if match[1] != "" {
			mod.Imports = append(mod.Imports, match[1])
		} else {
			for _, imp := range strings.Split(match[2], ",") {
				imp = strings.TrimSpace(imp)
				if imp != "" {
					mod.Imports = append(mod.Imports, imp)
				}
			}
		}
	}

	// Constants
	for _, match := range pyConstRe.FindAllStringSubmatch(source, -1) {
		mod.Constants = append(mod.Constants, match[1])
	}

	// Classes
	classLocs := pyClassRe.FindAllStringSubmatchIndex(source, -1)
	for i, loc := range classLocs {
		match := pyClassRe.FindStringSubmatch(source[loc[0]:loc[1]])
		ct := CodeType{
			Name: match[1],
			Kind: "class",
		}
		if match[2] != "" {
			for _, base := range strings.Split(match[2], ",") {
				base = strings.TrimSpace(base)
				if base != "" {
					ct.Bases = append(ct.Bases, base)
				}
			}
		}

		start := loc[1]
		end := len(source)
		if i+1 < len(classLocs) {
			end = classLocs[i+1][0]
		}
		classBody := source[start:end]

		if docMatch := pyDocstringRe.FindStringSubmatch(classBody); docMatch != nil {
			ct.Docstring = strings.TrimSpace(docMatch[1])
		}

		for _, fMatch := range pyFuncRe.FindAllStringSubmatch(classBody, -1) {
			indent := fMatch[1]
			if len(indent) < 4 {
				continue
			}
			fn := CodeFunc{
				Name:    fMatch[3],
				IsAsync: fMatch[2] != "",
			}
			args := strings.Split(fMatch[4], ",")
			for _, arg := range args {
				arg = strings.TrimSpace(arg)
				arg = strings.SplitN(arg, ":", 2)[0]
				arg = strings.SplitN(arg, "=", 2)[0]
				arg = strings.TrimSpace(arg)
				if arg != "" && arg != "self" && arg != "cls" {
					fn.Args = append(fn.Args, arg)
				}
			}
			if fMatch[5] != "" {
				fn.Returns = fMatch[5]
			}
			ct.Methods = append(ct.Methods, fn)
		}

		mod.Types = append(mod.Types, ct)
	}

	// Top-level functions
	for _, lineNum := range findLines(lines, pyFuncRe) {
		line := lines[lineNum]
		fMatch := pyFuncRe.FindStringSubmatch(line)
		if fMatch == nil || len(fMatch[1]) > 0 {
			continue
		}
		fn := CodeFunc{
			Name:    fMatch[3],
			IsAsync: fMatch[2] != "",
		}
		args := strings.Split(fMatch[4], ",")
		for _, arg := range args {
			arg = strings.TrimSpace(arg)
			arg = strings.SplitN(arg, ":", 2)[0]
			arg = strings.SplitN(arg, "=", 2)[0]
			arg = strings.TrimSpace(arg)
			if arg != "" {
				fn.Args = append(fn.Args, arg)
			}
		}
		if fMatch[5] != "" {
			fn.Returns = fMatch[5]
		}
		if lineNum+1 < len(lines) {
			nextLine := strings.TrimSpace(lines[lineNum+1])
			if strings.HasPrefix(nextLine, `"""`) {
				doc := strings.Trim(nextLine, `" `)
				fn.Docstring = doc
			}
		}
		fn.IsExported = !strings.HasPrefix(fn.Name, "_")
		mod.Functions = append(mod.Functions, fn)
	}

	return mod
}

func findLines(lines []string, re *regexp.Regexp) []int {
	var result []int
	for i, line := range lines {
		if re.MatchString(line) {
			result = append(result, i)
		}
	}
	return result
}

// --- TypeScript/JavaScript Parser (regex-based) ---

var (
	tsClassRe     = regexp.MustCompile(`(?m)^(?:export\s+)?(?:abstract\s+)?class\s+(\w+)(?:\s+extends\s+(\w+))?(?:\s+implements\s+([^{]+))?\s*\{`)
	tsInterfaceRe = regexp.MustCompile(`(?m)^(?:export\s+)?interface\s+(\w+)(?:\s+extends\s+([^{]+))?\s*\{`)
	tsFuncRe      = regexp.MustCompile(`(?m)^(?:export\s+)?(?:async\s+)?function\s+(\w+)\s*(?:<[^>]+>)?\s*\(([^)]*)\)(?:\s*:\s*([^\s{]+))?\s*\{`)
	tsArrowRe     = regexp.MustCompile(`(?m)^(?:export\s+)?(?:const|let)\s+(\w+)\s*=\s*(?:async\s+)?\([^)]*\)(?:\s*:\s*[^\s=]+)?\s*=>`)
	tsImportRe    = regexp.MustCompile(`(?m)^import\s+(?:\{([^}]+)\}|(\w+))\s+from\s+['"]([^'"]+)['"]`)
	tsTypeRe      = regexp.MustCompile(`(?m)^(?:export\s+)?type\s+(\w+)(?:<[^>]+>)?\s*=`)
	tsEnumRe      = regexp.MustCompile(`(?m)^(?:export\s+)?(?:const\s+)?enum\s+(\w+)\s*\{`)
)

func parseTypeScript(path, source, lang string) *CodeModule {
	mod := &CodeModule{
		Language: lang,
		FilePath: path,
	}

	for _, match := range tsImportRe.FindAllStringSubmatch(source, -1) {
		mod.Imports = append(mod.Imports, match[3])
	}

	for _, match := range tsClassRe.FindAllStringSubmatch(source, -1) {
		ct := CodeType{
			Name:       match[1],
			Kind:       "class",
			IsExported: strings.Contains(match[0], "export"),
		}
		if match[2] != "" {
			ct.Bases = append(ct.Bases, strings.TrimSpace(match[2]))
		}
		if match[3] != "" {
			for _, impl := range strings.Split(match[3], ",") {
				ct.Bases = append(ct.Bases, strings.TrimSpace(impl))
			}
		}
		mod.Types = append(mod.Types, ct)
	}

	for _, match := range tsInterfaceRe.FindAllStringSubmatch(source, -1) {
		ct := CodeType{
			Name:       match[1],
			Kind:       "interface",
			IsExported: strings.Contains(match[0], "export"),
		}
		if match[2] != "" {
			for _, ext := range strings.Split(match[2], ",") {
				ct.Bases = append(ct.Bases, strings.TrimSpace(ext))
			}
		}
		mod.Types = append(mod.Types, ct)
	}

	for _, match := range tsTypeRe.FindAllStringSubmatch(source, -1) {
		mod.Types = append(mod.Types, CodeType{
			Name:       match[1],
			Kind:       "type",
			IsExported: strings.Contains(match[0], "export"),
		})
	}

	for _, match := range tsEnumRe.FindAllStringSubmatch(source, -1) {
		mod.Types = append(mod.Types, CodeType{
			Name:       match[1],
			Kind:       "enum",
			IsExported: strings.Contains(match[0], "export"),
		})
	}

	for _, match := range tsFuncRe.FindAllStringSubmatch(source, -1) {
		fn := CodeFunc{
			Name:       match[1],
			IsAsync:    strings.Contains(match[0], "async"),
			IsExported: strings.Contains(match[0], "export"),
		}
		if match[2] != "" {
			for _, arg := range strings.Split(match[2], ",") {
				arg = strings.TrimSpace(arg)
				arg = strings.SplitN(arg, ":", 2)[0]
				arg = strings.SplitN(arg, "=", 2)[0]
				arg = strings.TrimSpace(arg)
				if arg != "" {
					fn.Args = append(fn.Args, arg)
				}
			}
		}
		if match[3] != "" {
			fn.Returns = match[3]
		}
		mod.Functions = append(mod.Functions, fn)
	}

	for _, match := range tsArrowRe.FindAllStringSubmatch(source, -1) {
		fn := CodeFunc{
			Name:       match[1],
			IsAsync:    strings.Contains(match[0], "async"),
			IsExported: strings.Contains(match[0], "export"),
		}
		mod.Functions = append(mod.Functions, fn)
	}

	return mod
}

// parseCode dispatches to the right parser based on language.
func parseCode(path, source string) *CodeModule {
	lang := detectLanguage(path)
	switch lang {
	case "go":
		return parseGo(path, source)
	case "python":
		return parsePython(path, source)
	case "typescript", "javascript":
		return parseTypeScript(path, source, lang)
	default:
		return nil
	}
}

// --- File Scanning ---

// skipDirs are directories to ignore when walking a tree.
var skipDirs = map[string]bool{
	".git": true, "node_modules": true, "__pycache__": true,
	".venv": true, "venv": true, ".tox": true, ".mypy_cache": true,
	"dist": true, "build": true, ".eggs": true, ".pytest_cache": true,
	".next": true, ".nuxt": true, "vendor": true, ".cache": true,
}

func scanDir(root string) []string {
	var files []string
	supportedExts := map[string]bool{
		".go": true, ".py": true, ".ts": true, ".tsx": true,
		".js": true, ".jsx": true,
	}

	filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] || (strings.HasPrefix(d.Name(), ".") && path != root) {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if supportedExts[ext] {
			files = append(files, path)
		}
		return nil
	})

	sort.Strings(files)
	return files
}

// --- Container Boundary Detection ---

// containerMarkers are files that indicate a directory is a container boundary.
var containerMarkers = []string{
	"go.mod", "package.json", "setup.py", "pyproject.toml",
	"Cargo.toml", "pom.xml", "build.gradle",
}

// isContainerRoot checks if a directory looks like a deployable container root.
func isContainerRoot(dir string) bool {
	for _, marker := range containerMarkers {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}

// isPythonPackage checks if a directory has __init__.py.
func isPythonPackage(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "__init__.py"))
	return err == nil
}

// --- Docker Detection ---

// DockerService represents a service discovered from docker-compose.
type DockerService struct {
	Name  string
	Image string
}

var dockerServiceRe = regexp.MustCompile(`(?m)^\s{2}(\w[\w-]*):\s*$`)
var dockerImageRe = regexp.MustCompile(`(?m)^\s+image:\s*(.+)$`)

func parseDockerCompose(content string) []DockerService {
	var services []DockerService
	lines := strings.Split(content, "\n")
	inServices := false
	var currentService string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "services:" {
			inServices = true
			continue
		}
		if !inServices {
			continue
		}
		// Top-level key ends services section
		if len(line) > 0 && line[0] != ' ' && line[0] != '#' && trimmed != "" {
			break
		}
		// Service name (2-space indent)
		if match := dockerServiceRe.FindStringSubmatch(line); match != nil {
			currentService = match[1]
			services = append(services, DockerService{Name: currentService})
			continue
		}
		// Image line
		if currentService != "" {
			if match := dockerImageRe.FindStringSubmatch(line); match != nil {
				for i := range services {
					if services[i].Name == currentService {
						services[i].Image = strings.TrimSpace(match[1])
					}
				}
			}
		}
	}

	return services
}

// --- Heuristic Scanner ---

// ScanResult holds what the heuristic scanner found before assembling a model.
type ScanResult struct {
	Modules         []*CodeModule
	ContainerDirs   map[string]bool
	PackageDirs     map[string]bool
	DockerServices  []DockerService
	HasDockerfile   bool
	ConfigURLs      map[string]string // external service URLs found in config
}

func heuristicScan(rootPath string, cache *ScanCache) (*ScanResult, int, int) {
	result := &ScanResult{
		ContainerDirs: map[string]bool{},
		PackageDirs:   map[string]bool{},
		ConfigURLs:    map[string]string{},
	}

	files := scanDir(rootPath)
	changed := 0
	skipped := 0

	// Detect container boundaries
	filepath.WalkDir(rootPath, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if skipDirs[d.Name()] || (strings.HasPrefix(d.Name(), ".") && path != rootPath) {
			return filepath.SkipDir
		}
		if isContainerRoot(path) && path != rootPath {
			result.ContainerDirs[path] = true
		}
		if isPythonPackage(path) {
			result.PackageDirs[path] = true
		}
		return nil
	})

	// Check for Docker files at root
	if _, err := os.Stat(filepath.Join(rootPath, "Dockerfile")); err == nil {
		result.HasDockerfile = true
	}
	for _, composeName := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yml", "compose.yaml"} {
		composeFile := filepath.Join(rootPath, composeName)
		if data, err := os.ReadFile(composeFile); err == nil {
			result.DockerServices = parseDockerCompose(string(data))
			break
		}
	}

	// Parse source files
	for _, f := range files {
		text, err := os.ReadFile(f)
		if err != nil {
			continue
		}

		hash := contentHash(string(text))
		relPath, _ := filepath.Rel(rootPath, f)
		if relPath == "" {
			relPath = f
		}

		if entry, ok := cache.Files[relPath]; ok && entry.Hash == hash {
			skipped++
			continue
		}

		mod := parseCode(f, string(text))
		if mod != nil {
			result.Modules = append(result.Modules, mod)
		}

		cache.Files[relPath] = CacheEntry{
			Hash:      hash,
			ScannedAt: time.Now().UTC().Format(time.RFC3339),
		}
		changed++
	}

	return result, changed, skipped
}

// --- Model Assembly ---

func slugify(s string) string {
	lower := strings.ToLower(s)
	re := regexp.MustCompile(`[^a-z0-9\s-]`)
	clean := re.ReplaceAllString(lower, "")
	re2 := regexp.MustCompile(`[\s-]+`)
	slug := re2.ReplaceAllString(clean, "-")
	slug = strings.Trim(slug, "-")
	if len(slug) > 80 {
		slug = slug[:80]
	}
	if slug == "" {
		return contentHash(s)[:16]
	}
	return slug
}

// detectTags scans imports for known framework patterns and returns tags.
// Also detects async patterns and adds an "async" tag when found.
func detectTags(imports []string) []string {
	tagSet := map[string]bool{}
	for _, imp := range imports {
		impLower := strings.ToLower(imp)
		for pattern, tag := range frameworkPatterns {
			if strings.Contains(impLower, pattern) {
				tagSet[tag] = true
			}
		}
		// Check async patterns
		if hasAsyncImport([]string{imp}) {
			tagSet["async"] = true
		}
	}
	var tags []string
	for tag := range tagSet {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}

// hasAsyncImport checks whether any of the given imports match async patterns.
func hasAsyncImport(imports []string) bool {
	for _, imp := range imports {
		impLower := strings.ToLower(imp)
		for pattern := range asyncPatterns {
			if strings.Contains(impLower, strings.ToLower(pattern)) {
				return true
			}
		}
	}
	return false
}

// detectExternalSystems checks imports for known external service patterns.
func detectExternalSystems(imports []string) map[string]string {
	found := map[string]string{}
	for _, imp := range imports {
		impLower := strings.ToLower(imp)
		for pattern, name := range externalServicePatterns {
			if strings.Contains(impLower, pattern) {
				found[slugify(name)] = name
			}
		}
	}
	return found
}

// assembleModel builds a C4Model from scan results.
func assembleModel(scope, sourcePath string, result *ScanResult) *C4Model {
	model := &C4Model{
		Version:     "1.0",
		Scope:       scope,
		GeneratedAt: time.Now().UTC().Format(time.RFC3339),
		SourcePath:  sourcePath,
		Model: C4ModelBody{
			People:        []Person{},
			Systems:       []System{},
			Relationships: []Relationship{},
		},
	}

	// Group modules by their container directory
	containerModules := map[string][]*CodeModule{}
	allImports := []string{}

	for _, mod := range result.Modules {
		allImports = append(allImports, mod.Imports...)

		// Determine which container this module belongs to
		dir := filepath.Dir(mod.FilePath)
		containerDir := ""
		for cDir := range result.ContainerDirs {
			if strings.HasPrefix(dir, cDir) {
				if containerDir == "" || len(cDir) > len(containerDir) {
					containerDir = cDir
				}
			}
		}
		if containerDir == "" {
			containerDir = "root"
		}
		containerModules[containerDir] = append(containerModules[containerDir], mod)
	}

	// Build the primary system
	systemID := slugify(scope)
	sys := System{
		ID:          systemID,
		Name:        titleCase(scope),
		Description: fmt.Sprintf("Software system: %s", scope),
		Tags:        []string{"internal"},
		Containers:  []Container{},
	}

	// Create containers from detected boundaries
	for containerPath, modules := range containerModules {
		containerName := filepath.Base(containerPath)
		if containerName == "root" || containerName == "." {
			containerName = scope
		}
		containerID := slugify(containerName)

		// Fix 2: Deduplicate container ID if it collides with the system ID
		if containerID == systemID {
			containerID = containerID + "-core"
		}

		// Determine technology from the dominant language
		langCount := map[string]int{}
		allContainerImports := []string{}
		for _, mod := range modules {
			langCount[mod.Language]++
			allContainerImports = append(allContainerImports, mod.Imports...)
		}
		dominantLang := ""
		maxCount := 0
		for lang, count := range langCount {
			if count > maxCount {
				dominantLang = lang
				maxCount = count
			}
		}

		tags := detectTags(allContainerImports)
		tags = append(tags, "internal")

		// Determine technology string
		tech := technologyFromLanguage(dominantLang)
		// Enhance with framework detection
		for _, tag := range tags {
			switch tag {
			case "web":
				for _, imp := range allContainerImports {
					impLower := strings.ToLower(imp)
					for pattern := range frameworkPatterns {
						if frameworkPatterns[pattern] == "web" && strings.Contains(impLower, pattern) {
							tech = technologyFromLanguage(dominantLang) + "/" + titleCase(pattern)
							break
						}
					}
				}
			}
		}

		container := Container{
			ID:          containerID,
			Name:        titleCase(containerName),
			Description: fmt.Sprintf("Container: %s", containerName),
			Technology:  tech,
			Tags:        tags,
			Components:  []Component{},
		}

		// Create components from sub-packages or modules
		packageComponents := map[string][]string{}
		for _, mod := range modules {
			pkg := mod.Package
			if pkg == "" {
				// For Python/TS, use the parent directory name
				pkg = filepath.Base(filepath.Dir(mod.FilePath))
			}
			packageComponents[pkg] = append(packageComponents[pkg], mod.FilePath)
		}

		for pkg, _ := range packageComponents {
			if pkg == containerName || pkg == scope || pkg == "main" {
				continue // Skip the container-level package itself
			}
			compID := slugify(pkg)
			// Fix 2: Deduplicate component ID if it collides with container ID
			if compID == containerID {
				compID = compID + "-module"
			}

			// Determine component technology by scanning its modules
			compTech := ""
			for _, mod := range modules {
				modPkg := mod.Package
				if modPkg == "" {
					modPkg = filepath.Base(filepath.Dir(mod.FilePath))
				}
				if modPkg == pkg {
					compTech = technologyFromLanguage(mod.Language)
					break
				}
			}

			comp := Component{
				ID:          compID,
				Name:        titleCase(pkg),
				Description: fmt.Sprintf("Component: %s", pkg),
				Technology:  compTech,
			}
			container.Components = append(container.Components, comp)
		}

		// Sort components by ID for deterministic output
		sort.Slice(container.Components, func(i, j int) bool {
			return container.Components[i].ID < container.Components[j].ID
		})

		sys.Containers = append(sys.Containers, container)
	}

	// Fix 2: Final dedup pass — scan all IDs across containers and components,
	// resolve any remaining collisions by prefixing with parent name.
	allIDs := map[string]int{}
	allIDs[systemID]++
	for _, c := range sys.Containers {
		allIDs[c.ID]++
		for _, comp := range c.Components {
			allIDs[comp.ID]++
		}
	}
	for ci := range sys.Containers {
		c := &sys.Containers[ci]
		if allIDs[c.ID] > 1 {
			newID := slugify(sys.Name) + "-" + c.ID
			if newID != c.ID && allIDs[newID] == 0 {
				allIDs[c.ID]--
				c.ID = newID
				allIDs[newID]++
			}
		}
		for ki := range c.Components {
			comp := &c.Components[ki]
			if allIDs[comp.ID] > 1 {
				newID := c.ID + "-" + comp.ID
				if newID != comp.ID && allIDs[newID] == 0 {
					allIDs[comp.ID]--
					comp.ID = newID
					allIDs[newID]++
				}
			}
		}
	}

	// Sort containers by ID
	sort.Slice(sys.Containers, func(i, j int) bool {
		return sys.Containers[i].ID < sys.Containers[j].ID
	})

	model.Model.Systems = append(model.Model.Systems, sys)

	// Fix 3: Build a map of element ID to its container tags for async detection.
	elementTags := map[string][]string{}
	for _, c := range sys.Containers {
		elementTags[c.ID] = c.Tags
		for _, comp := range c.Components {
			// Components inherit their parent container's tags for async detection
			elementTags[comp.ID] = c.Tags
		}
	}

	// Detect external systems from imports
	externalSystems := detectExternalSystems(allImports)
	for id, name := range externalSystems {
		extSys := System{
			ID:          id,
			Name:        name,
			Description: fmt.Sprintf("External service: %s", name),
			Tags:        []string{"external"},
			Containers:  []Container{},
		}
		model.Model.Systems = append(model.Model.Systems, extSys)

		// Fix 3: Determine if the relationship to external system is async
		relStyle := "sync"
		if hasAsyncImport(allImports) {
			relStyle = "async"
		}

		// Add relationship from main system to external
		model.Model.Relationships = append(model.Model.Relationships, Relationship{
			Source:      systemID,
			Target:      id,
			Description: fmt.Sprintf("Uses %s", name),
			Style:       relStyle,
		})
	}

	// Sort systems (internal first, then external alphabetically)
	sort.Slice(model.Model.Systems, func(i, j int) bool {
		iInternal := contains(model.Model.Systems[i].Tags, "internal")
		jInternal := contains(model.Model.Systems[j].Tags, "internal")
		if iInternal != jInternal {
			return iInternal // internal first
		}
		return model.Model.Systems[i].ID < model.Model.Systems[j].ID
	})

	// Detect inter-module relationships from imports
	modulePackages := map[string]string{} // package name -> container ID
	for _, sys := range model.Model.Systems {
		for _, c := range sys.Containers {
			for _, comp := range c.Components {
				modulePackages[comp.Name] = c.ID
			}
		}
	}

	// Build relationships from import analysis
	for _, mod := range result.Modules {
		srcPkg := mod.Package
		if srcPkg == "" {
			srcPkg = filepath.Base(filepath.Dir(mod.FilePath))
		}
		srcID := slugify(srcPkg)

		for _, imp := range mod.Imports {
			impParts := strings.Split(imp, "/")
			impName := impParts[len(impParts)-1]
			impName = strings.Split(impName, ".")[0] // strip .py etc
			targetID := slugify(impName)

			if targetID != srcID && targetID != "" {
				// Check if target exists as a component
				exists := false
				for _, sys := range model.Model.Systems {
					for _, c := range sys.Containers {
						for _, comp := range c.Components {
							if comp.ID == targetID {
								exists = true
							}
						}
						if c.ID == targetID {
							exists = true
						}
					}
					if sys.ID == targetID {
						exists = true
					}
				}
				if exists {
					// Fix 3: Determine relationship style from async patterns
					relStyle := "sync"
					if hasAsyncImport(mod.Imports) {
						relStyle = "async"
					}
					// Also check if source or target has "queue" tag
					if contains(elementTags[srcID], "queue") || contains(elementTags[targetID], "queue") {
						relStyle = "async"
					}

					rel := Relationship{
						Source:      srcID,
						Target:      targetID,
						Description: fmt.Sprintf("imports %s", impName),
						Style:       relStyle,
					}
					// Deduplicate
					duplicate := false
					for _, existing := range model.Model.Relationships {
						if existing.Source == rel.Source && existing.Target == rel.Target {
							duplicate = true
							break
						}
					}
					if !duplicate {
						model.Model.Relationships = append(model.Model.Relationships, rel)
					}
				}
			}
		}
	}

	// Add Docker-discovered services as containers
	for _, svc := range result.DockerServices {
		svcID := slugify(svc.Name)
		// Check if it already exists
		found := false
		for _, c := range sys.Containers {
			if c.ID == svcID {
				found = true
				break
			}
		}
		if !found {
			tech := ""
			tags := []string{}
			image := strings.ToLower(svc.Image)
			switch {
			case strings.Contains(image, "postgres") || strings.Contains(image, "pg"):
				tech = "PostgreSQL"
				tags = []string{"database"}
			case strings.Contains(image, "redis"):
				tech = "Redis"
				tags = []string{"database", "cache"}
			case strings.Contains(image, "mongo"):
				tech = "MongoDB"
				tags = []string{"database"}
			case strings.Contains(image, "rabbit") || strings.Contains(image, "amqp"):
				tech = "RabbitMQ"
				tags = []string{"queue"}
			case strings.Contains(image, "kafka"):
				tech = "Kafka"
				tags = []string{"queue"}
			case strings.Contains(image, "nats"):
				tech = "NATS"
				tags = []string{"queue"}
			case strings.Contains(image, "nginx"):
				tech = "Nginx"
				tags = []string{"web", "proxy"}
			default:
				tech = svc.Image
			}

			dockerContainer := Container{
				ID:          svcID,
				Name:        titleCase(svc.Name),
				Description: fmt.Sprintf("Docker service: %s", svc.Name),
				Technology:  tech,
				Tags:        tags,
				Components:  []Component{},
			}
			// Append to the first (main) system
			if len(model.Model.Systems) > 0 {
				model.Model.Systems[0].Containers = append(model.Model.Systems[0].Containers, dockerContainer)
			}
		}
	}

	// Sort relationships
	sort.Slice(model.Model.Relationships, func(i, j int) bool {
		if model.Model.Relationships[i].Source != model.Model.Relationships[j].Source {
			return model.Model.Relationships[i].Source < model.Model.Relationships[j].Source
		}
		return model.Model.Relationships[i].Target < model.Model.Relationships[j].Target
	})

	return model
}

// --- View Generation ---

// buildElementParentMap returns two maps:
// 1. elementToSystem: maps every container/component ID to its parent system ID
// 2. elementToContainer: maps every component ID to its parent container ID
func buildElementParentMap(model *C4Model) (elementToSystem map[string]string, elementToContainer map[string]string) {
	elementToSystem = map[string]string{}
	elementToContainer = map[string]string{}

	for _, sys := range model.Model.Systems {
		elementToSystem[sys.ID] = sys.ID
		for _, c := range sys.Containers {
			elementToSystem[c.ID] = sys.ID
			elementToContainer[c.ID] = c.ID
			for _, comp := range c.Components {
				elementToSystem[comp.ID] = sys.ID
				elementToContainer[comp.ID] = c.ID
			}
		}
	}
	for _, p := range model.Model.People {
		elementToSystem[p.ID] = p.ID
	}

	return
}

// generateViews creates level-specific view files from the master model.
// format must be "json" (default) or "mermaid". JSON emits .json files with
// the existing schema; mermaid emits .md files with graph TB Mermaid blocks.
func generateViews(scope string, model *C4Model, format string) (int, error) {
	viewCount := 0

	// System Context view
	contextView := &C4View{
		Level:       "context",
		Title:       fmt.Sprintf("System Context -- %s", model.Scope),
		Description: fmt.Sprintf("How %s fits in its ecosystem", model.Scope),
		Elements:    []string{},
		Relationships: []ViewRelation{},
	}

	// Add all people
	for _, p := range model.Model.People {
		contextView.Elements = append(contextView.Elements, p.ID)
	}
	// Add all systems
	for _, s := range model.Model.Systems {
		contextView.Elements = append(contextView.Elements, s.ID)
	}
	// Fix 1: Build parent maps for relationship lifting
	elementToSystem, elementToContainer := buildElementParentMap(model)

	// Add system-level relationships with lifting.
	// For every relationship, lift both source and target to their parent system
	// (or person). Deduplicate and filter self-referential relationships.
	contextRelSeen := map[string]bool{}
	for _, r := range model.Model.Relationships {
		liftedSrc := r.Source
		liftedTgt := r.Target
		if parentSys, ok := elementToSystem[r.Source]; ok {
			liftedSrc = parentSys
		}
		if parentSys, ok := elementToSystem[r.Target]; ok {
			liftedTgt = parentSys
		}

		// Filter self-referential relationships (both endpoints in same system)
		if liftedSrc == liftedTgt {
			continue
		}

		// Deduplicate: keep only the first occurrence of each src->tgt pair
		key := liftedSrc + "->" + liftedTgt
		if contextRelSeen[key] {
			continue
		}
		contextRelSeen[key] = true

		contextView.Relationships = append(contextView.Relationships, ViewRelation{
			Source:      liftedSrc,
			Target:      liftedTgt,
			Description: r.Description,
		})
	}

	if err := saveView(scope, "system-context.json", contextView, format, model); err != nil {
		return viewCount, err
	}
	viewCount++

	// Container view
	containerView := &C4View{
		Level:       "container",
		Title:       fmt.Sprintf("Containers -- %s", model.Scope),
		Description: fmt.Sprintf("Container-level view of %s", model.Scope),
		Elements:    []string{},
		Relationships: []ViewRelation{},
	}

	for _, sys := range model.Model.Systems {
		for _, c := range sys.Containers {
			containerView.Elements = append(containerView.Elements, c.ID)
		}
	}
	// Add people to container view
	for _, p := range model.Model.People {
		containerView.Elements = append(containerView.Elements, p.ID)
	}
	// Fix 1: Add container-level relationships with lifting.
	// Lift component-level endpoints to their parent container when appropriate.
	containerRelSeen := map[string]bool{}
	for _, r := range model.Model.Relationships {
		liftedSrc := r.Source
		liftedTgt := r.Target
		if parentContainer, ok := elementToContainer[r.Source]; ok {
			liftedSrc = parentContainer
		}
		if parentContainer, ok := elementToContainer[r.Target]; ok {
			liftedTgt = parentContainer
		}

		// Filter self-referential (both endpoints in same container)
		if liftedSrc == liftedTgt {
			continue
		}

		// Deduplicate
		key := liftedSrc + "->" + liftedTgt
		if containerRelSeen[key] {
			continue
		}
		containerRelSeen[key] = true

		containerView.Relationships = append(containerView.Relationships, ViewRelation{
			Source:      liftedSrc,
			Target:      liftedTgt,
			Description: r.Description,
		})
	}

	if err := saveView(scope, "containers.json", containerView, format, model); err != nil {
		return viewCount, err
	}
	viewCount++

	// Component views (one per container)
	for _, sys := range model.Model.Systems {
		for _, c := range sys.Containers {
			if len(c.Components) == 0 {
				continue
			}

			compView := &C4View{
				Level:       "component",
				Title:       fmt.Sprintf("Components -- %s", c.Name),
				Description: fmt.Sprintf("Component-level view of %s", c.Name),
				Elements:    []string{},
				Relationships: []ViewRelation{},
			}

			for _, comp := range c.Components {
				compView.Elements = append(compView.Elements, comp.ID)
			}

			// Include relationships where source or target is a component in this container
			compIDs := map[string]bool{}
			for _, comp := range c.Components {
				compIDs[comp.ID] = true
			}
			for _, r := range model.Model.Relationships {
				if compIDs[r.Source] || compIDs[r.Target] {
					compView.Relationships = append(compView.Relationships, ViewRelation{
						Source:      r.Source,
						Target:      r.Target,
						Description: r.Description,
					})
				}
			}

			if err := saveComponentView(scope, c.ID, compView, format, model); err != nil {
				return viewCount, err
			}
			viewCount++
		}
	}

	return viewCount, nil
}

// --- LLM Refinement ---

// refineLLM is the legacy single-call refinement entry point.
// Delegates to refineModelParallel with default settings for backward compat.
func refineLLM(model *C4Model, llmModel, apiKey string) (*C4Model, error) {
	return refineModelParallel(model, "", llmModel, apiKey, 5, false)
}

// refineModelParallel refines the C4 model by sending each container to the
// LLM in parallel goroutines. Uses a worker pool with semaphore to limit
// concurrent API calls. Supports incremental refinement via content hash
// caching — containers whose components haven't changed since last
// refinement are served from cache.
func refineModelParallel(model *C4Model, scope, llmModel, apiKey string, maxConcurrency int, force bool) (*C4Model, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("ANTHROPIC_API_KEY not set")
	}
	if maxConcurrency < 1 {
		maxConcurrency = 1
	}

	// Load refine cache (empty if scope is "" or no cache exists)
	var cache *RefineCache
	if scope != "" && !force {
		cache = loadRefineCache(scope)
	} else {
		cache = &RefineCache{Entries: map[string]RefineCacheEntry{}}
	}

	// Deep clone the model for output
	refined := deepCloneModel(model)

	sem := make(chan struct{}, maxConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	cachedCount := 0
	refinedCount := 0

	// Build context: list of all container/system names for relationship naming
	var otherNames []string
	for _, sys := range model.Model.Systems {
		otherNames = append(otherNames, sys.Name)
		for _, cont := range sys.Containers {
			otherNames = append(otherNames, cont.Name)
		}
	}

	// Refine each container in parallel
	for sysIdx, sys := range model.Model.Systems {
		for contIdx, container := range sys.Containers {
			// Check cache
			hash := containerContentHash(container)
			if entry, ok := cache.Entries[container.ID]; ok && entry.ContentHash == hash && !force {
				mu.Lock()
				refined.Model.Systems[sysIdx].Containers[contIdx] = entry.Container
				cachedCount++
				mu.Unlock()
				continue
			}

			// Collect relationships involving this container's components
			compIDs := map[string]bool{container.ID: true}
			for _, comp := range container.Components {
				compIDs[comp.ID] = true
			}
			var contRels []Relationship
			for _, rel := range model.Model.Relationships {
				if compIDs[rel.Source] || compIDs[rel.Target] {
					contRels = append(contRels, rel)
				}
			}

			wg.Add(1)
			go func(sIdx, cIdx int, cont Container, rels []Relationship, h string) {
				defer wg.Done()
				sem <- struct{}{}        // acquire
				defer func() { <-sem }() // release

				result, err := refineContainer(cont, rels, otherNames, llmModel, apiKey)
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					return
				}

				mu.Lock()
				refined.Model.Systems[sIdx].Containers[cIdx] = *result
				refinedCount++
				// Update cache — use post-refine hash so subsequent runs match
				cache.Entries[cont.ID] = RefineCacheEntry{
					ContentHash: containerContentHash(*result),
					RefinedAt:   time.Now().UTC().Format(time.RFC3339),
					Container:   *result,
				}
				mu.Unlock()
			}(sysIdx, contIdx, container, contRels, hash)
		}
	}

	// Refine people + external systems in a separate call
	wg.Add(1)
	go func() {
		defer wg.Done()
		sem <- struct{}{}        // acquire
		defer func() { <-sem }() // release

		people, externals, err := refinePeopleAndExternals(model, otherNames, llmModel, apiKey)
		if err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
			return
		}

		mu.Lock()
		refined.Model.People = people
		// Update only external systems
		for i, sys := range refined.Model.Systems {
			if contains(sys.Tags, "external") {
				for _, ext := range externals {
					if ext.ID == sys.ID {
						refined.Model.Systems[i] = ext
						break
					}
				}
			}
		}
		mu.Unlock()
	}()

	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}

	// Preserve metadata
	refined.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	refined.Scope = model.Scope
	refined.SourcePath = model.SourcePath
	refined.Version = model.Version

	// Save refine cache
	if scope != "" {
		_ = saveRefineCache(scope, cache)
	}

	return refined, nil
}

// buildRefinePrompt builds the refinement prompt for a single container.
// Pure function: same inputs always produce the same output. Used by both
// the live refine path (refineContainer) and the agent-mode prepare path
// (cmdRefinePrepare) so both stay in exact lockstep.
func buildRefinePrompt(otherNames []string, cont *Container, rels []Relationship) string {
	contJSON, _ := json.MarshalIndent(cont, "", "  ")
	relsJSON, _ := json.MarshalIndent(rels, "", "  ")
	return fmt.Sprintf(`You are a software architect refining a single container from a C4 architecture model.

Refine this container and its components:
1. Improve names — make them human-readable, not path-based slugs
2. Write meaningful descriptions (1-2 sentences explaining purpose)
3. PRESERVE all existing technology fields — never clear auto-detected values
4. Only ADD technology if a component currently has an empty technology field
5. Merge over-granular components into logical groups where sensible
6. When merging, preserve the technology from the most specific component
7. Fix any incorrect tag assignments

Other containers/systems in this architecture (for context): %s

Relationships involving this container:
%s

Output ONLY the refined container as valid JSON matching this schema:
{"id":"...","name":"...","description":"...","technology":"...","tags":[...],"components":[{"id":"...","name":"...","description":"...","technology":"..."},...]}
Do NOT wrap in markdown code fences. Preserve all IDs unless merging.

Container to refine:
%s`, strings.Join(otherNames, ", "), string(relsJSON), string(contJSON))
}

// refineContainer sends a single container and its context to the LLM for refinement.
func refineContainer(cont Container, rels []Relationship, otherNames []string, llmModel, apiKey string) (*Container, error) {
	prompt := buildRefinePrompt(otherNames, &cont, rels)

	text, err := callClaudeAPI(prompt, llmModel, apiKey, 4096)
	if err != nil {
		return nil, err
	}

	var result Container
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		return nil, fmt.Errorf("failed to parse container refinement JSON: %w\nraw: %s", err, truncate(text, 200))
	}

	return &result, nil
}

// --- Agent Mode Structs ---

// PrepareContainerEntry is one entry in the prepare output — one per container needing refinement.
type PrepareContainerEntry struct {
	SystemID    string `json:"system_id"`
	ContainerID string `json:"container_id"`
	Name        string `json:"name"`
	Hash        string `json:"hash"`
	Prompt      string `json:"prompt"`
}

// PrepareDocument is the full JSON document emitted by --prepare.
type PrepareDocument struct {
	Scope      string                  `json:"scope"`
	PreparedAt string                  `json:"prepared_at"`
	Containers []PrepareContainerEntry `json:"containers"`
}

// RefinementEntry is one refined container in the accept input.
type RefinementEntry struct {
	ContainerID string    `json:"container_id"`
	Refined     Container `json:"refined"`
}

// AcceptDocument is the JSON document read from stdin by --accept.
type AcceptDocument struct {
	Scope       string            `json:"scope"`
	Refinements []RefinementEntry `json:"refinements"`
}

// --- Agent Mode Commands ---

// cmdRefinePrepare loads the model, iterates containers needing refinement
// (respecting the refine-cache), builds the per-container prompts identical
// to what the live refine sends to Claude, and emits a single pretty-printed
// JSON document to stdout. No API calls are made.
func cmdRefinePrepare(scope string) {
	model, err := loadModel(scope)
	if err != nil {
		fatal("No model found for scope %q. Run 'c4 scan' first. (%v)", scope, err)
	}

	cache := loadRefineCache(scope)

	// Build context: all container/system names (same as live refine)
	var otherNames []string
	for _, sys := range model.Model.Systems {
		otherNames = append(otherNames, sys.Name)
		for _, cont := range sys.Containers {
			otherNames = append(otherNames, cont.Name)
		}
	}

	var entries []PrepareContainerEntry
	for _, sys := range model.Model.Systems {
		for _, container := range sys.Containers {
			// Skip if cached (same logic as live refine lines 1826-1833)
			hash := containerContentHash(container)
			if entry, ok := cache.Entries[container.ID]; ok && entry.ContentHash == hash {
				continue
			}

			// Collect relationships involving this container (same as live refine)
			compIDs := map[string]bool{container.ID: true}
			for _, comp := range container.Components {
				compIDs[comp.ID] = true
			}
			var contRels []Relationship
			for _, rel := range model.Model.Relationships {
				if compIDs[rel.Source] || compIDs[rel.Target] {
					contRels = append(contRels, rel)
				}
			}

			prompt := buildRefinePrompt(otherNames, &container, contRels)
			entries = append(entries, PrepareContainerEntry{
				SystemID:    sys.ID,
				ContainerID: container.ID,
				Name:        container.Name,
				Hash:        hash,
				Prompt:      prompt,
			})
		}
	}

	doc := PrepareDocument{
		Scope:      scope,
		PreparedAt: time.Now().UTC().Format(time.RFC3339),
		Containers: entries,
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		fatal("Failed to encode prepare document: %v", err)
	}
}

// cmdRefineAccept reads a JSON document from stdin (compiled refinements),
// merges each refined container into the model, updates refine-cache.json,
// and saves model.json. No API calls are made.
func cmdRefineAccept(scope string) {
	var doc AcceptDocument
	dec := json.NewDecoder(os.Stdin)
	if err := dec.Decode(&doc); err != nil {
		fatal("Failed to decode accept document from stdin: %v", err)
	}

	model, err := loadModel(scope)
	if err != nil {
		fatal("No model found for scope %q. Run 'c4 scan' first. (%v)", scope, err)
	}

	cache := loadRefineCache(scope)
	updatedCount := 0

	for _, entry := range doc.Refinements {
		found := false
		for sysIdx := range model.Model.Systems {
			for cIdx := range model.Model.Systems[sysIdx].Containers {
				if model.Model.Systems[sysIdx].Containers[cIdx].ID == entry.ContainerID {
					model.Model.Systems[sysIdx].Containers[cIdx] = entry.Refined
					// Update cache — use post-refine hash so subsequent refine (API) skips it
					cache.Entries[entry.ContainerID] = RefineCacheEntry{
						ContentHash: containerContentHash(entry.Refined),
						RefinedAt:   time.Now().UTC().Format(time.RFC3339),
						Container:   entry.Refined,
					}
					updatedCount++
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			fmt.Fprintf(os.Stderr, "Warning: container %q not found in model, skipping\n", entry.ContainerID)
		}
	}

	if err := saveModel(scope, model); err != nil {
		fatal("Failed to save model: %v", err)
	}
	if err := saveRefineCache(scope, cache); err != nil {
		fatal("Failed to save refine cache: %v", err)
	}

	fmt.Printf("Accept complete: %d container(s) merged into model for scope %q\n", updatedCount, scope)
}

// refinePeopleAndExternals refines people and external systems in a single LLM call.
func refinePeopleAndExternals(model *C4Model, otherNames []string, llmModel, apiKey string) ([]Person, []System, error) {
	// Collect external systems
	var externals []System
	for _, sys := range model.Model.Systems {
		if contains(sys.Tags, "external") {
			externals = append(externals, sys)
		}
	}

	input := map[string]any{
		"people":           model.Model.People,
		"external_systems": externals,
	}
	inputJSON, _ := json.MarshalIndent(input, "", "  ")

	// Collect internal system names
	var internalNames []string
	for _, sys := range model.Model.Systems {
		if !contains(sys.Tags, "external") {
			internalNames = append(internalNames, sys.Name)
		}
	}

	prompt := fmt.Sprintf(`You are a software architect reviewing people and external systems in a C4 architecture model.

Internal systems in this architecture: %s
All containers/systems: %s

Tasks:
1. Add missing people (users, admins, operators) that interact with the system
2. Improve descriptions for existing people
3. Improve external system descriptions
4. Do NOT add new external systems — only improve existing ones

Output ONLY valid JSON matching this schema:
{"people":[{"id":"...","name":"...","description":"...","tags":[...]}],"external_systems":[{"id":"...","name":"...","description":"...","tags":["external"],"containers":[]}]}
Do NOT wrap in markdown code fences.

Current people and external systems:
%s`, strings.Join(internalNames, ", "), strings.Join(otherNames, ", "), string(inputJSON))

	text, err := callClaudeAPI(prompt, llmModel, apiKey, 4096)
	if err != nil {
		return model.Model.People, externals, err
	}

	var result struct {
		People          []Person `json:"people"`
		ExternalSystems []System `json:"external_systems"`
	}
	if err := json.Unmarshal([]byte(text), &result); err != nil {
		// On parse failure, return originals unchanged
		return model.Model.People, externals, nil
	}

	return result.People, result.ExternalSystems, nil
}

// callClaudeAPI sends a prompt to the Anthropic API and returns the text response.
func callClaudeAPI(prompt, llmModel, apiKey string, maxTokens int) (string, error) {
	body, _ := json.Marshal(map[string]any{
		"model":      llmModel,
		"max_tokens": maxTokens,
		"system":     "You are a software architecture expert. Output only valid JSON. No markdown fences. Preserve all technology fields from the input model. Never output empty technology strings when the input had a value.",
		"messages":   []map[string]string{{"role": "user", "content": prompt}},
	})

	req, err := http.NewRequest("POST", apiURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("anthropic-version", apiVersion)
	req.Header.Set("content-type", "application/json")

	client := &http.Client{Timeout: 180 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("API request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("API error %d: %s", resp.StatusCode, string(respBody))
	}

	var apiResp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return "", fmt.Errorf("failed to parse API response: %w", err)
	}

	if len(apiResp.Content) == 0 {
		return "", fmt.Errorf("empty API response")
	}

	text := apiResp.Content[0].Text
	text = strings.TrimPrefix(text, "```json")
	text = strings.TrimPrefix(text, "```")
	text = strings.TrimSuffix(text, "```")
	text = strings.TrimSpace(text)

	return text, nil
}

// deepCloneModel creates a deep copy of a C4Model via JSON round-trip.
func deepCloneModel(model *C4Model) *C4Model {
	data, err := json.Marshal(model)
	if err != nil {
		// Fallback: return a shallow copy (shouldn't happen for valid models)
		copy := *model
		return &copy
	}
	var clone C4Model
	if err := json.Unmarshal(data, &clone); err != nil {
		copy := *model
		return &copy
	}
	return &clone
}

// flagInt parses an integer flag from args, returning defaultVal if not found.
func flagInt(args []string, name string, defaultVal int) int {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			v, err := strconv.Atoi(args[i+1])
			if err == nil {
				return v
			}
		}
	}
	return defaultVal
}

// --- KB Linking ---

// WikiArticleMeta holds minimal info from a KB wiki article for linking.
type WikiArticleMeta struct {
	ID       string
	Title    string
	Summary  string
	Concepts []string
}

// loadWikiArticles reads wiki articles from the KB directory.
func loadWikiArticles(scope string) []WikiArticleMeta {
	dir := wikiDir(scope)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var articles []WikiArticleMeta
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}

		id := strings.TrimSuffix(e.Name(), ".md")
		article := WikiArticleMeta{ID: id, Title: id}

		text := string(data)
		if strings.HasPrefix(text, "---") {
			parts := strings.SplitN(text, "---", 3)
			if len(parts) >= 2 {
				var fm struct {
					Title    string   `json:"title"`
					Summary  string   `json:"summary"`
					Concepts []string `json:"concepts"`
				}
				if json.Unmarshal([]byte(parts[1]), &fm) == nil {
					article.Title = fm.Title
					article.Summary = fm.Summary
					article.Concepts = fm.Concepts
				}
			}
		}

		articles = append(articles, article)
	}

	return articles
}

// matchScore computes a simple similarity score between a C4 element and a wiki article.
func matchScore(elementID, elementName, elementDesc string, article WikiArticleMeta) float64 {
	score := 0.0

	// Exact ID match
	if elementID == article.ID {
		score += 10.0
	}

	// Name similarity
	elemWords := strings.Fields(strings.ToLower(elementName))
	titleWords := strings.Fields(strings.ToLower(article.Title))
	for _, ew := range elemWords {
		for _, tw := range titleWords {
			if ew == tw {
				score += 2.0
			}
		}
	}

	// Description vs summary overlap
	descWords := strings.Fields(strings.ToLower(elementDesc))
	summaryWords := strings.Fields(strings.ToLower(article.Summary))
	for _, dw := range descWords {
		if len(dw) < 3 {
			continue
		}
		for _, sw := range summaryWords {
			if dw == sw {
				score += 1.0
			}
		}
	}

	// Concept match
	for _, concept := range article.Concepts {
		cLower := strings.ToLower(concept)
		if strings.Contains(strings.ToLower(elementName), cLower) {
			score += 3.0
		}
		if strings.Contains(strings.ToLower(elementID), cLower) {
			score += 2.0
		}
	}

	return score
}

// linkKBArticles matches model elements to wiki articles and sets kb_article fields.
func linkKBArticles(model *C4Model, scope string) int {
	articles := loadWikiArticles(scope)
	if len(articles) == 0 {
		return 0
	}

	linked := 0
	threshold := 3.0 // minimum score to consider a match

	for si := range model.Model.Systems {
		for ci := range model.Model.Systems[si].Containers {
			c := &model.Model.Systems[si].Containers[ci]

			// Match container to article
			bestScore := 0.0
			bestArticle := ""
			for _, a := range articles {
				s := matchScore(c.ID, c.Name, c.Description, a)
				if s > bestScore && s >= threshold {
					bestScore = s
					bestArticle = a.ID
				}
			}
			if bestArticle != "" && c.KBArticle == "" {
				c.KBArticle = bestArticle
				linked++
			}

			// Match components to articles
			for ki := range c.Components {
				comp := &c.Components[ki]
				bestScore = 0.0
				bestArticle = ""
				for _, a := range articles {
					s := matchScore(comp.ID, comp.Name, comp.Description, a)
					if s > bestScore && s >= threshold {
						bestScore = s
						bestArticle = a.ID
					}
				}
				if bestArticle != "" && comp.KBArticle == "" {
					comp.KBArticle = bestArticle
					linked++
				}
			}
		}
	}

	return linked
}

// --- CLI Commands ---

// shouldSkipScan returns true when the on-disk model.json for scope carries
// authored:true and force is false. It is a pure, testable helper — it reads
// from disk but never writes.
func shouldSkipScan(scope string, force bool) bool {
	if force {
		return false
	}
	data, err := os.ReadFile(modelPath(scope))
	if err != nil {
		// Missing file — no authored model to protect.
		return false
	}
	var existing C4Model
	if err := json.Unmarshal(data, &existing); err != nil {
		// Corrupt file — proceed with normal scan.
		return false
	}
	return existing.Authored
}

func cmdScan(args []string) {
	if len(args) < 1 {
		fatal("Usage: c4 scan <path> [--scope NAME] [--json] [--force]")
	}

	path := args[0]
	scope := flagStr(args, "--scope", filepath.Base(path))
	jsonOut := flagBool(args, "--json")
	force := flagBool(args, "--force")

	if shouldSkipScan(scope, force) {
		fmt.Fprintf(os.Stderr, "c4 scan: scope %q is marked authored:true — skipping scan to preserve the hand-authored model (use --force to override).\n", scope)
		return
	}

	absPath, err := filepath.Abs(path)
	if err != nil {
		fatal("Invalid path: %s", path)
	}

	info, err := os.Stat(absPath)
	if err != nil || !info.IsDir() {
		fatal("Path is not a directory: %s", absPath)
	}

	ensureDirs(scope)
	cache := loadCache(scope)

	if !jsonOut {
		fmt.Printf("Scanning: %s (scope: %s)\n", absPath, scope)
	}

	result, changed, skipped := heuristicScan(absPath, cache)
	model := assembleModel(scope, absPath, result)

	if err := saveModel(scope, model); err != nil {
		fatal("Failed to save model: %v", err)
	}
	if err := saveCache(scope, cache); err != nil {
		fatal("Failed to save cache: %v", err)
	}

	// Count elements
	totalContainers := 0
	totalComponents := 0
	for _, sys := range model.Model.Systems {
		totalContainers += len(sys.Containers)
		for _, c := range sys.Containers {
			totalComponents += len(c.Components)
		}
	}

	if jsonOut {
		printJSON(map[string]any{
			"scope":         scope,
			"source_path":   absPath,
			"files_scanned": changed,
			"files_cached":  skipped,
			"systems":       len(model.Model.Systems),
			"containers":    totalContainers,
			"components":    totalComponents,
			"relationships": len(model.Model.Relationships),
		})
	} else {
		fmt.Printf("\nScan complete:\n")
		fmt.Printf("  Files:         %d scanned, %d cached (skipped)\n", changed, skipped)
		fmt.Printf("  Systems:       %d\n", len(model.Model.Systems))
		fmt.Printf("  Containers:    %d\n", totalContainers)
		fmt.Printf("  Components:    %d\n", totalComponents)
		fmt.Printf("  Relationships: %d\n", len(model.Model.Relationships))
		fmt.Printf("\nModel saved to: %s\n", modelPath(scope))
	}
}

func cmdRefine(args []string) {
	scope := flagStr(args, "--scope", "default")
	prepare := flagBool(args, "--prepare")
	accept := flagBool(args, "--accept")

	if prepare && accept {
		fatal("--prepare and --accept are mutually exclusive")
	}
	if prepare {
		cmdRefinePrepare(scope)
		return
	}
	if accept {
		cmdRefineAccept(scope)
		return
	}

	llmModel := flagStr(args, "--model", defaultModel)
	jsonOut := flagBool(args, "--json")
	force := flagBool(args, "--force")
	maxConcurrent := flagInt(args, "--max-concurrent", 5)
	apiKey := os.Getenv("ANTHROPIC_API_KEY")

	model, err := loadModel(scope)
	if err != nil {
		fatal("No model found for scope %q. Run 'c4 scan' first. (%v)", scope, err)
	}

	// Count containers and check cache for progress reporting
	totalContainers := 0
	cachedContainers := 0
	var cache *RefineCache
	if !force {
		cache = loadRefineCache(scope)
	} else {
		cache = &RefineCache{Entries: map[string]RefineCacheEntry{}}
	}
	for _, sys := range model.Model.Systems {
		for _, cont := range sys.Containers {
			totalContainers++
			hash := containerContentHash(cont)
			if entry, ok := cache.Entries[cont.ID]; ok && entry.ContentHash == hash && !force {
				cachedContainers++
			}
		}
	}
	toRefine := totalContainers - cachedContainers

	if !jsonOut {
		if force {
			fmt.Printf("Refining model for scope: %s (using %s, --force: bypassing cache)\n", scope, llmModel)
		} else {
			fmt.Printf("Refining model for scope: %s (using %s)\n", scope, llmModel)
		}
		fmt.Printf("Refining %d containers (%d cached, %d to refine)...\n", totalContainers, cachedContainers, toRefine)
	}

	start := time.Now()
	refined, err := refineModelParallel(model, scope, llmModel, apiKey, maxConcurrent, force)
	if err != nil {
		fatal("Refinement failed: %v", err)
	}
	durationMs := time.Since(start).Milliseconds()
	durationSec := float64(durationMs) / 1000.0

	if err := saveModel(scope, refined); err != nil {
		fatal("Failed to save refined model: %v", err)
	}

	if jsonOut {
		printJSON(map[string]any{
			"scope":              scope,
			"status":             "refined",
			"model":              llmModel,
			"people":             len(refined.Model.People),
			"systems":            len(refined.Model.Systems),
			"relationships":      len(refined.Model.Relationships),
			"cached_containers":  cachedContainers,
			"refined_containers": toRefine,
			"duration_ms":        durationMs,
		})
	} else {
		fmt.Printf("\nRefinement complete in %.1fs:\n", durationSec)
		fmt.Printf("  People:        %d\n", len(refined.Model.People))
		fmt.Printf("  Systems:       %d\n", len(refined.Model.Systems))
		fmt.Printf("  Relationships: %d\n", len(refined.Model.Relationships))
		fmt.Printf("  Cached:        %d containers\n", cachedContainers)
		fmt.Printf("  Refined:       %d containers\n", toRefine)
		fmt.Printf("\nModel saved to: %s\n", modelPath(scope))
	}
}

func cmdViews(args []string) {
	scope := flagStr(args, "--scope", "default")
	jsonOut := flagBool(args, "--json")
	format := flagStr(args, "--format", "json")

	if format != "json" && format != "mermaid" {
		fatal("--format must be 'json' or 'mermaid', got %q", format)
	}

	model, err := loadModel(scope)
	if err != nil {
		fatal("No model found for scope %q. Run 'c4 scan' first. (%v)", scope, err)
	}

	viewCount, err := generateViews(scope, model, format)
	if err != nil {
		fatal("Failed to generate views: %v", err)
	}

	if jsonOut {
		printJSON(map[string]any{
			"scope":  scope,
			"views":  viewCount,
			"path":   viewsDir(scope),
			"format": format,
		})
	} else {
		fmt.Printf("Generated %d views for scope: %s\n", viewCount, scope)
		fmt.Printf("Views saved to: %s\n", viewsDir(scope))
		if format == "mermaid" {
			fmt.Println("Format: mermaid (.md files)")
		}
	}
}

func cmdLink(args []string) {
	scope := flagStr(args, "--scope", "default")
	kbScope := flagStr(args, "--kb-scope", "")
	if kbScope == "" {
		kbScope = scope
	}
	jsonOut := flagBool(args, "--json")

	model, err := loadModel(scope)
	if err != nil {
		fatal("No model found for scope %q. Run 'c4 scan' first. (%v)", scope, err)
	}

	linked := linkKBArticles(model, kbScope)

	if err := saveModel(scope, model); err != nil {
		fatal("Failed to save model after linking: %v", err)
	}

	if jsonOut {
		printJSON(map[string]any{
			"scope":    scope,
			"kb_scope": kbScope,
			"linked":   linked,
		})
	} else {
		if linked == 0 {
			articles := loadWikiArticles(kbScope)
			if len(articles) == 0 {
				fmt.Printf("No KB wiki articles found for scope %q.\n", kbScope)
				fmt.Println("Run 'kb build' to create wiki articles first.")
			} else {
				fmt.Printf("No matches found (%d articles checked).\n", len(articles))
			}
		} else {
			fmt.Printf("Linked %d elements to KB articles.\n", linked)
			fmt.Printf("Model saved to: %s\n", modelPath(scope))
		}
	}
}

func cmdShow(args []string) {
	scope := flagStr(args, "--scope", "default")
	jsonOut := flagBool(args, "--json")

	model, err := loadModel(scope)
	if err != nil {
		fatal("No model found for scope %q. Run 'c4 scan' first. (%v)", scope, err)
	}

	if jsonOut {
		data, _ := json.MarshalIndent(model, "", "  ")
		fmt.Println(string(data))
		return
	}

	// Pretty-print the model
	fmt.Printf("C4 Model: %s\n", model.Scope)
	fmt.Printf("Generated: %s\n", model.GeneratedAt)
	fmt.Printf("Source: %s\n\n", model.SourcePath)

	if len(model.Model.People) > 0 {
		fmt.Println("People:")
		for _, p := range model.Model.People {
			fmt.Printf("  [%s] %s\n", p.ID, p.Name)
			fmt.Printf("    %s\n", p.Description)
		}
		fmt.Println()
	}

	fmt.Println("Systems:")
	for _, sys := range model.Model.Systems {
		tagStr := ""
		if len(sys.Tags) > 0 {
			tagStr = " (" + strings.Join(sys.Tags, ", ") + ")"
		}
		fmt.Printf("  [%s] %s%s\n", sys.ID, sys.Name, tagStr)
		fmt.Printf("    %s\n", sys.Description)

		for _, c := range sys.Containers {
			cTagStr := ""
			if len(c.Tags) > 0 {
				cTagStr = " [" + strings.Join(c.Tags, ", ") + "]"
			}
			fmt.Printf("    > [%s] %s (%s)%s\n", c.ID, c.Name, c.Technology, cTagStr)
			fmt.Printf("      %s\n", c.Description)
			if c.KBArticle != "" {
				fmt.Printf("      KB: %s\n", c.KBArticle)
			}

			for _, comp := range c.Components {
				fmt.Printf("      - [%s] %s (%s)\n", comp.ID, comp.Name, comp.Technology)
				if comp.KBArticle != "" {
					fmt.Printf("        KB: %s\n", comp.KBArticle)
				}
			}
		}
		fmt.Println()
	}

	if len(model.Model.Relationships) > 0 {
		fmt.Println("Relationships:")
		for _, r := range model.Model.Relationships {
			tech := ""
			if r.Technology != "" {
				tech = " [" + r.Technology + "]"
			}
			style := ""
			if r.Style != "" {
				style = " (" + r.Style + ")"
			}
			fmt.Printf("  %s -> %s: %s%s%s\n", r.Source, r.Target, r.Description, tech, style)
		}
	}
}

func cmdStats(args []string) {
	scope := flagStr(args, "--scope", "default")
	jsonOut := flagBool(args, "--json")

	model, err := loadModel(scope)
	if err != nil {
		fatal("No model found for scope %q. Run 'c4 scan' first. (%v)", scope, err)
	}

	totalContainers := 0
	totalComponents := 0
	internalSystems := 0
	externalSystems := 0
	tagCounts := map[string]int{}

	for _, sys := range model.Model.Systems {
		if contains(sys.Tags, "internal") {
			internalSystems++
		} else {
			externalSystems++
		}
		totalContainers += len(sys.Containers)
		for _, c := range sys.Containers {
			totalComponents += len(c.Components)
			for _, tag := range c.Tags {
				tagCounts[tag]++
			}
		}
	}

	// Count linked elements
	linkedCount := 0
	for _, sys := range model.Model.Systems {
		for _, c := range sys.Containers {
			if c.KBArticle != "" {
				linkedCount++
			}
			for _, comp := range c.Components {
				if comp.KBArticle != "" {
					linkedCount++
				}
			}
		}
	}

	// Count views
	viewFiles := 0
	if entries, err := os.ReadDir(viewsDir(scope)); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				viewFiles++
			}
		}
	}
	if entries, err := os.ReadDir(componentsDir(scope)); err == nil {
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".json") {
				viewFiles++
			}
		}
	}

	if jsonOut {
		printJSON(map[string]any{
			"scope":            scope,
			"source_path":      model.SourcePath,
			"generated_at":     model.GeneratedAt,
			"people":           len(model.Model.People),
			"systems_internal": internalSystems,
			"systems_external": externalSystems,
			"containers":       totalContainers,
			"components":       totalComponents,
			"relationships":    len(model.Model.Relationships),
			"kb_linked":        linkedCount,
			"views":            viewFiles,
			"tags":             tagCounts,
		})
	} else {
		fmt.Printf("C4 Model Statistics: %s\n\n", scope)
		fmt.Printf("  Source:         %s\n", model.SourcePath)
		fmt.Printf("  Generated:      %s\n", model.GeneratedAt)
		fmt.Printf("  People:         %d\n", len(model.Model.People))
		fmt.Printf("  Systems:        %d internal, %d external\n", internalSystems, externalSystems)
		fmt.Printf("  Containers:     %d\n", totalContainers)
		fmt.Printf("  Components:     %d\n", totalComponents)
		fmt.Printf("  Relationships:  %d\n", len(model.Model.Relationships))
		fmt.Printf("  KB linked:      %d\n", linkedCount)
		fmt.Printf("  Views:          %d\n", viewFiles)
		if len(tagCounts) > 0 {
			fmt.Printf("\n  Container tags:\n")
			for tag, count := range tagCounts {
				fmt.Printf("    %s: %d\n", tag, count)
			}
		}
	}
}

func cmdClear(args []string) {
	scope := flagStr(args, "--scope", "default")
	jsonOut := flagBool(args, "--json")

	c4Root := c4Dir(scope)
	os.RemoveAll(c4Root)
	ensureDirs(scope)

	if jsonOut {
		printJSON(map[string]any{"ok": true, "scope": scope})
	} else {
		fmt.Printf("Cleared C4 data for scope: %s\n", scope)
	}
}

// --- Helpers ---

func titleCase(s string) string {
	s = strings.ReplaceAll(s, "-", " ")
	s = strings.ReplaceAll(s, "_", " ")
	words := strings.Fields(s)
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}

func truncate(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

func printJSON(v any) {
	data, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(data))
}

// --- Flag Parsing (minimal, no deps) ---

func flagStr(args []string, name, defaultVal string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return defaultVal
}

func flagBool(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "Error: "+format+"\n", a...)
	os.Exit(1)
}

// --- Main ---

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "scan":
		cmdScan(args)
	case "refine":
		cmdRefine(args)
	case "views":
		cmdViews(args)
	case "link":
		cmdLink(args)
	case "show":
		cmdShow(args)
	case "stats":
		cmdStats(args)
	case "clear":
		cmdClear(args)
	case "version":
		fmt.Printf("c4 v%s\n", version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", cmd)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`c4 — C4 architecture diagram generator

Usage: c4 <command> [options]

Commands:
  scan <path>            Heuristic scan: parse code into draft C4 model
  refine                 LLM pass: Claude refines the draft model
  views                  Generate per-level view files from model
  link                   Cross-reference model with KB wiki articles
  show                   Print the current C4 model
  stats                  Show model statistics
  clear                  Delete generated C4 data

Global flags:
  --scope NAME           Knowledge scope (default: directory name or "default")
  --json                 Output as JSON (for machine consumption)
  --model MODEL          LLM model for refinement (default: claude-haiku-4-5-20251001)
  --force                Bypass refine cache, re-refine all containers
  --max-concurrent N     Max parallel API calls during refinement (default: 5)

Examples:
  c4 scan ./src/myapp --scope myapp
  c4 refine --scope myapp
  c4 views --scope myapp
  c4 link --scope myapp
  c4 show --scope myapp --json
  c4 stats --scope myapp
  c4 clear --scope myapp

Workflow:
  1. c4 scan <path>    Parse source code heuristically
  2. c4 refine          LLM improves names, descriptions, people
  3. c4 views           Generate level-specific view files
  4. c4 link            Connect elements to KB wiki articles

Storage:
  ~/.knowledge-base/{scope}/c4/model.json      Master model
  ~/.knowledge-base/{scope}/c4/views/           Level views
  ~/.knowledge-base/{scope}/c4/cache/           Content hash cache

Environment:
  ANTHROPIC_API_KEY      Required for 'refine' command
`)
}

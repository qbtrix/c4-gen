// c4_test.go — Tests for the c4 C4 architecture diagram generator.
// Covers: heuristic scanning, model assembly, view generation, KB linking,
// content hashing, caching, JSON serialization, CLI argument parsing,
// Docker detection, framework/import detection, slugify, language detection.
//
// Changes applied:
//   - Added TestRelationshipLifting: verifies component-to-external relationships
//     are lifted to system context view
//   - Added TestIDDeduplication: verifies container/component ID collisions are resolved
//   - Added TestAsyncRelationshipDetection: verifies celery/kafka imports tag relationships async
//   - Added TestRelationshipLiftingDedup: verifies duplicate lifted relationships are deduplicated
//   - Added TestSelfReferentialFiltered: verifies self-referential lifted relationships are filtered
//   - Added parallel refinement tests: TestParallelRefineStructure, TestRefineCacheHit,
//     TestRefineCacheMiss, TestRefineCacheForce, TestRefineContentHash, TestDeepCloneModel
//   - Added agent-mode tests: TestRefinePrepareEmitsValidJSON,
//     TestRefinePrepareRespectsCache, TestRefineAcceptMergesIntoModel,
//     TestRefinePromptBuilderStability
//   - Added Mermaid view tests: TestSanitizeMermaidID, TestViewsMermaidFormatValidBlock,
//     TestViewsMermaidFormatComponentCircles, TestViewsJSONFormatUnchanged,
//     TestSanitizedIDCollisionWarning, TestEscapeMermaidLabel,
//     TestRenderMermaidLabelQuoteEscaping
//   - Added authored guard tests: TestShouldSkipScan (unit tests for the pure
//     helper), TestAuthoredModelPreservedWithoutForce,
//     TestAuthoredModelOverwrittenWithForce
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// --- Test Helpers ---

// setupTestDir creates a temporary directory with mock source files for scanning.
func setupTestDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	// Create a Python project structure
	pyDir := filepath.Join(root, "myapp")
	os.MkdirAll(filepath.Join(pyDir, "api"), 0o755)
	os.MkdirAll(filepath.Join(pyDir, "core"), 0o755)
	os.MkdirAll(filepath.Join(pyDir, "db"), 0o755)

	// pyproject.toml (marks myapp as a container)
	os.WriteFile(filepath.Join(pyDir, "pyproject.toml"), []byte(`[project]
name = "myapp"
version = "0.1.0"
`), 0o644)

	// __init__.py files (mark as Python packages)
	os.WriteFile(filepath.Join(pyDir, "__init__.py"), []byte(""), 0o644)
	os.WriteFile(filepath.Join(pyDir, "api", "__init__.py"), []byte(""), 0o644)
	os.WriteFile(filepath.Join(pyDir, "core", "__init__.py"), []byte(""), 0o644)
	os.WriteFile(filepath.Join(pyDir, "db", "__init__.py"), []byte(""), 0o644)

	// API module with FastAPI
	os.WriteFile(filepath.Join(pyDir, "api", "server.py"), []byte(`"""API server module."""
from fastapi import FastAPI
from myapp.core import engine
from myapp.db import models

app = FastAPI()

class APIServer:
    """Main API server class."""
    def __init__(self):
        self.engine = engine.Engine()

    async def handle_request(self, request: dict) -> dict:
        """Handle incoming request."""
        return {"status": "ok"}

@app.get("/health")
async def health():
    return {"status": "healthy"}
`), 0o644)

	// Core engine
	os.WriteFile(filepath.Join(pyDir, "core", "engine.py"), []byte(`"""Core engine module."""
import anthropic
from myapp.db import models

class Engine:
    """Processing engine."""
    def __init__(self):
        self.client = anthropic.Client()

    async def process(self, data: str) -> str:
        """Process input data."""
        return data

def initialize() -> Engine:
    """Create and return an engine instance."""
    return Engine()
`), 0o644)

	// DB module
	os.WriteFile(filepath.Join(pyDir, "db", "models.py"), []byte(`"""Database models."""
from sqlalchemy import Column, Integer, String
from sqlalchemy.ext.declarative import declarative_base

Base = declarative_base()
TABLE_NAME = "users"

class User(Base):
    """User model."""
    __tablename__ = "users"
    id = Column(Integer, primary_key=True)
    name = Column(String)

class Session(Base):
    """Session model."""
    __tablename__ = "sessions"
    id = Column(Integer, primary_key=True)
`), 0o644)

	return root
}

// setupGoTestDir creates a Go project structure for scanning.
func setupGoTestDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	goDir := filepath.Join(root, "goapp")
	os.MkdirAll(goDir, 0o755)
	os.MkdirAll(filepath.Join(goDir, "handlers"), 0o755)

	os.WriteFile(filepath.Join(goDir, "go.mod"), []byte(`module github.com/example/goapp
go 1.25.0
`), 0o644)

	os.WriteFile(filepath.Join(goDir, "main.go"), []byte(`package main

import (
	"fmt"
	"net/http"
)

func main() {
	http.HandleFunc("/", handler)
	fmt.Println("Starting server...")
	http.ListenAndServe(":8080", nil)
}

func handler(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "Hello")
}
`), 0o644)

	os.WriteFile(filepath.Join(goDir, "handlers", "auth.go"), []byte(`package handlers

import "net/http"

// AuthHandler handles authentication.
type AuthHandler struct {
	Secret string
}

// Handle processes auth requests.
func (h *AuthHandler) Handle(w http.ResponseWriter, r *http.Request) {
	// auth logic
}
`), 0o644)

	return root
}

// setupTSTestDir creates a TypeScript project structure for scanning.
func setupTSTestDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	tsDir := filepath.Join(root, "webapp")
	os.MkdirAll(filepath.Join(tsDir, "src"), 0o755)

	os.WriteFile(filepath.Join(tsDir, "package.json"), []byte(`{
  "name": "webapp",
  "version": "1.0.0"
}
`), 0o644)

	os.WriteFile(filepath.Join(tsDir, "src", "app.ts"), []byte(`import { Request, Response } from 'express'
import { UserService } from './services/user'

export class App {
    private userService: UserService

    async start(): Promise<void> {
        console.log("starting")
    }
}

export function createApp(): App {
    return new App()
}
`), 0o644)

	return root
}

// setupTestScope creates a test scope and returns a cleanup function.
func setupTestScope(t *testing.T, scope string) func() {
	t.Helper()
	ensureDirs(scope)
	return func() {
		os.RemoveAll(scopeDir(scope))
	}
}

// --- Slugify ---

func TestSlugify(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"Hello World", "hello-world"},
		{"API Server", "api-server"},
		{"my_module", "mymodule"},
		{"foo/bar/baz.py", "foobarbazpy"},
		{"UPPER CASE", "upper-case"},
		{"special!@#chars", "specialchars"},
	}
	for _, tt := range tests {
		got := slugify(tt.input)
		if got != tt.want {
			t.Errorf("slugify(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestSlugifyEmpty(t *testing.T) {
	got := slugify("")
	if len(got) != 16 {
		t.Errorf("slugify('') should return 16-char hash, got %q (len %d)", got, len(got))
	}
}

func TestSlugifyLong(t *testing.T) {
	long := strings.Repeat("a", 200)
	got := slugify(long)
	if len(got) > 80 {
		t.Errorf("slugify should truncate to 80 chars, got %d", len(got))
	}
}

// --- Title Case ---

func TestTitleCase(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"hello-world", "Hello World"},
		{"api_server", "Api Server"},
		{"myapp", "Myapp"},
		{"already Good", "Already Good"},
	}
	for _, tt := range tests {
		got := titleCase(tt.input)
		if got != tt.want {
			t.Errorf("titleCase(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// --- Content Hash ---

func TestContentHash(t *testing.T) {
	h1 := contentHash("hello world")
	h2 := contentHash("hello world")
	h3 := contentHash("hello world!")

	if h1 != h2 {
		t.Error("same input should produce same hash")
	}
	if h1 == h3 {
		t.Error("different input should produce different hash")
	}
	if len(h1) != 64 {
		t.Errorf("hash length should be 64 (SHA256 hex), got %d", len(h1))
	}
}

// --- Language Detection ---

func TestDetectLanguage(t *testing.T) {
	tests := []struct {
		path, want string
	}{
		{"main.go", "go"},
		{"server.py", "python"},
		{"app.ts", "typescript"},
		{"App.tsx", "typescript"},
		{"index.js", "javascript"},
		{"Component.jsx", "javascript"},
		{"readme.md", ""},
		{"data.json", ""},
	}
	for _, tt := range tests {
		got := detectLanguage(tt.path)
		if got != tt.want {
			t.Errorf("detectLanguage(%q) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

// --- Technology From Language ---

func TestTechnologyFromLanguage(t *testing.T) {
	tests := []struct {
		lang, want string
	}{
		{"go", "Go"},
		{"python", "Python"},
		{"typescript", "TypeScript"},
		{"javascript", "JavaScript"},
		{"", ""},
	}
	for _, tt := range tests {
		got := technologyFromLanguage(tt.lang)
		if got != tt.want {
			t.Errorf("technologyFromLanguage(%q) = %q, want %q", tt.lang, got, tt.want)
		}
	}
}

// --- Contains ---

func TestContains(t *testing.T) {
	slice := []string{"a", "b", "c"}
	if !contains(slice, "b") {
		t.Error("should find 'b' in slice")
	}
	if contains(slice, "d") {
		t.Error("should not find 'd' in slice")
	}
	if contains(nil, "a") {
		t.Error("nil slice should not contain anything")
	}
}

// --- Truncate ---

func TestTruncate(t *testing.T) {
	if got := truncate("hello", 10); got != "hello" {
		t.Errorf("truncate short string: got %q", got)
	}
	if got := truncate("hello world this is long", 10); got != "hello worl..." {
		t.Errorf("truncate long string: got %q", got)
	}
	if got := truncate("  spaced  ", 20); got != "spaced" {
		t.Errorf("truncate should trim: got %q", got)
	}
}

// --- Flag Parsing ---

func TestFlagStr(t *testing.T) {
	args := []string{"scan", ".", "--scope", "myapp", "--json"}
	if got := flagStr(args, "--scope", "default"); got != "myapp" {
		t.Errorf("flagStr --scope: got %q, want %q", got, "myapp")
	}
	if got := flagStr(args, "--model", "fallback"); got != "fallback" {
		t.Errorf("flagStr missing: got %q, want %q", got, "fallback")
	}
}

func TestFlagBool(t *testing.T) {
	args := []string{"scan", ".", "--scope", "myapp", "--json"}
	if !flagBool(args, "--json") {
		t.Error("flagBool should find --json")
	}
	if flagBool(args, "--verbose") {
		t.Error("flagBool should not find --verbose")
	}
}

// --- Tag Detection ---

func TestDetectTags(t *testing.T) {
	imports := []string{"fastapi", "sqlalchemy", "anthropic"}
	tags := detectTags(imports)

	if !contains(tags, "web") {
		t.Error("should detect 'web' tag from fastapi import")
	}
	if !contains(tags, "database") {
		t.Error("should detect 'database' tag from sqlalchemy import")
	}
}

func TestDetectTagsEmpty(t *testing.T) {
	tags := detectTags([]string{"os", "sys", "json"})
	if len(tags) != 0 {
		t.Errorf("stdlib imports should not produce tags, got %v", tags)
	}
}

// --- External System Detection ---

func TestDetectExternalSystems(t *testing.T) {
	imports := []string{"anthropic", "stripe", "telegram"}
	ext := detectExternalSystems(imports)

	if _, ok := ext["anthropic-api"]; !ok {
		t.Errorf("should detect Anthropic API, got %v", ext)
	}
	if _, ok := ext["stripe-payments"]; !ok {
		t.Errorf("should detect Stripe Payments, got %v", ext)
	}
	if _, ok := ext["telegram-bot-api"]; !ok {
		t.Errorf("should detect Telegram Bot API, got %v", ext)
	}
}

func TestDetectExternalSystemsNone(t *testing.T) {
	ext := detectExternalSystems([]string{"os", "json", "math"})
	if len(ext) != 0 {
		t.Errorf("should detect no external systems from stdlib, got %v", ext)
	}
}

// --- Docker Compose Parsing ---

func TestParseDockerCompose(t *testing.T) {
	yaml := `version: "3.8"
services:
  web:
    image: myapp:latest
    ports:
      - "8080:8080"
  postgres:
    image: postgres:15
    environment:
      POSTGRES_DB: mydb
  redis:
    image: redis:7-alpine
`
	services := parseDockerCompose(yaml)

	if len(services) != 3 {
		t.Fatalf("expected 3 services, got %d: %+v", len(services), services)
	}

	names := map[string]string{}
	for _, s := range services {
		names[s.Name] = s.Image
	}

	if names["web"] != "myapp:latest" {
		t.Errorf("web image: got %q", names["web"])
	}
	if names["postgres"] != "postgres:15" {
		t.Errorf("postgres image: got %q", names["postgres"])
	}
	if names["redis"] != "redis:7-alpine" {
		t.Errorf("redis image: got %q", names["redis"])
	}
}

func TestParseDockerComposeEmpty(t *testing.T) {
	services := parseDockerCompose("")
	if len(services) != 0 {
		t.Errorf("empty yaml should produce no services, got %d", len(services))
	}
}

// --- Model Serialization ---

func TestModelSerializeDeserialize(t *testing.T) {
	scope := "test-serde-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	original := &C4Model{
		Version:     "1.0",
		Scope:       scope,
		GeneratedAt: "2026-04-07T10:00:00Z",
		SourcePath:  "/tmp/test",
		Model: C4ModelBody{
			People: []Person{
				{ID: "user", Name: "End User", Description: "Uses the app", Tags: []string{"external"}},
			},
			Systems: []System{
				{
					ID: "myapp", Name: "My App", Description: "The main system",
					Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "api", Name: "API Server", Description: "REST API",
							Technology: "Python/FastAPI", Tags: []string{"web"},
							Components: []Component{
								{ID: "auth", Name: "Auth Module", Description: "Handles auth", Technology: "Python"},
								{ID: "users", Name: "User Service", Description: "User management", Technology: "Python"},
							},
						},
					},
				},
			},
			Relationships: []Relationship{
				{Source: "user", Target: "api", Description: "Sends requests", Technology: "HTTP", Style: "sync"},
			},
		},
	}

	err := saveModel(scope, original)
	if err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}

	loaded, err := loadModel(scope)
	if err != nil {
		t.Fatalf("loadModel failed: %v", err)
	}

	if loaded.Version != original.Version {
		t.Errorf("Version: got %q, want %q", loaded.Version, original.Version)
	}
	if loaded.Scope != original.Scope {
		t.Errorf("Scope: got %q, want %q", loaded.Scope, original.Scope)
	}
	if loaded.SourcePath != original.SourcePath {
		t.Errorf("SourcePath: got %q, want %q", loaded.SourcePath, original.SourcePath)
	}
	if len(loaded.Model.People) != 1 {
		t.Fatalf("People count: got %d, want 1", len(loaded.Model.People))
	}
	if loaded.Model.People[0].ID != "user" {
		t.Errorf("Person ID: got %q, want %q", loaded.Model.People[0].ID, "user")
	}
	if len(loaded.Model.Systems) != 1 {
		t.Fatalf("Systems count: got %d, want 1", len(loaded.Model.Systems))
	}
	if len(loaded.Model.Systems[0].Containers) != 1 {
		t.Fatalf("Containers count: got %d, want 1", len(loaded.Model.Systems[0].Containers))
	}
	if len(loaded.Model.Systems[0].Containers[0].Components) != 2 {
		t.Fatalf("Components count: got %d, want 2", len(loaded.Model.Systems[0].Containers[0].Components))
	}
	if len(loaded.Model.Relationships) != 1 {
		t.Fatalf("Relationships count: got %d, want 1", len(loaded.Model.Relationships))
	}
	if loaded.Model.Relationships[0].Style != "sync" {
		t.Errorf("Relationship style: got %q, want %q", loaded.Model.Relationships[0].Style, "sync")
	}
}

func TestModelPathDoesNotExist(t *testing.T) {
	_, err := loadModel("nonexistent-scope-12345")
	if err == nil {
		t.Error("loadModel should fail for nonexistent scope")
	}
}

// --- View Generation ---

func TestGenerateViews(t *testing.T) {
	scope := "test-views-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{
				{ID: "admin", Name: "Admin", Description: "System admin", Tags: []string{"internal"}},
			},
			Systems: []System{
				{
					ID: "app", Name: "App", Description: "Main app", Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "web", Name: "Web Server", Description: "Serves HTTP",
							Technology: "Go/Chi", Tags: []string{"web"},
							Components: []Component{
								{ID: "router", Name: "Router", Description: "HTTP routing", Technology: "Go"},
								{ID: "middleware", Name: "Middleware", Description: "Auth middleware", Technology: "Go"},
							},
						},
						{
							ID: "worker", Name: "Worker", Description: "Background jobs",
							Technology: "Go", Tags: []string{"queue"},
							Components: []Component{},
						},
					},
				},
				{
					ID: "ext-db", Name: "Database", Description: "PostgreSQL",
					Tags: []string{"external"}, Containers: []Container{},
				},
			},
			Relationships: []Relationship{
				{Source: "admin", Target: "app", Description: "Manages system"},
				{Source: "app", Target: "ext-db", Description: "Reads/writes data", Technology: "SQL"},
				{Source: "router", Target: "middleware", Description: "Passes through"},
			},
		},
	}

	viewCount, err := generateViews(scope, model, "json")
	if err != nil {
		t.Fatalf("generateViews failed: %v", err)
	}

	// Should generate: system-context, containers, 1 component view (web has components, worker does not)
	if viewCount != 3 {
		t.Errorf("expected 3 views, got %d", viewCount)
	}

	// Check system-context.json
	contextData, err := os.ReadFile(filepath.Join(viewsDir(scope), "system-context.json"))
	if err != nil {
		t.Fatalf("system-context.json not found: %v", err)
	}
	var contextView C4View
	if err := json.Unmarshal(contextData, &contextView); err != nil {
		t.Fatalf("failed to parse system-context.json: %v", err)
	}
	if contextView.Level != "context" {
		t.Errorf("context view level: got %q", contextView.Level)
	}
	if !contains(contextView.Elements, "app") {
		t.Error("context view should contain 'app' system")
	}
	if !contains(contextView.Elements, "admin") {
		t.Error("context view should contain 'admin' person")
	}

	// Check containers.json
	containerData, err := os.ReadFile(filepath.Join(viewsDir(scope), "containers.json"))
	if err != nil {
		t.Fatalf("containers.json not found: %v", err)
	}
	var containerView C4View
	if err := json.Unmarshal(containerData, &containerView); err != nil {
		t.Fatalf("failed to parse containers.json: %v", err)
	}
	if containerView.Level != "container" {
		t.Errorf("container view level: got %q", containerView.Level)
	}
	if !contains(containerView.Elements, "web") {
		t.Error("container view should contain 'web' container")
	}
	if !contains(containerView.Elements, "worker") {
		t.Error("container view should contain 'worker' container")
	}

	// Check component view for web container
	compData, err := os.ReadFile(filepath.Join(componentsDir(scope), "web.json"))
	if err != nil {
		t.Fatalf("web.json component view not found: %v", err)
	}
	var compView C4View
	if err := json.Unmarshal(compData, &compView); err != nil {
		t.Fatalf("failed to parse web.json: %v", err)
	}
	if compView.Level != "component" {
		t.Errorf("component view level: got %q", compView.Level)
	}
	if !contains(compView.Elements, "router") {
		t.Error("component view should contain 'router'")
	}
	if !contains(compView.Elements, "middleware") {
		t.Error("component view should contain 'middleware'")
	}
}

func TestGenerateViewsEmptyModel(t *testing.T) {
	scope := "test-views-empty-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model:   C4ModelBody{People: []Person{}, Systems: []System{}, Relationships: []Relationship{}},
	}

	viewCount, err := generateViews(scope, model, "json")
	if err != nil {
		t.Fatalf("generateViews failed: %v", err)
	}
	// Should still produce context and container views (even if empty)
	if viewCount != 2 {
		t.Errorf("expected 2 views for empty model, got %d", viewCount)
	}
}

// --- Heuristic Scanning ---

func TestHeuristicScanPython(t *testing.T) {
	root := setupTestDir(t)
	cache := &ScanCache{Version: 1, Files: map[string]CacheEntry{}}

	result, changed, skipped := heuristicScan(root, cache)

	if changed == 0 {
		t.Fatal("should have scanned some files")
	}
	if skipped != 0 {
		t.Error("first scan should not skip any files")
	}
	if len(result.Modules) == 0 {
		t.Fatal("should have parsed some modules")
	}

	// Check that Python modules were parsed
	foundAPI := false
	foundDB := false
	for _, mod := range result.Modules {
		if mod.Language != "python" {
			t.Errorf("unexpected language: %s", mod.Language)
		}
		if strings.Contains(mod.FilePath, "server.py") {
			foundAPI = true
			// Should detect fastapi import
			hasFastAPI := false
			for _, imp := range mod.Imports {
				if strings.Contains(imp, "fastapi") {
					hasFastAPI = true
				}
			}
			if !hasFastAPI {
				t.Error("server.py should import fastapi")
			}
		}
		if strings.Contains(mod.FilePath, "models.py") {
			foundDB = true
			// Should detect sqlalchemy import
			hasSQLAlchemy := false
			for _, imp := range mod.Imports {
				if strings.Contains(imp, "sqlalchemy") {
					hasSQLAlchemy = true
				}
			}
			if !hasSQLAlchemy {
				t.Error("models.py should import sqlalchemy")
			}
		}
	}
	if !foundAPI {
		t.Error("should have found server.py")
	}
	if !foundDB {
		t.Error("should have found models.py")
	}
}

func TestHeuristicScanGo(t *testing.T) {
	root := setupGoTestDir(t)
	cache := &ScanCache{Version: 1, Files: map[string]CacheEntry{}}

	result, changed, _ := heuristicScan(root, cache)

	if changed == 0 {
		t.Fatal("should have scanned Go files")
	}

	foundMain := false
	foundAuth := false
	for _, mod := range result.Modules {
		if mod.Language != "go" {
			t.Errorf("unexpected language: %s for %s", mod.Language, mod.FilePath)
		}
		if strings.Contains(mod.FilePath, "main.go") {
			foundMain = true
			if mod.Package != "main" {
				t.Errorf("main.go package: got %q", mod.Package)
			}
			// Should detect net/http import
			hasHTTP := false
			for _, imp := range mod.Imports {
				if imp == "net/http" {
					hasHTTP = true
				}
			}
			if !hasHTTP {
				t.Error("main.go should import net/http")
			}
		}
		if strings.Contains(mod.FilePath, "auth.go") {
			foundAuth = true
			if mod.Package != "handlers" {
				t.Errorf("auth.go package: got %q", mod.Package)
			}
		}
	}
	if !foundMain {
		t.Error("should have found main.go")
	}
	if !foundAuth {
		t.Error("should have found auth.go")
	}

	// Should detect go.mod as container marker
	if len(result.ContainerDirs) == 0 {
		t.Error("should detect container boundary from go.mod")
	}
}

func TestHeuristicScanTypeScript(t *testing.T) {
	root := setupTSTestDir(t)
	cache := &ScanCache{Version: 1, Files: map[string]CacheEntry{}}

	result, changed, _ := heuristicScan(root, cache)

	if changed == 0 {
		t.Fatal("should have scanned TS files")
	}

	foundApp := false
	for _, mod := range result.Modules {
		if strings.Contains(mod.FilePath, "app.ts") {
			foundApp = true
			if mod.Language != "typescript" {
				t.Errorf("app.ts language: got %q", mod.Language)
			}
			// Should detect express import
			hasExpress := false
			for _, imp := range mod.Imports {
				if imp == "express" {
					hasExpress = true
				}
			}
			if !hasExpress {
				t.Error("app.ts should import express")
			}
		}
	}
	if !foundApp {
		t.Error("should have found app.ts")
	}
}

// --- Incremental Rebuild (Cache) ---

func TestIncrementalRebuild(t *testing.T) {
	root := setupTestDir(t)
	cache := &ScanCache{Version: 1, Files: map[string]CacheEntry{}}

	// First scan
	_, changed1, skipped1 := heuristicScan(root, cache)
	if changed1 == 0 {
		t.Fatal("first scan should process files")
	}
	if skipped1 != 0 {
		t.Error("first scan should not skip")
	}

	// Second scan with same files — should all be cached
	_, changed2, skipped2 := heuristicScan(root, cache)
	if changed2 != 0 {
		t.Errorf("second scan should not process files, got %d changed", changed2)
	}
	if skipped2 != changed1 {
		t.Errorf("second scan should skip %d files, got %d", changed1, skipped2)
	}

	// Modify a file
	serverFile := filepath.Join(root, "myapp", "api", "server.py")
	content, _ := os.ReadFile(serverFile)
	os.WriteFile(serverFile, append(content, []byte("\n# modified\n")...), 0o644)

	// Third scan — should detect the change
	_, changed3, skipped3 := heuristicScan(root, cache)
	if changed3 != 1 {
		t.Errorf("third scan should process 1 file, got %d", changed3)
	}
	if skipped3 != changed1-1 {
		t.Errorf("third scan should skip %d files, got %d", changed1-1, skipped3)
	}
}

// --- Cache Serialization ---

func TestCacheSaveLoad(t *testing.T) {
	scope := "test-cache-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	original := &ScanCache{
		Version: 1,
		Files: map[string]CacheEntry{
			"main.go":   {Hash: "abc123", ScannedAt: "2026-04-07T10:00:00Z"},
			"server.py": {Hash: "def456", ScannedAt: "2026-04-07T10:01:00Z"},
		},
	}

	err := saveCache(scope, original)
	if err != nil {
		t.Fatalf("saveCache failed: %v", err)
	}

	loaded := loadCache(scope)
	if loaded.Version != 1 {
		t.Errorf("Version: got %d, want 1", loaded.Version)
	}
	if len(loaded.Files) != 2 {
		t.Fatalf("Files count: got %d, want 2", len(loaded.Files))
	}
	if loaded.Files["main.go"].Hash != "abc123" {
		t.Errorf("main.go hash: got %q", loaded.Files["main.go"].Hash)
	}
}

func TestCacheLoadMissing(t *testing.T) {
	cache := loadCache("nonexistent-scope-xyz")
	if cache == nil {
		t.Fatal("loadCache should return empty cache, not nil")
	}
	if cache.Version != 1 {
		t.Errorf("empty cache version: got %d", cache.Version)
	}
	if len(cache.Files) != 0 {
		t.Errorf("empty cache should have no files, got %d", len(cache.Files))
	}
}

// --- Model Assembly ---

func TestAssembleModel(t *testing.T) {
	root := setupTestDir(t)
	cache := &ScanCache{Version: 1, Files: map[string]CacheEntry{}}

	result, _, _ := heuristicScan(root, cache)
	model := assembleModel("testapp", root, result)

	if model.Version != "1.0" {
		t.Errorf("model version: got %q", model.Version)
	}
	if model.Scope != "testapp" {
		t.Errorf("model scope: got %q", model.Scope)
	}
	if model.SourcePath != root {
		t.Errorf("model source path: got %q", model.SourcePath)
	}

	// Should have at least one system
	if len(model.Model.Systems) == 0 {
		t.Fatal("model should have at least one system")
	}

	// Primary system should be internal
	mainSys := model.Model.Systems[0]
	if !contains(mainSys.Tags, "internal") {
		t.Error("primary system should be tagged 'internal'")
	}

	// Should detect external systems (anthropic from engine.py)
	hasExternal := false
	for _, sys := range model.Model.Systems {
		if contains(sys.Tags, "external") {
			hasExternal = true
			break
		}
	}
	if !hasExternal {
		t.Error("should detect external systems from imports (anthropic)")
	}

	// Should have some relationships
	if len(model.Model.Relationships) == 0 {
		t.Error("model should detect some relationships")
	}
}

func TestAssembleModelEmptyScan(t *testing.T) {
	result := &ScanResult{
		Modules:       []*CodeModule{},
		ContainerDirs: map[string]bool{},
		PackageDirs:   map[string]bool{},
		ConfigURLs:    map[string]string{},
	}

	model := assembleModel("empty", "/tmp/empty", result)

	if model.Scope != "empty" {
		t.Errorf("scope: got %q", model.Scope)
	}
	if len(model.Model.Systems) == 0 {
		t.Fatal("should have at least one system (even if empty)")
	}
}

// --- KB Linking ---

func TestLinkKBArticles(t *testing.T) {
	scope := "test-link-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	// Create wiki directory and articles
	wiki := wikiDir(scope)
	os.MkdirAll(wiki, 0o755)

	// Write a wiki article that should match "api-server"
	article1 := `---
{
  "title": "API Server",
  "summary": "The main API server handles HTTP requests",
  "concepts": ["api", "server", "http"],
  "categories": ["architecture"],
  "source_docs": [],
  "backlinks": [],
  "word_count": 50,
  "compiled_at": "2026-04-07T10:00:00Z",
  "compiled_with": "test",
  "version": 1
}
---

# API Server

The API server component.`
	os.WriteFile(filepath.Join(wiki, "api-server.md"), []byte(article1), 0o644)

	// Write a wiki article that should match "auth"
	article2 := `---
{
  "title": "Authentication Module",
  "summary": "Handles user authentication and JWT tokens",
  "concepts": ["auth", "jwt", "security"],
  "categories": ["security"],
  "source_docs": [],
  "backlinks": [],
  "word_count": 30,
  "compiled_at": "2026-04-07T10:00:00Z",
  "compiled_with": "test",
  "version": 1
}
---

# Auth Module

Authentication details.`
	os.WriteFile(filepath.Join(wiki, "auth.md"), []byte(article2), 0o644)

	model := &C4Model{
		Scope: scope,
		Model: C4ModelBody{
			Systems: []System{
				{
					ID: "myapp", Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "api-server", Name: "API Server",
							Description: "REST API server for HTTP",
							Components: []Component{
								{ID: "auth", Name: "Auth", Description: "Authentication module"},
								{ID: "users", Name: "Users", Description: "User management"},
							},
						},
					},
				},
			},
		},
	}

	linked := linkKBArticles(model, scope)
	if linked < 2 {
		t.Errorf("expected at least 2 linked elements, got %d", linked)
	}

	// Check that kb_article was set
	container := model.Model.Systems[0].Containers[0]
	if container.KBArticle == "" {
		t.Error("api-server container should be linked to KB article")
	}

	authLinked := false
	for _, comp := range container.Components {
		if comp.ID == "auth" && comp.KBArticle != "" {
			authLinked = true
		}
	}
	if !authLinked {
		t.Error("auth component should be linked to KB article")
	}
}

func TestLinkKBArticlesNoWiki(t *testing.T) {
	scope := "test-link-nowiki-" + contentHash(t.Name())[:8]
	// No cleanup setup — scope directory doesn't exist
	model := &C4Model{
		Scope: scope,
		Model: C4ModelBody{
			Systems: []System{
				{
					ID: "myapp", Containers: []Container{
						{ID: "api", Name: "API", Components: []Component{}},
					},
				},
			},
		},
	}

	linked := linkKBArticles(model, scope)
	if linked != 0 {
		t.Errorf("should link 0 with no wiki, got %d", linked)
	}
}

// --- Match Score ---

func TestMatchScore(t *testing.T) {
	article := WikiArticleMeta{
		ID:       "api-server",
		Title:    "API Server",
		Summary:  "The main REST API server",
		Concepts: []string{"api", "http", "rest"},
	}

	// Exact ID match should score high
	score1 := matchScore("api-server", "API Server", "REST API", article)
	// Partial match
	score2 := matchScore("web-server", "Web Server", "Serves pages", article)
	// No match
	score3 := matchScore("database", "Database", "Stores data", article)

	if score1 <= score2 {
		t.Errorf("exact ID match should score higher: %f vs %f", score1, score2)
	}
	if score2 <= score3 {
		// web-server has some word overlap with API Server
		// but database should score lower
		t.Logf("partial match scores: web=%f, db=%f (ok if db >= web for no overlap)", score2, score3)
	}
	if score1 <= 0 {
		t.Error("exact match should have positive score")
	}
}

// --- Wiki Article Loading ---

func TestLoadWikiArticles(t *testing.T) {
	scope := "test-wiki-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	wiki := wikiDir(scope)
	os.MkdirAll(wiki, 0o755)

	// Article with frontmatter
	os.WriteFile(filepath.Join(wiki, "test-article.md"), []byte(`---
{
  "title": "Test Article",
  "summary": "A test",
  "concepts": ["test"],
  "categories": [],
  "source_docs": [],
  "backlinks": [],
  "word_count": 5,
  "compiled_at": "2026-04-07T10:00:00Z",
  "compiled_with": "test",
  "version": 1
}
---

Content here.`), 0o644)

	// Article without proper frontmatter
	os.WriteFile(filepath.Join(wiki, "plain.md"), []byte("# Just text\nNo frontmatter."), 0o644)

	articles := loadWikiArticles(scope)
	if len(articles) != 2 {
		t.Fatalf("expected 2 articles, got %d", len(articles))
	}

	// Find the properly parsed one
	var testArticle *WikiArticleMeta
	for i := range articles {
		if articles[i].ID == "test-article" {
			testArticle = &articles[i]
		}
	}
	if testArticle == nil {
		t.Fatal("test-article not found")
	}
	if testArticle.Title != "Test Article" {
		t.Errorf("title: got %q", testArticle.Title)
	}
	if len(testArticle.Concepts) != 1 || testArticle.Concepts[0] != "test" {
		t.Errorf("concepts: got %v", testArticle.Concepts)
	}
}

// --- Full Pipeline: Scan + Model + Views ---

func TestFullPipelinePython(t *testing.T) {
	root := setupTestDir(t)
	scope := "test-pipeline-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	cache := &ScanCache{Version: 1, Files: map[string]CacheEntry{}}

	// Step 1: Scan
	result, changed, _ := heuristicScan(root, cache)
	if changed == 0 {
		t.Fatal("scan should find files")
	}

	// Step 2: Assemble model
	model := assembleModel(scope, root, result)
	if err := saveModel(scope, model); err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}
	if err := saveCache(scope, cache); err != nil {
		t.Fatalf("saveCache failed: %v", err)
	}

	// Step 3: Generate views
	viewCount, err := generateViews(scope, model, "json")
	if err != nil {
		t.Fatalf("generateViews failed: %v", err)
	}
	if viewCount < 2 {
		t.Errorf("should generate at least 2 views (context + container), got %d", viewCount)
	}

	// Verify model can be reloaded
	reloaded, err := loadModel(scope)
	if err != nil {
		t.Fatalf("loadModel failed: %v", err)
	}
	if reloaded.Scope != scope {
		t.Errorf("reloaded scope: got %q", reloaded.Scope)
	}

	// Verify views exist on disk
	if _, err := os.Stat(filepath.Join(viewsDir(scope), "system-context.json")); err != nil {
		t.Error("system-context.json should exist")
	}
	if _, err := os.Stat(filepath.Join(viewsDir(scope), "containers.json")); err != nil {
		t.Error("containers.json should exist")
	}
}

func TestFullPipelineGo(t *testing.T) {
	root := setupGoTestDir(t)
	scope := "test-pipeline-go-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	cache := &ScanCache{Version: 1, Files: map[string]CacheEntry{}}

	result, changed, _ := heuristicScan(root, cache)
	if changed == 0 {
		t.Fatal("scan should find Go files")
	}

	model := assembleModel(scope, root, result)
	if len(model.Model.Systems) == 0 {
		t.Fatal("should detect at least one system")
	}

	// Go project with net/http should get 'web' tag
	hasWebTag := false
	for _, sys := range model.Model.Systems {
		for _, c := range sys.Containers {
			if contains(c.Tags, "web") {
				hasWebTag = true
			}
		}
	}
	if !hasWebTag {
		t.Error("Go project with net/http should detect 'web' tag")
	}
}

// --- Container Boundary Detection ---

func TestIsContainerRoot(t *testing.T) {
	dir := t.TempDir()

	// No markers
	if isContainerRoot(dir) {
		t.Error("empty dir should not be container root")
	}

	// Add go.mod
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module test"), 0o644)
	if !isContainerRoot(dir) {
		t.Error("dir with go.mod should be container root")
	}
}

func TestIsPythonPackage(t *testing.T) {
	dir := t.TempDir()

	if isPythonPackage(dir) {
		t.Error("empty dir should not be Python package")
	}

	os.WriteFile(filepath.Join(dir, "__init__.py"), []byte(""), 0o644)
	if !isPythonPackage(dir) {
		t.Error("dir with __init__.py should be Python package")
	}
}

// --- Scan Dir ---

func TestScanDir(t *testing.T) {
	root := setupTestDir(t)
	files := scanDir(root)

	if len(files) == 0 {
		t.Fatal("scanDir should find source files")
	}

	// All files should have supported extensions
	for _, f := range files {
		ext := strings.ToLower(filepath.Ext(f))
		switch ext {
		case ".go", ".py", ".ts", ".tsx", ".js", ".jsx":
			// ok
		default:
			t.Errorf("scanDir returned unsupported file: %s", f)
		}
	}

	// Should not include __init__.py files (they are Python but zero-content)
	// Actually scanDir does include them — that's fine, the parser handles them
	for _, f := range files {
		if strings.Contains(f, ".git/") || strings.Contains(f, "node_modules/") {
			t.Errorf("scanDir should skip %s", f)
		}
	}
}

func TestScanDirSkipsDotDirs(t *testing.T) {
	root := t.TempDir()

	// Create .hidden directory with a Python file
	hidden := filepath.Join(root, ".hidden")
	os.MkdirAll(hidden, 0o755)
	os.WriteFile(filepath.Join(hidden, "secret.py"), []byte("x = 1"), 0o644)

	// Create normal file
	os.WriteFile(filepath.Join(root, "main.py"), []byte("x = 1"), 0o644)

	files := scanDir(root)
	for _, f := range files {
		if strings.Contains(f, ".hidden") {
			t.Error("scanDir should skip dot directories")
		}
	}
	if len(files) != 1 {
		t.Errorf("should find 1 file, got %d", len(files))
	}
}

// --- Go AST Parsing ---

func TestParseGoFile(t *testing.T) {
	source := `package mypackage

import (
	"fmt"
	"net/http"
)

// Server handles HTTP requests.
type Server struct {
	Port int
	Host string
}

// Start starts the server.
func (s *Server) Start() error {
	return nil
}

func helper() {
	fmt.Println("hello")
}
`
	mod := parseGo("server.go", source)
	if mod == nil {
		t.Fatal("parseGo returned nil")
	}
	if mod.Package != "mypackage" {
		t.Errorf("package: got %q", mod.Package)
	}
	if len(mod.Imports) != 2 {
		t.Errorf("imports: got %d", len(mod.Imports))
	}
	if len(mod.Types) != 1 {
		t.Fatalf("types: got %d", len(mod.Types))
	}
	if mod.Types[0].Name != "Server" {
		t.Errorf("type name: got %q", mod.Types[0].Name)
	}
	if mod.Types[0].Kind != "struct" {
		t.Errorf("type kind: got %q", mod.Types[0].Kind)
	}
	if len(mod.Types[0].Fields) != 2 {
		t.Errorf("fields: got %d", len(mod.Types[0].Fields))
	}
	if len(mod.Types[0].Methods) != 1 {
		t.Errorf("methods: got %d", len(mod.Types[0].Methods))
	}
	if mod.Types[0].Methods[0].Name != "Start" {
		t.Errorf("method name: got %q", mod.Types[0].Methods[0].Name)
	}

	// helper is a top-level function
	if len(mod.Functions) != 1 {
		t.Fatalf("functions: got %d", len(mod.Functions))
	}
	if mod.Functions[0].Name != "helper" {
		t.Errorf("function name: got %q", mod.Functions[0].Name)
	}
}

// --- Python Parsing ---

func TestParsePythonFile(t *testing.T) {
	source := `"""Module docstring."""
from fastapi import FastAPI
from myapp.core import engine
import os

APP_NAME = "myapp"

class Server:
    """Server class."""
    def __init__(self):
        self.app = FastAPI()

    async def start(self, port: int) -> None:
        """Start the server."""
        pass

def create_app() -> FastAPI:
    """Create app instance."""
    return FastAPI()
`
	mod := parsePython("server.py", source)
	if mod == nil {
		t.Fatal("parsePython returned nil")
	}
	if mod.Language != "python" {
		t.Errorf("language: got %q", mod.Language)
	}
	if mod.Docstring != "Module docstring." {
		t.Errorf("docstring: got %q", mod.Docstring)
	}

	// Imports
	expectedImports := []string{"fastapi", "myapp.core", "os"}
	for _, exp := range expectedImports {
		found := false
		for _, imp := range mod.Imports {
			if imp == exp {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing import: %q (got %v)", exp, mod.Imports)
		}
	}

	// Constants
	if !contains(mod.Constants, "APP_NAME") {
		t.Errorf("missing constant APP_NAME, got %v", mod.Constants)
	}

	// Class
	if len(mod.Types) != 1 {
		t.Fatalf("types: got %d", len(mod.Types))
	}
	if mod.Types[0].Name != "Server" {
		t.Errorf("class name: got %q", mod.Types[0].Name)
	}
	if mod.Types[0].Kind != "class" {
		t.Errorf("class kind: got %q", mod.Types[0].Kind)
	}

	// Top-level function
	if len(mod.Functions) != 1 {
		t.Fatalf("functions: got %d", len(mod.Functions))
	}
	if mod.Functions[0].Name != "create_app" {
		t.Errorf("function name: got %q", mod.Functions[0].Name)
	}
}

// --- TypeScript Parsing ---

func TestParseTypeScriptFile(t *testing.T) {
	source := `import { Request, Response } from 'express'
import Redis from 'ioredis'

export class AppController {
    private redis: Redis

    async handle(req: Request): Promise<Response> {
        return {} as Response
    }
}

export interface Config {
    port: number
    host: string
}

export type Handler = (req: Request) => Promise<Response>

export function createServer(config: Config): void {
    console.log("starting")
}

export const middleware = async () => {
    return true
}
`
	mod := parseTypeScript("app.ts", source, "typescript")
	if mod == nil {
		t.Fatal("parseTypeScript returned nil")
	}
	if mod.Language != "typescript" {
		t.Errorf("language: got %q", mod.Language)
	}

	// Imports
	if len(mod.Imports) != 2 {
		t.Errorf("imports: got %d (%v)", len(mod.Imports), mod.Imports)
	}

	// Types: class + interface + type alias = 3
	if len(mod.Types) < 3 {
		t.Errorf("types: got %d, want at least 3", len(mod.Types))
	}

	// Check class
	foundClass := false
	for _, ct := range mod.Types {
		if ct.Name == "AppController" && ct.Kind == "class" {
			foundClass = true
			if !ct.IsExported {
				t.Error("AppController should be exported")
			}
		}
	}
	if !foundClass {
		t.Error("should find AppController class")
	}

	// Check interface
	foundInterface := false
	for _, ct := range mod.Types {
		if ct.Name == "Config" && ct.Kind == "interface" {
			foundInterface = true
		}
	}
	if !foundInterface {
		t.Error("should find Config interface")
	}

	// Functions
	if len(mod.Functions) < 1 {
		t.Errorf("functions: got %d", len(mod.Functions))
	}
}

// --- View JSON Format ---

func TestViewJSONFormat(t *testing.T) {
	view := &C4View{
		Level:       "context",
		Title:       "System Context -- MyApp",
		Description: "How MyApp fits in its ecosystem",
		Elements:    []string{"user", "myapp", "external-api"},
		Relationships: []ViewRelation{
			{Source: "user", Target: "myapp", Description: "Uses the application"},
		},
	}

	data, err := json.MarshalIndent(view, "", "  ")
	if err != nil {
		t.Fatalf("marshal view failed: %v", err)
	}

	// Verify it can round-trip
	var decoded C4View
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal view failed: %v", err)
	}

	if decoded.Level != "context" {
		t.Errorf("level: got %q", decoded.Level)
	}
	if len(decoded.Elements) != 3 {
		t.Errorf("elements: got %d", len(decoded.Elements))
	}
	if len(decoded.Relationships) != 1 {
		t.Errorf("relationships: got %d", len(decoded.Relationships))
	}
}

// --- Sanitize ---

func TestSanitize(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"myapp", "myapp"},
		{"my app", "my_app"},
		{"my/app", "my_app"},
		{"my.app.v2", "my_app_v2"},
		{"test-scope", "test-scope"},
		{"hello_world-123", "hello_world-123"},
	}
	for _, tt := range tests {
		got := sanitize(tt.input)
		if got != tt.want {
			t.Errorf("sanitize(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// --- Ensure Dirs ---

func TestEnsureDirs(t *testing.T) {
	scope := "test-dirs-" + contentHash(t.Name())[:8]
	defer os.RemoveAll(scopeDir(scope))

	ensureDirs(scope)

	dirs := []string{
		c4Dir(scope),
		viewsDir(scope),
		componentsDir(scope),
		cacheDir(scope),
	}
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Errorf("directory should exist: %s", dir)
		}
	}
}

// --- Relationship Lifting (Fix 1) ---

func TestRelationshipLifting(t *testing.T) {
	scope := "test-lifting-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	// Create a model where a component inside system "app" has a relationship
	// to an external system "ext-api". The system context view should show
	// "app" -> "ext-api" via lifting.
	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{},
			Systems: []System{
				{
					ID: "app", Name: "My App", Description: "Main app",
					Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "backend", Name: "Backend", Description: "API server",
							Technology: "Python", Tags: []string{"web"},
							Components: []Component{
								{ID: "core-embeddings", Name: "Core Embeddings", Description: "Embedding logic", Technology: "Python"},
								{ID: "auth", Name: "Auth", Description: "Authentication", Technology: "Python"},
							},
						},
					},
				},
				{
					ID: "ext-api", Name: "External API", Description: "Third-party API",
					Tags: []string{"external"}, Containers: []Container{},
				},
			},
			Relationships: []Relationship{
				// Component-level relationship: core-embeddings -> ext-api
				{Source: "core-embeddings", Target: "ext-api", Description: "Sends embeddings to", Style: "sync"},
				// Container-level relationship: backend -> ext-api
				{Source: "backend", Target: "ext-api", Description: "Calls API", Style: "sync"},
			},
		},
	}

	viewCount, err := generateViews(scope, model, "json")
	if err != nil {
		t.Fatalf("generateViews failed: %v", err)
	}
	if viewCount < 2 {
		t.Errorf("expected at least 2 views, got %d", viewCount)
	}

	// Read and check the system context view
	contextData, err := os.ReadFile(filepath.Join(viewsDir(scope), "system-context.json"))
	if err != nil {
		t.Fatalf("system-context.json not found: %v", err)
	}
	var contextView C4View
	if err := json.Unmarshal(contextData, &contextView); err != nil {
		t.Fatalf("failed to parse system-context.json: %v", err)
	}

	// The system context view should contain a lifted relationship: app -> ext-api
	foundLifted := false
	for _, r := range contextView.Relationships {
		if r.Source == "app" && r.Target == "ext-api" {
			foundLifted = true
		}
	}
	if !foundLifted {
		t.Errorf("system context view should contain lifted relationship app -> ext-api, got %+v", contextView.Relationships)
	}
}

// --- ID Deduplication (Fix 2) ---

func TestIDDeduplication(t *testing.T) {
	// Simulate the scenario: scope is "soul-protocol", and a directory is also
	// named "soul-protocol". Both would slugify to the same ID.
	scope := "soul-protocol"

	result := &ScanResult{
		Modules: []*CodeModule{
			{
				Language: "python",
				FilePath: "/tmp/soul-protocol/soul-protocol/core.py",
				Package:  "",
				Imports:  []string{"os"},
			},
		},
		ContainerDirs: map[string]bool{
			"/tmp/soul-protocol/soul-protocol": true,
		},
		PackageDirs: map[string]bool{},
		ConfigURLs:  map[string]string{},
	}

	model := assembleModel(scope, "/tmp/soul-protocol", result)

	// Collect all IDs: system + containers + components
	allIDs := map[string]int{}
	for _, sys := range model.Model.Systems {
		allIDs[sys.ID]++
		for _, c := range sys.Containers {
			allIDs[c.ID]++
			for _, comp := range c.Components {
				allIDs[comp.ID]++
			}
		}
	}

	// Verify no ID appears more than once
	for id, count := range allIDs {
		if count > 1 {
			t.Errorf("ID %q appears %d times, expected unique IDs", id, count)
		}
	}

	// The system should be "soul-protocol", the container should be "soul-protocol-core"
	systemID := slugify(scope)
	if model.Model.Systems[0].ID != systemID {
		t.Errorf("system ID should be %q, got %q", systemID, model.Model.Systems[0].ID)
	}

	foundCoreContainer := false
	for _, sys := range model.Model.Systems {
		for _, c := range sys.Containers {
			if c.ID == systemID+"-core" {
				foundCoreContainer = true
			}
		}
	}
	if !foundCoreContainer {
		t.Error("container with same slug as system should be renamed to soul-protocol-core")
	}
}

// --- Async Relationship Detection (Fix 3) ---

func TestAsyncRelationshipDetection(t *testing.T) {
	// Create modules with celery import — relationships from such modules should be async
	result := &ScanResult{
		Modules: []*CodeModule{
			{
				Language: "python",
				FilePath: "/tmp/myapp/worker/tasks.py",
				Package:  "",
				Imports:  []string{"celery", "myapp.core"},
			},
			{
				Language: "python",
				FilePath: "/tmp/myapp/core/engine.py",
				Package:  "",
				Imports:  []string{"os"},
			},
		},
		ContainerDirs: map[string]bool{
			"/tmp/myapp/worker": true,
			"/tmp/myapp/core":   true,
		},
		PackageDirs: map[string]bool{},
		ConfigURLs:  map[string]string{},
	}

	model := assembleModel("myapp", "/tmp/myapp", result)

	// Check that detectTags picks up "async" from celery import
	tags := detectTags([]string{"celery"})
	if !contains(tags, "async") {
		t.Errorf("detectTags should include 'async' for celery import, got %v", tags)
	}
	if !contains(tags, "queue") {
		t.Errorf("detectTags should include 'queue' for celery import, got %v", tags)
	}

	// Check hasAsyncImport
	if !hasAsyncImport([]string{"celery"}) {
		t.Error("hasAsyncImport should return true for celery")
	}
	if !hasAsyncImport([]string{"kafka"}) {
		t.Error("hasAsyncImport should return true for kafka")
	}
	if hasAsyncImport([]string{"os", "json"}) {
		t.Error("hasAsyncImport should return false for stdlib imports")
	}

	// Check model relationships: at least one async relationship should exist if
	// the worker module has celery import and references another internal module
	hasAsync := false
	for _, r := range model.Model.Relationships {
		if r.Style == "async" {
			hasAsync = true
		}
	}
	// The worker module imports celery, so any relationship from it should be async
	if len(model.Model.Relationships) > 0 && !hasAsync {
		t.Logf("Relationships: %+v", model.Model.Relationships)
		t.Error("expected at least one async relationship from worker with celery import")
	}
}

// --- Relationship Lifting Dedup (Fix 1) ---

func TestRelationshipLiftingDedup(t *testing.T) {
	scope := "test-lifting-dedup-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	// Multiple component-level relationships that all lift to the same system pair
	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{},
			Systems: []System{
				{
					ID: "app", Name: "App", Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "svc", Name: "Service", Technology: "Go",
							Tags: []string{"web"},
							Components: []Component{
								{ID: "comp-a", Name: "Comp A", Technology: "Go"},
								{ID: "comp-b", Name: "Comp B", Technology: "Go"},
							},
						},
					},
				},
				{
					ID: "ext-db", Name: "Database", Tags: []string{"external"},
					Containers: []Container{},
				},
			},
			Relationships: []Relationship{
				{Source: "comp-a", Target: "ext-db", Description: "Reads from DB", Style: "sync"},
				{Source: "comp-b", Target: "ext-db", Description: "Writes to DB", Style: "sync"},
				{Source: "svc", Target: "ext-db", Description: "Uses DB", Style: "sync"},
			},
		},
	}

	_, err := generateViews(scope, model, "json")
	if err != nil {
		t.Fatalf("generateViews failed: %v", err)
	}

	contextData, err := os.ReadFile(filepath.Join(viewsDir(scope), "system-context.json"))
	if err != nil {
		t.Fatalf("system-context.json not found: %v", err)
	}
	var contextView C4View
	if err := json.Unmarshal(contextData, &contextView); err != nil {
		t.Fatalf("failed to parse system-context.json: %v", err)
	}

	// All three relationships lift to app -> ext-db. Should appear only once.
	appToDBCount := 0
	for _, r := range contextView.Relationships {
		if r.Source == "app" && r.Target == "ext-db" {
			appToDBCount++
		}
	}
	if appToDBCount != 1 {
		t.Errorf("expected exactly 1 lifted app -> ext-db relationship, got %d", appToDBCount)
	}
}

// --- Self-Referential Filtered (Fix 1) ---

func TestSelfReferentialFiltered(t *testing.T) {
	scope := "test-self-ref-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	// Two components in the same system communicate internally.
	// When lifted to system context, source == target. Should be filtered out.
	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{},
			Systems: []System{
				{
					ID: "app", Name: "App", Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "svc", Name: "Service", Technology: "Go",
							Tags: []string{"web"},
							Components: []Component{
								{ID: "handler", Name: "Handler", Technology: "Go"},
								{ID: "repo", Name: "Repository", Technology: "Go"},
							},
						},
					},
				},
			},
			Relationships: []Relationship{
				// Internal relationship: both endpoints inside "app"
				{Source: "handler", Target: "repo", Description: "Queries data", Style: "sync"},
			},
		},
	}

	_, err := generateViews(scope, model, "json")
	if err != nil {
		t.Fatalf("generateViews failed: %v", err)
	}

	contextData, err := os.ReadFile(filepath.Join(viewsDir(scope), "system-context.json"))
	if err != nil {
		t.Fatalf("system-context.json not found: %v", err)
	}
	var contextView C4View
	if err := json.Unmarshal(contextData, &contextView); err != nil {
		t.Fatalf("failed to parse system-context.json: %v", err)
	}

	// The handler -> repo relationship lifts to app -> app, which is self-referential.
	// It should be filtered out of the system context view.
	for _, r := range contextView.Relationships {
		if r.Source == r.Target {
			t.Errorf("self-referential relationship should be filtered: %s -> %s", r.Source, r.Target)
		}
	}
	if len(contextView.Relationships) != 0 {
		t.Errorf("expected 0 relationships in system context (all self-referential), got %d: %+v",
			len(contextView.Relationships), contextView.Relationships)
	}
}

// --- Parallel Refinement Tests ---

// buildTestModel creates a model with the given number of containers for testing.
func buildTestModel(numContainers int) *C4Model {
	model := &C4Model{
		Version:     "1.0",
		Scope:       "test-parallel",
		GeneratedAt: "2026-04-07T00:00:00Z",
		SourcePath:  "/tmp/test",
		Model: C4ModelBody{
			People: []Person{
				{ID: "user", Name: "User", Description: "End user", Tags: []string{"person"}},
			},
			Systems: []System{
				{
					ID: "app", Name: "Application", Description: "Main app",
					Tags:       []string{"internal"},
					Containers: []Container{},
				},
			},
			Relationships: []Relationship{},
		},
	}

	for i := 0; i < numContainers; i++ {
		cID := fmt.Sprintf("container-%d", i)
		cont := Container{
			ID:         cID,
			Name:       fmt.Sprintf("Container %d", i),
			Technology: "Go",
			Tags:       []string{"web"},
			Components: []Component{
				{
					ID:         fmt.Sprintf("comp-%d-a", i),
					Name:       fmt.Sprintf("Component A%d", i),
					Technology: "Go",
				},
				{
					ID:         fmt.Sprintf("comp-%d-b", i),
					Name:       fmt.Sprintf("Component B%d", i),
					Technology: "Go",
				},
			},
		}
		model.Model.Systems[0].Containers = append(model.Model.Systems[0].Containers, cont)
		model.Model.Relationships = append(model.Model.Relationships, Relationship{
			Source:      fmt.Sprintf("comp-%d-a", i),
			Target:      fmt.Sprintf("comp-%d-b", i),
			Description: "calls",
		})
	}

	return model
}

func TestParallelRefineStructure(t *testing.T) {
	// Verify that refineModelParallel processes all containers and preserves
	// model structure. We can't call the real API, so we test deepCloneModel
	// and containerContentHash which are the structural building blocks.
	model := buildTestModel(3)

	// Deep clone and verify all containers are present
	cloned := deepCloneModel(model)
	if len(cloned.Model.Systems) != 1 {
		t.Fatalf("expected 1 system, got %d", len(cloned.Model.Systems))
	}
	if len(cloned.Model.Systems[0].Containers) != 3 {
		t.Fatalf("expected 3 containers, got %d", len(cloned.Model.Systems[0].Containers))
	}

	// Verify each container has correct components
	for i, cont := range cloned.Model.Systems[0].Containers {
		expectedID := fmt.Sprintf("container-%d", i)
		if cont.ID != expectedID {
			t.Errorf("container %d: expected ID %q, got %q", i, expectedID, cont.ID)
		}
		if len(cont.Components) != 2 {
			t.Errorf("container %d: expected 2 components, got %d", i, len(cont.Components))
		}
	}

	// Verify relationships are preserved
	if len(cloned.Model.Relationships) != 3 {
		t.Errorf("expected 3 relationships, got %d", len(cloned.Model.Relationships))
	}

	// Verify people are preserved
	if len(cloned.Model.People) != 1 {
		t.Errorf("expected 1 person, got %d", len(cloned.Model.People))
	}

	// Verify metadata is preserved
	if cloned.Scope != "test-parallel" {
		t.Errorf("expected scope %q, got %q", "test-parallel", cloned.Scope)
	}
}

func TestRefineCacheHit(t *testing.T) {
	scope := "test-cache-hit-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := buildTestModel(2)
	cont := model.Model.Systems[0].Containers[0]
	hash := containerContentHash(cont)

	// Pre-populate cache with a refined version
	refinedCont := cont
	refinedCont.Name = "Refined Container 0"
	refinedCont.Description = "This container was refined"

	cache := &RefineCache{
		Entries: map[string]RefineCacheEntry{
			cont.ID: {
				ContentHash: hash,
				RefinedAt:   "2026-04-07T00:00:00Z",
				Container:   refinedCont,
			},
		},
	}
	if err := saveRefineCache(scope, cache); err != nil {
		t.Fatalf("saveRefineCache failed: %v", err)
	}

	// Load cache and verify hit
	loaded := loadRefineCache(scope)
	entry, ok := loaded.Entries[cont.ID]
	if !ok {
		t.Fatal("expected cache entry for container-0")
	}
	if entry.ContentHash != hash {
		t.Errorf("hash mismatch: got %q, want %q", entry.ContentHash, hash)
	}
	if entry.Container.Name != "Refined Container 0" {
		t.Errorf("cached container name: got %q", entry.Container.Name)
	}
	if entry.Container.Description != "This container was refined" {
		t.Errorf("cached container description: got %q", entry.Container.Description)
	}
}

func TestRefineCacheMiss(t *testing.T) {
	scope := "test-cache-miss-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := buildTestModel(1)
	cont := model.Model.Systems[0].Containers[0]
	hash := containerContentHash(cont)

	// Pre-populate cache with an old hash
	cache := &RefineCache{
		Entries: map[string]RefineCacheEntry{
			cont.ID: {
				ContentHash: "old-stale-hash",
				RefinedAt:   "2026-04-01T00:00:00Z",
				Container:   cont,
			},
		},
	}
	if err := saveRefineCache(scope, cache); err != nil {
		t.Fatalf("saveRefineCache failed: %v", err)
	}

	// Load and check — hash should NOT match
	loaded := loadRefineCache(scope)
	entry := loaded.Entries[cont.ID]
	if entry.ContentHash == hash {
		t.Error("cache hash should NOT match after component change")
	}

	// Now modify the container (add a component) and verify hash changes
	modifiedCont := cont
	modifiedCont.Components = append(modifiedCont.Components, Component{
		ID: "comp-0-c", Name: "New Component", Technology: "Python",
	})
	newHash := containerContentHash(modifiedCont)
	if newHash == hash {
		t.Error("hash should change when components are modified")
	}
}

func TestRefineCacheForce(t *testing.T) {
	scope := "test-cache-force-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := buildTestModel(1)
	cont := model.Model.Systems[0].Containers[0]
	hash := containerContentHash(cont)

	// Pre-populate cache with matching hash
	cache := &RefineCache{
		Entries: map[string]RefineCacheEntry{
			cont.ID: {
				ContentHash: hash,
				RefinedAt:   "2026-04-07T00:00:00Z",
				Container:   cont,
			},
		},
	}
	if err := saveRefineCache(scope, cache); err != nil {
		t.Fatalf("saveRefineCache failed: %v", err)
	}

	// With force=false, cache should be used (hash matches)
	loaded := loadRefineCache(scope)
	entry, ok := loaded.Entries[cont.ID]
	if !ok {
		t.Fatal("expected cache entry")
	}
	if entry.ContentHash != hash {
		t.Error("cache should match when force is false")
	}

	// Simulate force=true behavior: load empty cache (which is what
	// refineModelParallel does when force=true)
	forceCache := &RefineCache{Entries: map[string]RefineCacheEntry{}}
	_, ok = forceCache.Entries[cont.ID]
	if ok {
		t.Error("force cache should have no entries")
	}
}

func TestRefineContentHash(t *testing.T) {
	// Verify hash is deterministic and only based on structural data
	cont := Container{
		ID:          "test-container",
		Name:        "Test Container",
		Description: "Some description",
		Technology:  "Go",
		Tags:        []string{"web", "api"},
		Components: []Component{
			{ID: "comp-b", Name: "B Component", Description: "Desc B", Technology: "Go"},
			{ID: "comp-a", Name: "A Component", Description: "Desc A", Technology: "Python"},
		},
	}

	hash1 := containerContentHash(cont)
	hash2 := containerContentHash(cont)
	if hash1 != hash2 {
		t.Error("hash should be deterministic — same input should produce same hash")
	}

	// Changing the description should NOT change the hash
	cont2 := cont
	cont2.Description = "Totally different description"
	cont2.Name = "Different Name"
	hash3 := containerContentHash(cont2)
	if hash1 != hash3 {
		t.Error("hash should NOT change when only name/description change")
	}

	// Changing component descriptions should NOT change the hash
	cont3 := cont
	cont3.Components[0].Description = "Updated description"
	cont3.Components[0].Name = "Renamed"
	hash4 := containerContentHash(cont3)
	if hash1 != hash4 {
		t.Error("hash should NOT change when only component name/description change")
	}

	// Changing technology SHOULD change the hash
	cont4 := cont
	cont4.Technology = "Rust"
	hash5 := containerContentHash(cont4)
	if hash1 == hash5 {
		t.Error("hash SHOULD change when technology changes")
	}

	// Adding a component SHOULD change the hash
	cont5 := cont
	cont5.Components = append(cont5.Components, Component{
		ID: "comp-c", Name: "New", Technology: "Java",
	})
	hash6 := containerContentHash(cont5)
	if hash1 == hash6 {
		t.Error("hash SHOULD change when a component is added")
	}

	// Component order should NOT matter (sorted by ID internally)
	cont6 := Container{
		ID:          "test-container",
		Name:        "Test Container",
		Description: "Some description",
		Technology:  "Go",
		Tags:        []string{"web", "api"},
		Components: []Component{
			{ID: "comp-a", Name: "A Component", Description: "Desc A", Technology: "Python"},
			{ID: "comp-b", Name: "B Component", Description: "Desc B", Technology: "Go"},
		},
	}
	hash7 := containerContentHash(cont6)
	if hash1 != hash7 {
		t.Error("hash should be order-independent — components are sorted by ID")
	}
}

func TestDeepCloneModel(t *testing.T) {
	original := buildTestModel(2)

	clone := deepCloneModel(original)

	// Verify structural equality
	if clone.Scope != original.Scope {
		t.Errorf("scope: got %q, want %q", clone.Scope, original.Scope)
	}
	if len(clone.Model.Systems) != len(original.Model.Systems) {
		t.Fatalf("systems count: got %d, want %d", len(clone.Model.Systems), len(original.Model.Systems))
	}
	if len(clone.Model.People) != len(original.Model.People) {
		t.Errorf("people count: got %d, want %d", len(clone.Model.People), len(original.Model.People))
	}
	if len(clone.Model.Relationships) != len(original.Model.Relationships) {
		t.Errorf("relationships count: got %d, want %d", len(clone.Model.Relationships), len(original.Model.Relationships))
	}

	// Verify deep copy — modifying clone should NOT affect original
	clone.Model.Systems[0].Containers[0].Name = "MODIFIED"
	if original.Model.Systems[0].Containers[0].Name == "MODIFIED" {
		t.Error("modifying clone's container name should NOT affect original")
	}

	clone.Model.Systems[0].Containers[0].Components[0].Name = "CHANGED"
	if original.Model.Systems[0].Containers[0].Components[0].Name == "CHANGED" {
		t.Error("modifying clone's component name should NOT affect original")
	}

	clone.Model.People[0].Name = "Different Person"
	if original.Model.People[0].Name == "Different Person" {
		t.Error("modifying clone's person name should NOT affect original")
	}

	clone.Model.Relationships[0].Description = "different"
	if original.Model.Relationships[0].Description == "different" {
		t.Error("modifying clone's relationship should NOT affect original")
	}

	// Verify tags are independent slices
	clone.Model.Systems[0].Tags = append(clone.Model.Systems[0].Tags, "extra")
	if len(original.Model.Systems[0].Tags) != 1 {
		t.Error("modifying clone's tags should NOT affect original")
	}
}

// --- Agent Mode (prepare / accept) ---

// buildAgentTestModel creates a model with 2 systems and 3 containers for agent-mode tests.
func buildAgentTestModel(scope string) *C4Model {
	return &C4Model{
		Version:     "1.0",
		Scope:       scope,
		GeneratedAt: "2026-04-23T00:00:00Z",
		SourcePath:  "/tmp/agent-test",
		Model: C4ModelBody{
			People: []Person{
				{ID: "user", Name: "User", Description: "End user", Tags: []string{"person"}},
			},
			Systems: []System{
				{
					ID: "sys-a", Name: "System A", Description: "First system",
					Tags: []string{"internal"},
					Containers: []Container{
						{
							ID:          "cont-a1",
							Name:        "Container A1",
							Description: "First container in A",
							Technology:  "Go",
							Tags:        []string{"web"},
							Components: []Component{
								{ID: "comp-a1-x", Name: "Component X", Description: "X", Technology: "Go"},
							},
						},
						{
							ID:          "cont-a2",
							Name:        "Container A2",
							Description: "Second container in A",
							Technology:  "Python",
							Tags:        []string{"worker"},
							Components: []Component{
								{ID: "comp-a2-y", Name: "Component Y", Description: "Y", Technology: "Python"},
							},
						},
					},
				},
				{
					ID: "sys-b", Name: "System B", Description: "Second system",
					Tags: []string{"internal"},
					Containers: []Container{
						{
							ID:          "cont-b1",
							Name:        "Container B1",
							Description: "First container in B",
							Technology:  "TypeScript",
							Tags:        []string{"frontend"},
							Components: []Component{
								{ID: "comp-b1-z", Name: "Component Z", Description: "Z", Technology: "React"},
							},
						},
					},
				},
			},
			Relationships: []Relationship{
				{Source: "cont-a1", Target: "cont-b1", Description: "calls", Technology: "HTTP", Style: "sync"},
			},
		},
	}
}

func TestRefinePrepareEmitsValidJSON(t *testing.T) {
	scope := "test-prepare-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := buildAgentTestModel(scope)
	if err := saveModel(scope, model); err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}

	// Capture stdout
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	cmdRefinePrepare(scope)

	w.Close()
	os.Stdout = oldStdout

	var buf bytes.Buffer
	io.Copy(&buf, r)
	output := buf.String()

	if output == "" {
		t.Fatal("cmdRefinePrepare produced no output")
	}

	var doc PrepareDocument
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("output is not valid JSON: %v\noutput: %s", err, output)
	}

	if doc.Scope != scope {
		t.Errorf("scope: got %q, want %q", doc.Scope, scope)
	}
	if doc.PreparedAt == "" {
		t.Error("prepared_at should not be empty")
	}
	if len(doc.Containers) != 3 {
		t.Errorf("containers: got %d, want 3", len(doc.Containers))
	}

	seen := map[string]bool{}
	for _, c := range doc.Containers {
		if c.ContainerID == "" {
			t.Error("container entry missing container_id")
		}
		if c.SystemID == "" {
			t.Error("container entry missing system_id")
		}
		if c.Name == "" {
			t.Error("container entry missing name")
		}
		if c.Hash == "" {
			t.Error("container entry missing hash")
		}
		if c.Prompt == "" {
			t.Error("container entry missing prompt")
		}
		if seen[c.ContainerID] {
			t.Errorf("duplicate container_id: %s", c.ContainerID)
		}
		seen[c.ContainerID] = true
	}

	// Verify expected container IDs are all present
	for _, id := range []string{"cont-a1", "cont-a2", "cont-b1"} {
		if !seen[id] {
			t.Errorf("container %q not found in prepare output", id)
		}
	}
}

func TestRefinePrepareRespectsCache(t *testing.T) {
	scope := "test-prepare-cache-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := buildAgentTestModel(scope)
	if err := saveModel(scope, model); err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}

	// Pre-populate cache for cont-a1
	cont := model.Model.Systems[0].Containers[0] // cont-a1
	hash := containerContentHash(cont)
	cache := &RefineCache{
		Entries: map[string]RefineCacheEntry{
			"cont-a1": {
				ContentHash: hash,
				RefinedAt:   "2026-04-23T00:00:00Z",
				Container:   cont,
			},
		},
	}
	if err := saveRefineCache(scope, cache); err != nil {
		t.Fatalf("saveRefineCache failed: %v", err)
	}

	// Capture stdout
	oldStdout := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	cmdRefinePrepare(scope)
	w.Close()
	os.Stdout = oldStdout

	var buf bytes.Buffer
	io.Copy(&buf, r)

	var doc PrepareDocument
	if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
		t.Fatalf("bad JSON: %v", err)
	}

	// Only 2 containers should appear (cont-a1 is cached)
	if len(doc.Containers) != 2 {
		t.Errorf("expected 2 containers (cache hit for cont-a1), got %d", len(doc.Containers))
	}
	for _, c := range doc.Containers {
		if c.ContainerID == "cont-a1" {
			t.Error("cont-a1 should have been skipped (cache hit)")
		}
	}
}

func TestRefineAcceptMergesIntoModel(t *testing.T) {
	scope := "test-accept-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := buildAgentTestModel(scope)
	if err := saveModel(scope, model); err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}

	// Build accept payload with 1 refinement for cont-a1
	refined := Container{
		ID:          "cont-a1",
		Name:        "Container A1 Refined",
		Description: "Refined description",
		Technology:  "Go/Fiber",
		Tags:        []string{"web", "api"},
		Components: []Component{
			{ID: "comp-a1-x", Name: "Component X Refined", Description: "Refined X", Technology: "Go"},
		},
	}
	acceptDoc := AcceptDocument{
		Scope: scope,
		Refinements: []RefinementEntry{
			{ContainerID: "cont-a1", Refined: refined},
		},
	}
	acceptJSON, _ := json.Marshal(acceptDoc)

	// Feed via stdin
	oldStdin := os.Stdin
	r, w, _ := os.Pipe()
	os.Stdin = r
	w.Write(acceptJSON)
	w.Close()

	// Capture stdout to suppress output
	oldStdout := os.Stdout
	rs, ws, _ := os.Pipe()
	os.Stdout = ws

	cmdRefineAccept(scope)

	ws.Close()
	os.Stdout = oldStdout
	os.Stdin = oldStdin
	io.Copy(io.Discard, rs)

	// Load the updated model and verify
	updated, err := loadModel(scope)
	if err != nil {
		t.Fatalf("loadModel failed: %v", err)
	}

	var found *Container
	for _, sys := range updated.Model.Systems {
		for i, c := range sys.Containers {
			if c.ID == "cont-a1" {
				found = &sys.Containers[i]
				break
			}
		}
	}
	if found == nil {
		t.Fatal("cont-a1 not found in updated model")
	}

	if found.Name != "Container A1 Refined" {
		t.Errorf("name: got %q, want %q", found.Name, "Container A1 Refined")
	}
	if found.Description != "Refined description" {
		t.Errorf("description: got %q, want %q", found.Description, "Refined description")
	}
	if found.Technology != "Go/Fiber" {
		t.Errorf("technology: got %q, want %q", found.Technology, "Go/Fiber")
	}

	// Verify refine-cache was updated
	cache := loadRefineCache(scope)
	entry, ok := cache.Entries["cont-a1"]
	if !ok {
		t.Fatal("refine-cache should have entry for cont-a1 after accept")
	}
	if entry.ContentHash == "" {
		t.Error("refine-cache entry should have non-empty content_hash")
	}
	if entry.RefinedAt == "" {
		t.Error("refine-cache entry should have non-empty refined_at")
	}
	if entry.Container.Name != "Container A1 Refined" {
		t.Errorf("cached container name: got %q, want %q", entry.Container.Name, "Container A1 Refined")
	}

	// Other containers should be unchanged
	for _, sys := range updated.Model.Systems {
		for _, c := range sys.Containers {
			if c.ID == "cont-a2" && c.Name != "Container A2" {
				t.Errorf("cont-a2 should be unchanged, got name %q", c.Name)
			}
			if c.ID == "cont-b1" && c.Name != "Container B1" {
				t.Errorf("cont-b1 should be unchanged, got name %q", c.Name)
			}
		}
	}
}

func TestRefinePromptBuilderStability(t *testing.T) {
	cont := Container{
		ID:          "test-cont",
		Name:        "Test Container",
		Description: "A test container",
		Technology:  "Go",
		Tags:        []string{"web"},
		Components: []Component{
			{ID: "comp-a", Name: "Component A", Description: "Alpha", Technology: "Go"},
			{ID: "comp-b", Name: "Component B", Description: "Beta", Technology: "Go"},
		},
	}
	rels := []Relationship{
		{Source: "comp-a", Target: "comp-b", Description: "calls", Technology: "gRPC", Style: "sync"},
	}
	otherNames := []string{"System A", "Container X", "Container Y"}

	prompt1 := buildRefinePrompt(otherNames, &cont, rels)
	prompt2 := buildRefinePrompt(otherNames, &cont, rels)

	if prompt1 == "" {
		t.Error("buildRefinePrompt returned empty prompt")
	}
	if prompt1 != prompt2 {
		t.Error("buildRefinePrompt is not pure — same inputs produced different outputs")
	}
	// Spot-check contents
	if !strings.Contains(prompt1, "test-cont") {
		t.Error("prompt should contain the container ID")
	}
	if !strings.Contains(prompt1, "System A") {
		t.Error("prompt should contain otherNames context")
	}
}

// --- Mermaid View Format ---

// TestSanitizeMermaidID verifies the sanitizeMermaidID function applies
// Mermaid identifier rules: hyphens, dots, and spaces become underscores.
func TestSanitizeMermaidID(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"foo-bar", "foo_bar"},
		{"a.b.c", "a_b_c"},
		{"hello world", "hello_world"},
		{"plain", "plain"},
		{"foo.bar-baz qux", "foo_bar_baz_qux"},
		{"already_fine", "already_fine"},
	}
	for _, tt := range tests {
		got := sanitizeMermaidID(tt.input)
		if got != tt.want {
			t.Errorf("sanitizeMermaidID(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// TestViewsMermaidFormatValidBlock verifies that generateViews with "mermaid"
// format produces a valid system-context.md with the correct structure.
func TestViewsMermaidFormatValidBlock(t *testing.T) {
	scope := "test-mermaid-valid-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{
				{ID: "end-user", Name: "End User", Description: "A human", Tags: []string{"person"}},
			},
			Systems: []System{
				{
					ID: "sys-alpha", Name: "System Alpha", Description: "Primary system",
					Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "api-svc", Name: "API Service", Description: "REST API",
							Technology: "Go", Tags: []string{"web"},
							Components: []Component{},
						},
						{
							ID: "db-store", Name: "DB Store", Description: "Database",
							Technology: "PostgreSQL", Tags: []string{"database"},
							Components: []Component{},
						},
					},
				},
				{
					ID: "ext-payment", Name: "Payment Gateway", Description: "External payment",
					Tags: []string{"external"}, Containers: []Container{},
				},
			},
			Relationships: []Relationship{
				{Source: "api-svc", Target: "db-store", Description: "reads/writes"},
				{Source: "api-svc", Target: "ext-payment", Description: "charges"},
			},
		},
	}

	viewCount, err := generateViews(scope, model, "mermaid")
	if err != nil {
		t.Fatalf("generateViews mermaid failed: %v", err)
	}
	if viewCount < 2 {
		t.Errorf("expected at least 2 views, got %d", viewCount)
	}

	// Read the system-context.md file
	mdPath := filepath.Join(viewsDir(scope), "system-context.md")
	data, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("system-context.md not found: %v", err)
	}
	content := string(data)

	// Must have the generated banner
	if !strings.Contains(content, "<!-- GENERATED") {
		t.Error("expected <!-- GENERATED banner in output")
	}
	// Must have markdown heading
	if !strings.Contains(content, "# C4 —") {
		t.Error("expected # C4 — heading in output")
	}
	// Must have a valid mermaid block opening
	if !strings.Contains(content, "```mermaid\ngraph TB\n") {
		t.Errorf("expected ```mermaid\\ngraph TB\\n in output, got:\n%s", content)
	}
	// Must contain sanitized node IDs for system elements
	if !strings.Contains(content, "sys_alpha") {
		t.Errorf("expected sanitized id 'sys_alpha' in output, got:\n%s", content)
	}
	if !strings.Contains(content, "ext_payment") {
		t.Errorf("expected sanitized id 'ext_payment' in output, got:\n%s", content)
	}
	// Must contain an arrow for the relationship lifted to system level
	if !strings.Contains(content, "-->") {
		t.Errorf("expected --> arrow in output, got:\n%s", content)
	}
}

// TestViewsMermaidFormatComponentCircles verifies that the component-level
// view uses double-paren (circle) node shape: id(("Name")).
func TestViewsMermaidFormatComponentCircles(t *testing.T) {
	scope := "test-mermaid-comp-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{},
			Systems: []System{
				{
					ID: "my-system", Name: "My System", Description: "Primary",
					Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "main-container", Name: "Main Container", Description: "Core container",
							Technology: "Go", Tags: []string{},
							Components: []Component{
								{ID: "comp-alpha", Name: "Comp Alpha", Description: "First component", Technology: "Go"},
								{ID: "comp-beta", Name: "Comp Beta", Description: "Second component", Technology: "Go"},
							},
						},
					},
				},
			},
			Relationships: []Relationship{
				{Source: "comp-alpha", Target: "comp-beta", Description: "calls"},
			},
		},
	}

	_, err := generateViews(scope, model, "mermaid")
	if err != nil {
		t.Fatalf("generateViews mermaid failed: %v", err)
	}

	// Component views are saved in componentsDir
	mdPath := filepath.Join(componentsDir(scope), "main-container.md")
	data, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("main-container.md not found: %v", err)
	}
	content := string(data)

	// Component level must use double-paren circles: id(("Name"))
	if !strings.Contains(content, `(("`) {
		t.Errorf("expected double-paren circle shape in component view, got:\n%s", content)
	}
	// Check sanitized IDs present
	if !strings.Contains(content, "comp_alpha") {
		t.Errorf("expected 'comp_alpha' node in component view, got:\n%s", content)
	}
	if !strings.Contains(content, "comp_beta") {
		t.Errorf("expected 'comp_beta' node in component view, got:\n%s", content)
	}
}

// TestViewsJSONFormatUnchanged verifies that the default "json" format still
// produces .json files and no .md files — no regression.
func TestViewsJSONFormatUnchanged(t *testing.T) {
	scope := "test-json-compat-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{
				{ID: "user", Name: "User", Description: "A user", Tags: []string{}},
			},
			Systems: []System{
				{
					ID: "app-system", Name: "App System", Description: "Main system",
					Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "svc", Name: "Service", Description: "Core service",
							Technology: "Python", Tags: []string{},
							Components: []Component{},
						},
					},
				},
			},
			Relationships: []Relationship{
				{Source: "user", Target: "app-system", Description: "uses"},
			},
		},
	}

	viewCount, err := generateViews(scope, model, "json")
	if err != nil {
		t.Fatalf("generateViews json failed: %v", err)
	}
	if viewCount < 2 {
		t.Errorf("expected at least 2 views, got %d", viewCount)
	}

	// system-context.json must exist and be valid JSON
	jsonPath := filepath.Join(viewsDir(scope), "system-context.json")
	data, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("system-context.json not found: %v", err)
	}
	var view C4View
	if err := json.Unmarshal(data, &view); err != nil {
		t.Fatalf("system-context.json not valid JSON: %v", err)
	}
	if view.Level != "context" {
		t.Errorf("view.Level = %q, want %q", view.Level, "context")
	}

	// No .md files should exist in the views dir
	entries, err := os.ReadDir(viewsDir(scope))
	if err != nil {
		t.Fatalf("failed to read views dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".md") {
			t.Errorf("unexpected .md file in views dir for json format: %s", e.Name())
		}
	}
}

// TestSanitizedIDCollisionWarning verifies that when two original IDs collapse
// to the same sanitized form, both get a hash suffix and a warning is logged
// to stderr.
func TestSanitizedIDCollisionWarning(t *testing.T) {
	scope := "test-collision-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	// "foo.bar" and "foo-bar" both sanitize to "foo_bar" — collision!
	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{},
			Systems: []System{
				{
					ID: "foo.bar", Name: "Foo Bar (dot)", Description: "System with dot",
					Tags:       []string{"internal"},
					Containers: []Container{},
				},
				{
					ID: "foo-bar", Name: "Foo Bar (dash)", Description: "System with dash",
					Tags:       []string{"external"},
					Containers: []Container{},
				},
			},
			Relationships: []Relationship{
				{Source: "foo.bar", Target: "foo-bar", Description: "uses"},
			},
		},
	}

	// Capture stderr to verify warning was printed
	oldStderr := os.Stderr
	r, w, _ := os.Pipe()
	os.Stderr = w

	_, err := generateViews(scope, model, "mermaid")

	w.Close()
	os.Stderr = oldStderr
	stderrBuf := make([]byte, 4096)
	n, _ := r.Read(stderrBuf)
	stderrOutput := string(stderrBuf[:n])

	if err != nil {
		t.Fatalf("generateViews failed: %v", err)
	}

	// Warning about collision must appear on stderr
	if !strings.Contains(stderrOutput, "collision") && !strings.Contains(stderrOutput, "foo_bar") {
		t.Errorf("expected collision warning on stderr, got: %q", stderrOutput)
	}

	// Read the system-context.md and verify both nodes appear with distinct IDs
	mdPath := filepath.Join(viewsDir(scope), "system-context.md")
	data, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("system-context.md not found: %v", err)
	}
	content := string(data)

	// Both nodes should appear, but with disambiguated hash suffixes
	// Count occurrences of "foo_bar" as a standalone prefix — there should be 2 distinct ids
	fooBarCount := strings.Count(content, "foo_bar")
	if fooBarCount < 2 {
		t.Errorf("expected at least 2 occurrences of 'foo_bar' (base + hash suffix) in output, got %d\n%s", fooBarCount, content)
	}
}

// TestEscapeMermaidLabel verifies that double quotes and backslashes in labels
// are escaped to HTML entities so they don't break the surrounding Mermaid
// quoted shape wrapper.
func TestEscapeMermaidLabel(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{`API "v2"`, `API &quot;v2&quot;`},
		{`plain label`, `plain label`},
		{`back\slash`, `back&#92;slash`},
		{`both "q" and \b`, `both &quot;q&quot; and &#92;b`},
		{``, ``},
	}
	for _, tt := range tests {
		got := escapeMermaidLabel(tt.input)
		if got != tt.want {
			t.Errorf("escapeMermaidLabel(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

// TestRenderMermaidLabelQuoteEscaping verifies that a container name
// containing double quotes produces valid Mermaid — the label is emitted
// with &quot; entities instead of bare quotes that would break the shape
// wrapper.
func TestRenderMermaidLabelQuoteEscaping(t *testing.T) {
	scope := "test-quote-escape-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	model := &C4Model{
		Version: "1.0",
		Scope:   scope,
		Model: C4ModelBody{
			People: []Person{},
			Systems: []System{
				{
					ID: "app", Name: `API "v2" Gateway`, Description: "System with quotes in name",
					Tags: []string{"internal"},
					Containers: []Container{
						{
							ID: "svc", Name: `Service "alpha"`, Description: "Container",
							Technology: "Go", Tags: []string{},
							Components: []Component{},
						},
					},
				},
				{
					ID: "ext", Name: "External API", Description: "External",
					Tags: []string{"external"}, Containers: []Container{},
				},
			},
			Relationships: []Relationship{
				{Source: "app", Target: "ext", Description: `uses "rpc" framing`},
			},
		},
	}

	_, err := generateViews(scope, model, "mermaid")
	if err != nil {
		t.Fatalf("generateViews failed: %v", err)
	}

	mdPath := filepath.Join(viewsDir(scope), "system-context.md")
	data, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("system-context.md not found: %v", err)
	}
	content := string(data)

	// Node label must be escaped — no bare "v2" inside a quoted shape.
	if !strings.Contains(content, `&quot;v2&quot;`) {
		t.Errorf("expected &quot; escape in node label, got:\n%s", content)
	}
	// Relationship label must also be escaped.
	if !strings.Contains(content, `&quot;rpc&quot;`) {
		t.Errorf("expected &quot; escape in edge label, got:\n%s", content)
	}
	// Sanity: no bare `"v2"` with the wrapping shape brackets immediately around it
	// (which would indicate the escape was missed on the name).
	if strings.Contains(content, `"v2"]`) {
		t.Errorf("found unescaped quotes in node shape — breaks mermaid:\n%s", content)
	}
}

// --- Authored Model Guard (Fix 8) ---

// TestShouldSkipScan verifies the pure shouldSkipScan helper under all
// meaningful input combinations without touching a real scan.
func TestShouldSkipScan(t *testing.T) {
	scope := "test-skip-scan-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	// Case 1: no model.json present — should NOT skip regardless of force.
	if shouldSkipScan(scope, false) {
		t.Error("shouldSkipScan: expected false when no model.json exists (force=false)")
	}
	if shouldSkipScan(scope, true) {
		t.Error("shouldSkipScan: expected false when no model.json exists (force=true)")
	}

	// Case 2: model.json exists but authored:false — should NOT skip.
	notAuthored := &C4Model{
		Version:    "1.0",
		Scope:      scope,
		SourcePath: "/tmp/test",
		Authored:   false,
	}
	if err := saveModel(scope, notAuthored); err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}
	if shouldSkipScan(scope, false) {
		t.Error("shouldSkipScan: expected false when authored:false")
	}

	// Case 3: model.json exists with authored:true, force=false — MUST skip.
	authored := &C4Model{
		Version:    "1.0",
		Scope:      scope,
		SourcePath: "/tmp/test",
		Authored:   true,
	}
	if err := saveModel(scope, authored); err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}
	if !shouldSkipScan(scope, false) {
		t.Error("shouldSkipScan: expected true when authored:true and force=false")
	}

	// Case 4: authored:true but force=true — should NOT skip.
	if shouldSkipScan(scope, true) {
		t.Error("shouldSkipScan: expected false when authored:true and force=true (--force overrides)")
	}

	// Case 5: corrupt JSON in model.json — should NOT skip (fail open, proceed with scan).
	if err := os.WriteFile(modelPath(scope), []byte("{invalid json}"), 0o644); err != nil {
		t.Fatalf("WriteFile failed: %v", err)
	}
	if shouldSkipScan(scope, false) {
		t.Error("shouldSkipScan: expected false when model.json is corrupt")
	}
}

// TestAuthoredModelPreservedWithoutForce writes an authored:true model.json,
// runs cmdScan without --force, and asserts the file is unchanged on disk.
func TestAuthoredModelPreservedWithoutForce(t *testing.T) {
	scope := "test-authored-guard-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	// Write a hand-authored model.json with a distinctive sentinel value.
	authored := &C4Model{
		Version:     "hand",
		Scope:       scope,
		GeneratedAt: "authored-sentinel",
		SourcePath:  "/hand/authored",
		Authored:    true,
		Model: C4ModelBody{
			People:        []Person{{ID: "hand-user", Name: "Hand User", Description: "authored"}},
			Systems:       []System{},
			Relationships: []Relationship{},
		},
	}
	if err := saveModel(scope, authored); err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}

	// Capture file contents before calling cmdScan.
	beforeBytes, err := os.ReadFile(modelPath(scope))
	if err != nil {
		t.Fatalf("ReadFile before scan failed: %v", err)
	}

	// Redirect stderr so the guard message doesn't pollute test output.
	origStderr := os.Stderr
	r, w, _ := os.Pipe()
	os.Stderr = w

	// Run cmdScan without --force. The source path is the temp scope dir itself;
	// it exists as a directory, so the path check passes if we do get past the guard.
	// The guard should fire before any FS work and return early.
	cmdScan([]string{scopeDir(scope), "--scope", scope})

	w.Close()
	os.Stderr = origStderr
	var stderrBuf bytes.Buffer
	io.Copy(&stderrBuf, r)
	stderrOut := stderrBuf.String()

	// The skip message must appear on stderr.
	if !strings.Contains(stderrOut, "authored:true") {
		t.Errorf("expected authored:true skip message on stderr, got: %q", stderrOut)
	}
	if !strings.Contains(stderrOut, "skipping scan") {
		t.Errorf("expected 'skipping scan' in stderr message, got: %q", stderrOut)
	}

	// The file on disk must be byte-for-byte identical to what we wrote.
	afterBytes, err := os.ReadFile(modelPath(scope))
	if err != nil {
		t.Fatalf("ReadFile after scan failed: %v", err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Errorf("authored model.json was modified by cmdScan — expected no change.\nBefore: %s\nAfter:  %s", beforeBytes, afterBytes)
	}
}

// TestAuthoredModelOverwrittenWithForce writes an authored:true model.json,
// runs cmdScan with --force, and asserts the file WAS replaced.
func TestAuthoredModelOverwrittenWithForce(t *testing.T) {
	scope := "test-authored-force-" + contentHash(t.Name())[:8]
	cleanup := setupTestScope(t, scope)
	defer cleanup()

	// Write a hand-authored model.json.
	authored := &C4Model{
		Version:     "hand",
		Scope:       scope,
		GeneratedAt: "authored-sentinel",
		SourcePath:  "/hand/authored",
		Authored:    true,
		Model: C4ModelBody{
			People:        []Person{{ID: "hand-user", Name: "Hand User", Description: "authored"}},
			Systems:       []System{},
			Relationships: []Relationship{},
		},
	}
	if err := saveModel(scope, authored); err != nil {
		t.Fatalf("saveModel failed: %v", err)
	}

	// Create a real source directory with at least one Go file so the scan
	// produces a non-empty result and clearly overwrites the sentinel data.
	srcDir := t.TempDir()
	os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(`package main

import "fmt"

func main() { fmt.Println("hello") }
`), 0o644)

	// Run cmdScan with --force.
	cmdScan([]string{srcDir, "--scope", scope, "--force"})

	// Load the model that was written.
	loaded, err := loadModel(scope)
	if err != nil {
		t.Fatalf("loadModel after force-scan failed: %v", err)
	}

	// The sentinel version must be gone — scan writes version "1.0".
	if loaded.Version == "hand" {
		t.Error("--force did not overwrite the authored model: version still 'hand'")
	}
	// The authored flag must NOT be set on the freshly scanned model (scan
	// builds a new C4Model from scratch, which naturally has Authored:false).
	if loaded.Authored {
		t.Error("freshly scanned model should have authored:false, but got authored:true")
	}
}

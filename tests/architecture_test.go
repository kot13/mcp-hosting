package tests

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestDomainLayerHasNoTransportImports enforces the dependency rule from FR-001
// and the constitution: domain packages must not know about HTTP adapters.
func TestDomainLayerHasNoTransportImports(t *testing.T) {
	domainPackages := []string{
		filepath.Join("..", "internal", "platform", "account"),
		filepath.Join("..", "internal", "platform", "site"),
		filepath.Join("..", "internal", "platform", "audit"),
		filepath.Join("..", "internal", "platform", "model"),
		filepath.Join("..", "internal", "platform", "capabilities"),
		filepath.Join("..", "internal", "platform", "ids"),
	}
	forbidden := []string{"net/http", "mcp-hosting/internal/httpapi", "database/sql"}

	for _, dir := range domainPackages {
		for _, file := range goFiles(t, dir) {
			imports := importsOf(t, file)
			for _, forbiddenImport := range forbidden {
				if imports[forbiddenImport] {
					t.Fatalf("%s imports %q: domain layer must stay transport independent", file, forbiddenImport)
				}
			}
		}
	}
}

// TestSQLiteDriverIsIsolated ensures the only external dependency of stage 001 is
// used by a single adapter package (ADR-0002).
// TestMCPHandlersDoNotTouchStorage proves the MCP adapter goes through domain
// services only (ADR-0023 §1).
func TestMCPHandlersDoNotTouchStorage(t *testing.T) {
	forbidden := []string{
		"database/sql",
		"mcp-hosting/internal/storage/sqlite",
		"modernc.org/sqlite",
	}
	dir := filepath.Join("..", "internal", "platform", "mcpapi")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read mcpapi: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		imports := importsOf(t, path)
		for _, banned := range forbidden {
			if imports[banned] {
				t.Fatalf("%s imports %q; MCP tools must use domain services", path, banned)
			}
		}
	}
}

func TestSQLiteDriverIsIsolated(t *testing.T) {
	const driver = "modernc.org/sqlite"
	root := ".."
	// ADR-0002 keeps the SQLite driver inside storage adapters. Analytics has
	// its own database and is the second isolated adapter (ADR-0028).
	allowedDirs := []string{
		filepath.Join(root, "internal", "storage", "sqlite"),
		filepath.Join(root, "internal", "platform", "analytics"),
	}

	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".cache", ".git", "bin", "dist", "node_modules", "data":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		if importsOf(t, path)[driver] {
			absolute, err := filepath.Abs(path)
			if err != nil {
				return err
			}
			allowed := false
			for _, allowedDir := range allowedDirs {
				allowedAbsolute, err := filepath.Abs(allowedDir)
				if err != nil {
					return err
				}
				if strings.HasPrefix(absolute, allowedAbsolute+string(os.PathSeparator)) {
					allowed = true
					break
				}
			}
			if !allowed {
				t.Fatalf("%s imports %q; only isolated storage adapters may depend on the driver", path, driver)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestKnowledgePackageIsSingleOwner enforces FR-211/212: mcpapi must obtain
// instruction text from the agentknowledge package rather than carrying its own
// copy, and the agentknowledge package is the only owner of embedded knowledge.
func TestKnowledgePackageIsSingleOwner(t *testing.T) {
	// The knowledge package embeds the canonical topics.
	knowledgeDir := filepath.Join("..", "internal", "platform", "agentknowledge")
	kgFiles := goFiles(t, knowledgeDir)
	foundEmbed := false
	for _, f := range kgFiles {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if strings.Contains(string(src), "embed") && strings.Contains(string(src), "content/*.md") {
			foundEmbed = true
		}
		// Knowledge content must carry no provisioning/management token values.
		if strings.Contains(string(src), "mch_") {
			t.Fatalf("%s contains a token-like value", f)
		}
	}
	if !foundEmbed {
		t.Fatal("agentknowledge package must embed content/*.md")
	}

	// mcpapi must depend on agentknowledge (it consumes the manifest and topics).
	mcpapiDir := filepath.Join("..", "internal", "platform", "mcpapi")
	depends := false
	for _, f := range goFiles(t, mcpapiDir) {
		if importsOf(t, f)["mcp-hosting/internal/platform/agentknowledge"] {
			depends = true
		}
	}
	if !depends {
		t.Fatal("mcpapi must import agentknowledge (single owner of instruction text)")
	}
}

func goFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		files = append(files, filepath.Join(dir, entry.Name()))
	}
	return files
}

func importsOf(t *testing.T, file string) map[string]bool {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	imports := make(map[string]bool, len(parsed.Imports))
	for _, spec := range parsed.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			t.Fatalf("unquote import in %s: %v", file, err)
		}
		imports[path] = true
	}
	return imports
}

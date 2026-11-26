package agentknowledge_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/agentknowledge"
)

func TestMaterializeProjectInstructionsCreatesAGENTS(t *testing.T) {
	root := t.TempDir()
	payload := agentknowledge.New().ProjectInstructionsPayload()

	status, err := agentknowledge.MaterializeProjectInstructions(root, payload)
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if status != agentknowledge.MergeCreated {
		t.Fatalf("status = %q, want %q", status, agentknowledge.MergeCreated)
	}
	written, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatalf("read AGENTS.md: %v", err)
	}
	if string(written) != payload.Content {
		t.Fatalf("AGENTS.md differs from payload")
	}
}

func TestMaterializeProjectInstructionsPreservesUserBytesAndIsIdempotent(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "AGENTS.md")
	user := []byte("# user-owned\r\nkeep exactly\r\n")
	if err := os.WriteFile(target, user, 0o640); err != nil {
		t.Fatalf("seed AGENTS.md: %v", err)
	}
	payload := agentknowledge.New().ProjectInstructionsPayload()

	status, err := agentknowledge.MaterializeProjectInstructions(root, payload)
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if status != agentknowledge.MergeAppended {
		t.Fatalf("append status = %q", status)
	}
	first, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read appended AGENTS.md: %v", err)
	}
	if !strings.HasPrefix(string(first), string(user)) {
		t.Fatalf("user bytes changed: %q", first)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat AGENTS.md: %v", err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %o, want 640", info.Mode().Perm())
	}

	status, err = agentknowledge.MaterializeProjectInstructions(root, payload)
	if err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if status != agentknowledge.MergeUnchanged {
		t.Fatalf("repeat status = %q", status)
	}
	second, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read repeated AGENTS.md: %v", err)
	}
	if string(second) != string(first) {
		t.Fatal("idempotent materialization changed bytes")
	}
}

func TestMaterializeProjectInstructionsDoesNotWriteDamagedMarkers(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "AGENTS.md")
	damaged := []byte("# user\n<!-- mcp-hosting:begin -->\nmissing end\n")
	if err := os.WriteFile(target, damaged, 0o644); err != nil {
		t.Fatalf("seed damaged AGENTS.md: %v", err)
	}

	status, err := agentknowledge.MaterializeProjectInstructions(root, agentknowledge.New().ProjectInstructionsPayload())
	if err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if status != agentknowledge.MergeManualRequired {
		t.Fatalf("status = %q, want manual_merge_required", status)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read damaged AGENTS.md: %v", err)
	}
	if string(after) != string(damaged) {
		t.Fatal("damaged file was rewritten")
	}
}

func TestMaterializeProjectInstructionsRejectsTamperedPayload(t *testing.T) {
	root := t.TempDir()
	payload := agentknowledge.New().ProjectInstructionsPayload()
	payload.Content += "tampered\n"

	_, err := agentknowledge.MaterializeProjectInstructions(root, payload)
	if !errors.Is(err, agentknowledge.ErrInvalidProjectInstructions) {
		t.Fatalf("error = %v, want ErrInvalidProjectInstructions", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "AGENTS.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("tampered payload wrote a file: %v", statErr)
	}
}

func TestMaterializeProjectInstructionsRejectsExternalSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	payload := agentknowledge.New().ProjectInstructionsPayload()
	payload.Path = filepath.Join("escape", "AGENTS.md")

	_, err := agentknowledge.MaterializeProjectInstructions(root, payload)
	if !errors.Is(err, agentknowledge.ErrUnsafeMaterializationTarget) {
		t.Fatalf("error = %v, want ErrUnsafeMaterializationTarget", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "AGENTS.md")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("materializer escaped project root: %v", statErr)
	}
}

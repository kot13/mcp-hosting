package agentknowledge

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrUnsafeMaterializationTarget means the requested project path is outside
// the selected root, resolves through an external symlink, or targets a symlink
// or non-regular file. Coding clients must stop instead of requesting broader
// filesystem privileges (FR-232).
var ErrUnsafeMaterializationTarget = errors.New("unsafe materialization target")

// ErrInvalidProjectInstructions means the payload was altered or does not
// implement the managed-block-v1 contract returned by the server.
var ErrInvalidProjectInstructions = errors.New("invalid project instructions")

// MaterializeProjectInstructions is the filesystem reference implementation
// for coding clients (FR-230–233). The MCP server never calls it and never gains
// access to the client's project. Paths are constrained by os.Root, and updates
// are written to a temporary file in the same directory followed by rename.
func MaterializeProjectInstructions(projectRoot string, payload ProjectInstructions) (MergeStatus, error) {
	if !payload.Required || payload.Status != "materialization_required" || payload.Strategy != BlockStrategy {
		return MergeManualRequired, fmt.Errorf("%w: unsupported materialization contract", ErrInvalidProjectInstructions)
	}
	if payload.Digest != digestOf(payload.Content) {
		return MergeManualRequired, fmt.Errorf("%w: content digest mismatch", ErrInvalidProjectInstructions)
	}
	if payload.BeginMark != BlockBegin || payload.EndMark != BlockEnd {
		return MergeManualRequired, fmt.Errorf("%w: marker mismatch", ErrInvalidProjectInstructions)
	}
	rel, err := safeRelativePath(payload.Path)
	if err != nil {
		return MergeManualRequired, err
	}

	root, err := os.OpenRoot(projectRoot)
	if err != nil {
		return MergeManualRequired, fmt.Errorf("open project root: %w", err)
	}
	defer root.Close()

	var existing []byte
	mode := os.FileMode(0o644)
	info, statErr := root.Lstat(rel)
	switch {
	case statErr == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return MergeManualRequired, fmt.Errorf("%w: %s is not a regular file", ErrUnsafeMaterializationTarget, payload.Path)
		}
		mode = info.Mode().Perm()
		existing, err = root.ReadFile(rel)
		if err != nil {
			return MergeManualRequired, fmt.Errorf("read %s: %w", payload.Path, err)
		}
	case errors.Is(statErr, os.ErrNotExist):
		// Creation is handled by the same atomic temp-file path as replacement.
	default:
		return MergeManualRequired, fmt.Errorf("%w: inspect %s: %v", ErrUnsafeMaterializationTarget, payload.Path, statErr)
	}

	merged, status, err := ApplyManagedBlock(existing, payload.Content)
	if err != nil {
		return MergeManualRequired, err
	}
	if status == MergeManualRequired || status == MergeUnchanged {
		return status, nil
	}
	if err := atomicWriteRoot(root, rel, merged, mode); err != nil {
		return MergeManualRequired, fmt.Errorf("materialize %s: %w", payload.Path, err)
	}
	return status, nil
}

func safeRelativePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" || filepath.IsAbs(path) {
		return "", fmt.Errorf("%w: path must be relative", ErrUnsafeMaterializationTarget)
	}
	clean := filepath.Clean(path)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: path escapes project root", ErrUnsafeMaterializationTarget)
	}
	return clean, nil
}

func atomicWriteRoot(root *os.Root, target string, body []byte, mode os.FileMode) error {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fmt.Errorf("generate temporary name: %w", err)
	}
	dir := filepath.Dir(target)
	temp := filepath.Join(dir, "."+filepath.Base(target)+".tmp-"+hex.EncodeToString(nonce[:]))
	file, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	keep := false
	defer func() {
		_ = file.Close()
		if !keep {
			_ = root.Remove(temp)
		}
	}()
	if _, err := file.Write(body); err != nil {
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := file.Chmod(mode); err != nil {
		return fmt.Errorf("set temporary mode: %w", err)
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := root.Rename(temp, target); err != nil {
		return fmt.Errorf("rename temporary file: %w", err)
	}
	keep = true
	return nil
}

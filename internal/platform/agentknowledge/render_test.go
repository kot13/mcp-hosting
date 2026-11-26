package agentknowledge

import (
	"strings"
	"testing"
)

const testBlock = "<!-- mcp-hosting:begin knowledge=v1 digest=sha256:abc -->\n# managed\nbody\n<!-- mcp-hosting:end -->\n"

// fixedBlock returns a block string that differs from testBlock by its body.
func fixedBlock(body string) string {
	return "<!-- mcp-hosting:begin knowledge=v1 digest=sha256:abc -->\n" + body + "\n<!-- mcp-hosting:end -->\n"
}

func TestApplyCreated(t *testing.T) {
	out, st, err := ApplyManagedBlock(nil, testBlock)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if st != MergeCreated {
		t.Fatalf("status = %v, want created", st)
	}
	if string(out) != testBlock {
		t.Fatalf("out = %q, want block", out)
	}
}

func TestApplyReplacesSingleBlock(t *testing.T) {
	existing := "# user top\n\n" + fixedBlock("old") + "\n# user bottom\n"
	want := "# user top\n\n" + fixedBlock("new") + "\n# user bottom\n"
	out, st, err := ApplyManagedBlock([]byte(existing), fixedBlock("new"))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if st != MergeReplaced {
		t.Fatalf("status = %v, want updated", st)
	}
	if string(out) != want {
		t.Fatalf("out mismatch:\n%q\nwant:\n%q", out, want)
	}
}

func TestApplyAppendsWhenNoBlock(t *testing.T) {
	existing := "# user content\n"
	out, st, err := ApplyManagedBlock([]byte(existing), testBlock)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if st != MergeAppended {
		t.Fatalf("status = %v, want appended", st)
	}
	// User content preserved byte-for-byte, then a blank line, then the block.
	if !strings.HasPrefix(string(out), "# user content\n\n") {
		t.Fatalf("user content must be preserved at front: %q", out)
	}
	if !strings.HasSuffix(string(out), testBlock) {
		t.Fatalf("block must be appended: %q", out)
	}
}

func TestApplyIdempotent(t *testing.T) {
	existing := "# top\n\n" + testBlock + "\n# bottom\n"
	out, st, err := ApplyManagedBlock([]byte(existing), testBlock)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if st != MergeUnchanged {
		t.Fatalf("status = %v, want unchanged", st)
	}
	if string(out) != existing {
		t.Fatalf("idempotent apply must not change bytes")
	}
}

func TestApplyManualWhenDamagedMarkers(t *testing.T) {
	cases := map[string]string{
		"double begin":      "<!-- mcp-hosting:begin -->\n<!-- mcp-hosting:begin -->\nbody\n<!-- mcp-hosting:end -->\n",
		"double end":        "<!-- mcp-hosting:begin -->\nbody\n<!-- mcp-hosting:end -->\n<!-- mcp-hosting:end -->\n",
		"end before begin":  "<!-- mcp-hosting:end -->\n<!-- mcp-hosting:begin -->\n",
		"only begin":        "...<!-- mcp-hosting:begin -->...",
		"only end":          "...<!-- mcp-hosting:end -->...",
		"nested":            "<!-- mcp-hosting:begin --><!-- mcp-hosting:begin -->body<!-- mcp-hosting:end --><!-- mcp-hosting:end -->",
		"midline begin":     "intro text <!-- mcp-hosting:begin knowledge=v1 -->\nbody\n<!-- mcp-hosting:end -->\n",
		"unclosed begin":    "<!-- mcp-hosting:begin knowledge=v1\nbody\n<!-- mcp-hosting:end -->\n",
		"content after end": "<!-- mcp-hosting:begin -->\nbody\n<!-- mcp-hosting:end --> trailing\n",
	}
	for name, existing := range cases {
		out, st, err := ApplyManagedBlock([]byte(existing), testBlock)
		if err != nil {
			t.Fatalf("%s: err: %v", name, err)
		}
		if st != MergeManualRequired {
			t.Fatalf("%s: status = %v, want manual_merge_required", name, st)
		}
		if string(out) != existing {
			t.Fatalf("%s: bytes must be unchanged on manual merge", name)
		}
	}
}

func TestApplyAppendPreservesTrailingNewlines(t *testing.T) {
	// The user's trailing newlines must never be stripped (FR-231).
	user := "# user content\n\n\n"
	out, st, err := ApplyManagedBlock([]byte(user), testBlock)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if st != MergeAppended {
		t.Fatalf("status = %v, want appended", st)
	}
	// The original user bytes must appear verbatim as a prefix.
	if !strings.HasPrefix(string(out), user) {
		t.Fatalf("user trailing newlines were modified:\n got %q\n want prefix %q", out, user)
	}
	// And the block is appended with a separating blank line.
	if !strings.HasSuffix(string(out), testBlock) {
		t.Fatalf("block not appended: %q", out)
	}
}

func TestApplyKeepsUserTextByteForByte(t *testing.T) {
	// Include unusual but valid user content, including newlines and a trailing
	// line without a newline.
	user := "çâ€” # Weird\r\nuser text, keep exactly!\r\n\r\ntrailing no newline"
	existing := user + "\n\n" + testBlock
	out, _, err := ApplyManagedBlock([]byte(existing), fixedBlock("changed"))
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !strings.HasPrefix(string(out), user+"\n\n") {
		t.Fatalf("user bytes changed: %q", out)
	}
}

func TestApplyManagedBlockDowngradeRemovesStaleCapabilityClaim(t *testing.T) {
	old := "<!-- mcp-hosting:begin knowledge=v1 digest=sha256:old -->\n" +
		"# old platform block\nexperimental_ssr is available\n" +
		"<!-- mcp-hosting:end -->\n"
	existing := "# user-owned\n\n" + old
	current := New().RenderAgentsMD()

	out, status, err := ApplyManagedBlock([]byte(existing), current)
	if err != nil {
		t.Fatalf("apply current knowledge: %v", err)
	}
	if status != MergeReplaced {
		t.Fatalf("status = %q, want updated", status)
	}
	if strings.Contains(string(out), "experimental_ssr is available") {
		t.Fatal("downgrade left a stale capability claim in the managed block")
	}
	if !strings.HasPrefix(string(out), "# user-owned\n\n") {
		t.Fatal("downgrade changed user-owned content")
	}
}

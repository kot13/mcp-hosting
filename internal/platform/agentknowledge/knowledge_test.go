package agentknowledge

import (
	"strings"
	"testing"
)

func TestManifestFieldsAreDistinct(t *testing.T) {
	p := New()
	m := p.Manifest()
	if m.ContractVersion == "" || m.KnowledgeRevision == "" || m.KnowledgeDigest == "" {
		t.Fatalf("manifest fields must be non-empty: %+v", m)
	}
	if m.Profile != Profile {
		t.Fatalf("profile = %q, want %q", m.Profile, Profile)
	}
	if !strings.HasPrefix(m.KnowledgeDigest, "sha256:") {
		t.Fatalf("digest must be sha256-prefixed: %q", m.KnowledgeDigest)
	}
	if m.TopicCount != len(topicOrder) {
		t.Fatalf("topic_count = %d, want %d", m.TopicCount, len(topicOrder))
	}
}

func TestDigestIsStable(t *testing.T) {
	p := New()
	a := p.Digest()
	b := p.Digest()
	if a != b {
		t.Fatalf("digest not stable: %q vs %q", a, b)
	}
}

func TestIndexCoversAllTopics(t *testing.T) {
	p := New()
	idx := p.Index()
	if len(idx) != len(topicOrder) {
		t.Fatalf("index len = %d, want %d", len(idx), len(topicOrder))
	}
	seen := map[string]bool{}
	for _, tp := range idx {
		if seen[tp.ID] {
			t.Fatalf("duplicate topic %q", tp.ID)
		}
		seen[tp.ID] = true
		if tp.Revision != KnowledgeRevision {
			t.Fatalf("topic %q revision = %q", tp.ID, tp.Revision)
		}
		if !strings.HasPrefix(tp.Digest, "sha256:") {
			t.Fatalf("topic %q digest not prefixed", tp.ID)
		}
		if tp.URI != TopicURI(TopicID(tp.ID)) {
			t.Fatalf("topic %q uri mismatch", tp.ID)
		}
		if tp.SizeBytes <= 0 {
			t.Fatalf("topic %q empty", tp.ID)
		}
	}
	for _, id := range topicOrder {
		if !seen[string(id)] {
			t.Fatalf("index missing topic %q", id)
		}
	}
}

func TestSelectDefaultsToBootstrap(t *testing.T) {
	p := New()
	res := p.Select(SelectRequest{})
	if len(res.Unknown) != 0 {
		t.Fatalf("unexpected unknown: %v", res.Unknown)
	}
	if len(res.Topics) != len(BootstrapTopics) {
		t.Fatalf("bootstrap len = %d, want %d", len(res.Topics), len(BootstrapTopics))
	}
	// The bootstrap set, sorted into canonical order.
	want := sortedByRank(BootstrapTopics)
	for i, tp := range res.Topics {
		if tp.ID != string(want[i]) {
			t.Errorf("bootstrap[%d] = %q, want %q", i, tp.ID, want[i])
		}
	}
}

func sortedByRank(ids []TopicID) []TopicID {
	out := make([]TopicID, len(ids))
	copy(out, ids)
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if topicRank(string(out[j])) < topicRank(string(out[i])) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestSelectSpecificTopicsInCanonicalOrder(t *testing.T) {
	p := New()
	// Request in reverse order; result must be canonical.
	res := p.Select(SelectRequest{Topics: []string{"security", "quickstart", "security"}})
	if len(res.Unknown) != 0 {
		t.Fatalf("unexpected unknown: %v", res.Unknown)
	}
	if len(res.Topics) != 2 {
		t.Fatalf("len = %d, want 2", len(res.Topics))
	}
	if res.Topics[0].ID != "quickstart" || res.Topics[1].ID != "security" {
		t.Fatalf("order = %v, want [quickstart security]", []string{res.Topics[0].ID, res.Topics[1].ID})
	}
}

func TestSelectReportsUnknown(t *testing.T) {
	p := New()
	res := p.Select(SelectRequest{Topics: []string{"nope", "quickstart"}})
	if len(res.Unknown) != 1 || res.Unknown[0] != "nope" {
		t.Fatalf("unknown = %v, want [nope]", res.Unknown)
	}
	if len(res.Topics) != 1 || res.Topics[0].ID != "quickstart" {
		t.Fatalf("topics = %v", res.Topics)
	}
}

func TestSelectRespectsCap(t *testing.T) {
	p := New()
	var many []string
	for _, id := range topicOrder {
		many = append(many, string(id))
	}
	res := p.Select(SelectRequest{Topics: many, MaxTopics: 3})
	if len(res.Topics) != 3 {
		t.Fatalf("cap len = %d, want 3", len(res.Topics))
	}
	// First three canonical topics.
	for i, id := range []string{"quickstart", "website-bundle", "deployment"} {
		if res.Topics[i].ID != id {
			t.Fatalf("topics[%d] = %q, want %q", i, res.Topics[i].ID, id)
		}
	}
}

func TestTopicBodyErrorOnUnknown(t *testing.T) {
	p := New()
	if _, err := p.TopicBody("nope"); err == nil {
		t.Fatal("expected error for unknown topic")
	} else {
		var ue *UnknownTopicError
		if !isUnknown(err, &ue) {
			t.Fatalf("wrong error type %T", err)
		}
	}
}

func TestRenderAgentsMDWithinBudget(t *testing.T) {
	p := New()
	block := p.RenderAgentsMD()
	const budget = 8 * 1024
	if len(block) > budget {
		t.Fatalf("block = %d bytes, exceeds %d", len(block), budget)
	}
	if !strings.Contains(block, BlockBegin) || !strings.Contains(block, BlockEnd) {
		t.Fatal("block must contain begin/end markers")
	}
	// A digest must be embedded in the begin marker.
	if !strings.Contains(block, "digest=sha256:") {
		t.Fatal("begin marker must embed a digest")
	}
}

func TestProjectInstructionsPayload(t *testing.T) {
	p := New()
	pi := p.ProjectInstructionsPayload()
	if pi.Path != AgentsMDFile {
		t.Fatalf("path = %q", pi.Path)
	}
	if pi.Strategy != BlockStrategy {
		t.Fatalf("strategy = %q", pi.Strategy)
	}
	if pi.Status != "materialization_required" {
		t.Fatalf("status = %q", pi.Status)
	}
	if !pi.Required {
		t.Fatal("required must be true")
	}
	// Path must be relative and well-formed (FR-226).
	if strings.Contains(pi.Path, "..") || strings.Contains(pi.Path, "/") {
		t.Fatalf("path must be a bare relative name: %q", pi.Path)
	}
}

func isUnknown(err error, target **UnknownTopicError) bool {
	ue, ok := err.(*UnknownTopicError)
	if ok {
		*target = ue
	}
	return ok
}

// TestTopicsAreGeneratedFromCanonicalFacts proves the structured contract facts
// are the single source and the generated topics render them (FR-211/225): no
// hand-edited topic may drift from the error catalog, bundle rules, workflow or
// policies.
func TestTopicsAreGeneratedFromCanonicalFacts(t *testing.T) {
	p := New()

	errorsTopic, err := p.TopicBody(TopicErrors)
	if err != nil {
		t.Fatalf("errors topic: %v", err)
	}
	for _, e := range p.ErrorCatalog() {
		if !strings.Contains(errorsTopic, "`"+e.Code+"`") {
			t.Fatalf("errors topic does not render code %q", e.Code)
		}
	}

	bundleTopic, err := p.TopicBody(TopicWebsiteBundle)
	if err != nil {
		t.Fatalf("website-bundle topic: %v", err)
	}
	for _, rule := range p.BundleRules() {
		if !strings.Contains(bundleTopic, rule) {
			t.Fatalf("website-bundle topic does not render rule %q", rule)
		}
	}

	quickstart, err := p.TopicBody(TopicQuickstart)
	if err != nil {
		t.Fatalf("quickstart topic: %v", err)
	}
	for _, step := range p.Workflow() {
		if !strings.Contains(quickstart, step) {
			t.Fatalf("quickstart topic does not render workflow step %q", step)
		}
	}
}

func TestExamplesTopicRendersCanonicalFixtures(t *testing.T) {
	p := New()
	topic, err := p.TopicBody(TopicExamples)
	if err != nil {
		t.Fatalf("examples topic: %v", err)
	}
	for _, fixture := range []string{"plain", "astro", "vite"} {
		body, err := p.Example(fixture)
		if err != nil {
			t.Fatalf("example %s: %v", fixture, err)
		}
		if !strings.Contains(topic, body) {
			t.Fatalf("examples topic does not render canonical %s fixture", fixture)
		}
	}
}

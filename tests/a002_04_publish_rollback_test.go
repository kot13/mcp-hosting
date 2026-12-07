package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A002-04: publish is idempotent, concurrent CAS has at most one winner and
// rollback restores the previous HTML.
func TestA002_04_PublishRollbackAndCAS(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Release Site", "releases")

	plain, _ := h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	astro, _ := h.deployBundle(admin, siteID, zipFixture(t, "astro"))
	vite, published := h.deployBundle(admin, siteID, zipFixture(t, "vite"))
	if published.Site.ActiveDeploymentID != vite.ID {
		t.Fatalf("active after sequential publishes = %s, want %s", published.Site.ActiveDeploymentID, vite.ID)
	}
	if plain.ID == astro.ID || astro.ID == vite.ID {
		t.Fatal("deployments must have distinct IDs")
	}

	// Repeated publish of the active deployment is idempotent.
	repeat := h.publishDeployment(admin, siteID, vite.ID, vite.ID)
	if repeat.Status != http.StatusOK {
		t.Fatalf("repeat publish: status=%d body=%s", repeat.Status, repeat)
	}
	var repeated publishEnvelope
	repeat.decode(t, &repeated)
	if repeated.Deployment.ID != vite.ID || repeated.Deployment.State != "active" {
		t.Fatalf("repeat publish result = %+v", repeated.Deployment)
	}
	if active := h.activeDeployment(admin, siteID); active != vite.ID {
		t.Fatalf("active changed on repeat publish: %s", active)
	}

	// Prepare two ready releases, then race their publishes with the same
	// expected version: exactly one CAS may win.
	fourthID := h.prepareAndUpload(admin, siteID, zipFixture(t, "plain"))
	extraID := h.prepareAndUpload(admin, siteID, zipFixture(t, "astro"))
	for _, readyID := range []string{fourthID, extraID} {
		if validated := h.validateDeployment(admin, siteID, readyID); validated.Status != http.StatusOK {
			t.Fatalf("validate %s: %s", readyID, validated)
		}
	}

	expected := vite.ID
	type result struct {
		status int
		body   []byte
		err    error
	}
	results := make(chan result, 2)
	var group sync.WaitGroup
	start := make(chan struct{})
	for _, candidate := range []string{fourthID, extraID} {
		candidate := candidate
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			status, body, _, err := h.rawRequest(http.MethodPost, managementHost,
				"/management/v1/sites/"+siteID+"/deployments/"+candidate+"/publish",
				map[string]any{"expected_active_deployment_id": expected}, withToken(admin))
			results <- result{status: status, body: body, err: err}
		}()
	}
	close(start)
	group.Wait()
	close(results)

	winners, conflicts := 0, 0
	for outcome := range results {
		if outcome.err != nil {
			t.Fatalf("publish request: %v", outcome.err)
		}
		switch outcome.status {
		case http.StatusOK:
			winners++
		case http.StatusConflict:
			conflicts++
			var envelope errorBody
			if err := json.Unmarshal(outcome.body, &envelope); err != nil {
				t.Fatal(err)
			}
			if envelope.Error.Code != "stale_active_deployment" {
				t.Fatalf("conflict code = %q body=%s", envelope.Error.Code, outcome.body)
			}
		default:
			t.Fatalf("unexpected publish status=%d body=%s", outcome.status, outcome.body)
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("winners=%d conflicts=%d", winners, conflicts)
	}
	activeAfterRace := h.activeDeployment(admin, siteID)
	if activeAfterRace != fourthID && activeAfterRace != extraID {
		t.Fatalf("active after concurrent publish = %s, want one of %s/%s", activeAfterRace, fourthID, extraID)
	}

	// Publishing a superseded release is not an implicit rollback.
	stale := h.publishDeployment(admin, siteID, astro.ID, activeAfterRace)
	if stale.Status != http.StatusConflict {
		t.Fatalf("stale publish: status=%d body=%s", stale.Status, stale)
	}
	if stale.errorCode() != "invalid_state" {
		t.Fatalf("stale publish code = %q", stale.errorCode())
	}

	rollbackPath := "/management/v1/sites/" + siteID + "/deployments/" + plain.ID + "/rollback"
	withoutExpected := h.request(http.MethodPost, managementHost, rollbackPath, map[string]any{}, withToken(admin))
	if withoutExpected.Status != http.StatusBadRequest || !strings.Contains(string(withoutExpected.Body), "expected_active_deployment_id") {
		t.Fatalf("rollback without expected active release: %s", withoutExpected)
	}
	session := h.mcpConnect(t, admin)
	rejected, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "rollback_deployment", Arguments: map[string]any{"site_id": siteID, "deployment_id": plain.ID},
	})
	if err != nil || !rejected.IsError || len(rejected.Content) == 0 {
		t.Fatalf("MCP accepted rollback without an expectation: %v", err)
	}
	details, ok := rejected.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(details.Text, "expected_active_deployment_id") {
		t.Fatalf("missing field is absent from MCP error: %+v", rejected.Content)
	}

	// Rollback to the first release.
	rollback := h.rollbackDeployment(admin, siteID, plain.ID, activeAfterRace)
	if rollback.Status != http.StatusOK {
		t.Fatalf("rollback: status=%d body=%s", rollback.Status, rollback)
	}
	var rolledBack publishEnvelope
	rollback.decode(t, &rolledBack)
	if rolledBack.Deployment.ID != plain.ID || rolledBack.Deployment.State != "active" {
		t.Fatalf("rollback result = %+v", rolledBack.Deployment)
	}
	if rolledBack.Site.ActiveDeploymentID != plain.ID {
		t.Fatalf("site active after rollback = %s", rolledBack.Site.ActiveDeploymentID)
	}
	root := h.siteGet("releases", "/")
	if root.Status != http.StatusOK || !contains(root.Body, `data-fixture="plain"`) {
		t.Fatalf("rolled back HTML: status=%d body=%s", root.Status, root)
	}

	// Rollback is idempotent for the active release.
	again := h.rollbackDeployment(admin, siteID, plain.ID, plain.ID)
	if again.Status != http.StatusOK {
		t.Fatalf("idempotent rollback: status=%d body=%s", again.Status, again)
	}

	// Unknown deployment and wrong expectation are rejected.
	missing := h.rollbackDeployment(admin, siteID, "dep_doesnotexist", plain.ID)
	if missing.Status != http.StatusNotFound {
		t.Fatalf("missing rollback: status=%d body=%s", missing.Status, missing)
	}
	wrongExpected := h.rollbackDeployment(admin, siteID, vite.ID, "dep_wrong")
	if wrongExpected.Status != http.StatusConflict {
		t.Fatalf("wrong expected rollback: status=%d body=%s", wrongExpected.Status, wrongExpected)
	}

	// Publish with Idempotency-Key replays the same result.
	fifthID := h.prepareAndUpload(admin, siteID, zipFixture(t, "vite"))
	if validated := h.validateDeployment(admin, siteID, fifthID); validated.Status != http.StatusOK {
		t.Fatalf("validate fifth: %s", validated)
	}
	publishBody := map[string]any{"expected_active_deployment_id": plain.ID}
	first := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+fifthID+"/publish", publishBody,
		withToken(admin), withHeader("Idempotency-Key", "publish-fifth"))
	if first.Status != http.StatusOK {
		t.Fatalf("keyed publish: status=%d body=%s", first.Status, first)
	}
	replay := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+fifthID+"/publish", publishBody,
		withToken(admin), withHeader("Idempotency-Key", "publish-fifth"))
	if replay.Status != http.StatusOK {
		t.Fatalf("keyed publish replay: status=%d body=%s", replay.Status, replay)
	}
	var replayed publishEnvelope
	replay.decode(t, &replayed)
	if replayed.Deployment.ID != fifthID {
		t.Fatalf("replay returned %s", replayed.Deployment.ID)
	}
	history := h.request(http.MethodGet, managementHost, fmt.Sprintf("/management/v1/sites/%s/deployments?limit=20", siteID), nil, withToken(admin))
	var list struct {
		Deployments []deploymentJSON `json:"deployments"`
	}
	history.decode(t, &list)
	for _, deployment := range list.Deployments {
		if deployment.ID == fifthID && deployment.State != "active" {
			t.Fatalf("fifth deployment state = %s", deployment.State)
		}
	}
}

package tests

import (
	"context"
	"net/http"
	"os"
	"testing"

	"mcp-hosting/internal/platform/config"
)

// A002-07: sites with identical paths are isolated, restarts preserve releases
// and cleanup never removes the active or previous release.
func TestA002_07_IsolationRestartCleanup(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.DeploymentRetention = 2
		cfg.DeploymentCleanupGrace = -1
	})
	admin := h.bootstrapAdmin()
	siteA := h.newSite(admin, "Tenant A", "tenant-a")
	siteB := h.newSite(admin, "Tenant B", "tenant-b")

	plain, _ := h.deployBundle(admin, siteA, zipFixture(t, "plain"))
	astro, _ := h.deployBundle(admin, siteB, zipFixture(t, "astro"))

	// Identical path shapes, different content per tenant.
	rootA := h.siteGet("tenant-a", "/")
	rootB := h.siteGet("tenant-b", "/")
	if !contains(rootA.Body, `data-fixture="plain"`) || !contains(rootB.Body, `data-fixture="astro"`) {
		t.Fatalf("tenant isolation broken: A=%s B=%s", rootA.Body, rootB.Body)
	}
	assetA := h.siteGet("tenant-a", "/assets/style.css")
	assetB := h.siteGet("tenant-b", "/assets/index-9f8e7d6c.css")
	if assetA.Status != http.StatusOK || assetB.Status != http.StatusOK {
		t.Fatalf("asset isolation: A=%d B=%d", assetA.Status, assetB.Status)
	}
	if contains(assetA.Body, "color-scheme") || !contains(assetA.Body, "font-family") {
		t.Fatalf("tenant A served tenant B content: %s", assetA.Body)
	}

	// Restart keeps both releases and their pointers.
	h.restart()
	if got := h.activeDeployment(admin, siteA); got != plain.ID {
		t.Fatalf("site A active after restart = %s", got)
	}
	if got := h.activeDeployment(admin, siteB); got != astro.ID {
		t.Fatalf("site B active after restart = %s", got)
	}
	if root := h.siteGet("tenant-a", "/"); root.Status != http.StatusOK || !contains(root.Body, `data-fixture="plain"`) {
		t.Fatalf("site A after restart: status=%d", root.Status)
	}

	// Build a release history and roll back to the oldest release so that the
	// active pointer is older than the retention window.
	historySite := h.newSite(admin, "History Site", "history")
	var deployments []deploymentJSON
	for _, fixture := range []string{"plain", "astro", "vite", "plain", "astro"} {
		deployment, _ := h.deployBundle(admin, historySite, zipFixture(t, fixture))
		deployments = append(deployments, deployment)
	}
	oldest := deployments[0]
	latest := deployments[len(deployments)-1]
	rolledBack := h.rollbackDeployment(admin, historySite, oldest.ID, latest.ID)
	if rolledBack.Status != http.StatusOK {
		t.Fatalf("rollback: %s", rolledBack)
	}

	report, err := h.app.Deployments.Cleanup(context.Background())
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if report.Deleted == 0 {
		t.Fatal("cleanup deleted nothing")
	}

	// Active and previous are always kept, even outside retention.
	for _, kept := range []deploymentJSON{oldest, latest} {
		response := h.request(http.MethodGet, managementHost,
			"/management/v1/sites/"+historySite+"/deployments/"+kept.ID, nil, withToken(admin))
		if response.Status != http.StatusOK {
			t.Fatalf("protected deployment %s was removed: %d", kept.ID, response.Status)
		}
		if _, err := os.Stat(h.releaseDir(historySite, kept.ID)); err != nil {
			t.Fatalf("protected release files missing: %v", err)
		}
	}
	// The middle releases beyond retention are gone.
	for _, removed := range []deploymentJSON{deployments[1], deployments[2]} {
		response := h.request(http.MethodGet, managementHost,
			"/management/v1/sites/"+historySite+"/deployments/"+removed.ID, nil, withToken(admin))
		if response.Status != http.StatusNotFound {
			t.Fatalf("superseded deployment %s still present: %d", removed.ID, response.Status)
		}
		if _, err := os.Stat(h.releaseDir(historySite, removed.ID)); !os.IsNotExist(err) {
			t.Fatalf("release files for %s still exist: %v", removed.ID, err)
		}
	}
	if root := h.siteGet("history", "/"); root.Status != http.StatusOK || !contains(root.Body, `data-fixture="plain"`) {
		t.Fatalf("serving after cleanup: status=%d body=%s", root.Status, root)
	}

	// Failed releases far outside retention are deleted too.
	failedSite := h.newSite(admin, "Failed Site", "failed-site")
	h.deployBundle(admin, failedSite, zipFixture(t, "plain"))
	if _, report := h.validateBadBundle(admin, failedSite, makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(`{"schema_version":1,"name":"Broken","public_dir":"public"}`)},
		{Name: "public/broken.exe", Body: []byte("MZ")},
	})); report.Valid {
		t.Fatal("invalid bundle was accepted")
	}
	h.deployBundle(admin, failedSite, zipFixture(t, "astro"))
	h.deployBundle(admin, failedSite, zipFixture(t, "vite"))
	if _, err := h.app.Deployments.Cleanup(context.Background()); err != nil {
		t.Fatalf("cleanup failed site: %v", err)
	}
	var failedList struct {
		Deployments []deploymentJSON `json:"deployments"`
	}
	response := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+failedSite+"/deployments", nil, withToken(admin))
	response.decode(t, &failedList)
	for _, deployment := range failedList.Deployments {
		if deployment.State == "failed" {
			t.Fatalf("failed deployment %s survived cleanup", deployment.ID)
		}
	}
	if got := h.activeDeployment(admin, failedSite); got == "" {
		t.Fatal("cleanup removed the active pointer")
	}
}

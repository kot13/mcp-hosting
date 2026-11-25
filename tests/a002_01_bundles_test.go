package tests

import (
	"net/http"
	"testing"
)

// A002-01: plain HTML, Astro static and Vite build fixtures are published by the
// same runtime. The server receives ready-made files and never runs a build.
func TestA002_01_ThreeBuildFixturesOnOneRuntime(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Fixture Site", "fixtures")
	host := "fixtures.localhost"

	cases := []struct {
		fixture   string
		marker    string
		assetPath string
		assetType string
	}{
		{fixture: "plain", marker: `data-fixture="plain"`, assetPath: "/assets/style.css", assetType: "text/css; charset=utf-8"},
		{fixture: "astro", marker: `data-fixture="astro"`, assetPath: "/assets/index-1a2b3c4d.js", assetType: "text/javascript; charset=utf-8"},
		{fixture: "vite", marker: `data-fixture="vite"`, assetPath: "/assets/index-2f3a4b5c.js", assetType: "text/javascript; charset=utf-8"},
	}

	for _, testCase := range cases {
		t.Run(testCase.fixture, func(t *testing.T) {
			data := zipFixture(t, testCase.fixture)
			deployment, published := h.deployBundle(admin, siteID, data)
			if deployment.State != "active" {
				t.Fatalf("deployment state = %q", deployment.State)
			}
			if published.Site.Status != "published" || published.Site.ActiveDeploymentID != deployment.ID {
				t.Fatalf("site after publish = %+v", published.Site)
			}

			root := h.request(http.MethodGet, host, "/", nil)
			if root.Status != http.StatusOK {
				t.Fatalf("site root: status=%d body=%s", root.Status, root)
			}
			if !contains(root.Body, testCase.marker) {
				t.Fatalf("index does not contain %q: %s", testCase.marker, root)
			}
			if contentType := root.Header.Get("Content-Type"); contentType != "text/html; charset=utf-8" {
				t.Fatalf("index content type = %q", contentType)
			}

			asset := h.request(http.MethodGet, host, testCase.assetPath, nil)
			if asset.Status != http.StatusOK {
				t.Fatalf("asset %s: status=%d", testCase.assetPath, asset.Status)
			}
			if contentType := asset.Header.Get("Content-Type"); contentType != testCase.assetType {
				t.Fatalf("asset content type = %q, want %q", contentType, testCase.assetType)
			}
			if asset.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Fatal("asset response lacks nosniff")
			}
		})
	}

	// All three releases are retained on disk and the history is intact.
	list := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/deployments", nil, withToken(admin))
	if list.Status != http.StatusOK {
		t.Fatalf("list deployments: status=%d body=%s", list.Status, list)
	}
	var deployments struct {
		Deployments []deploymentJSON `json:"deployments"`
	}
	list.decode(t, &deployments)
	if len(deployments.Deployments) != 3 {
		t.Fatalf("deployments = %d, want 3", len(deployments.Deployments))
	}
	active := 0
	for _, deployment := range deployments.Deployments {
		if deployment.State == "active" {
			active++
		}
	}
	if active != 1 {
		t.Fatalf("active deployments = %d, want 1", active)
	}
}

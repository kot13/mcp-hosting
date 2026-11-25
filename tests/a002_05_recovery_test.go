package tests

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"mcp-hosting/internal/platform/app"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

func (h *harness) releaseDir(siteID, deploymentID string) string {
	return filepath.Join(h.cfg.DataDir, "sites", siteID, "deployments", deploymentID)
}

func (h *harness) getDeployment(token, siteID, deploymentID string) deploymentJSON {
	h.t.Helper()
	response := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/deployments/"+deploymentID, nil, withToken(token))
	if response.Status != http.StatusOK {
		h.t.Fatalf("get deployment: status=%d body=%s", response.Status, response)
	}
	var envelope deploymentEnvelope
	response.decode(h.t, &envelope)
	return envelope.Deployment
}

// A002-05: interrupted deployments never leave the active pointer on a missing or
// incomplete release; startup recovery repairs the state.
func TestA002_05_RecoveryAfterCrash(t *testing.T) {
	t.Run("uploaded before restart", func(t *testing.T) {
		h := newHarness(t)
		admin := h.bootstrapAdmin()
		siteID := h.newSite(admin, "Crash Upload", "crash-upload")
		h.deployBundle(admin, siteID, zipFixture(t, "plain"))
		active := h.activeDeployment(admin, siteID)

		preparedID := h.prepareAndUpload(admin, siteID, zipFixture(t, "astro"))
		h.restart()

		deployment := h.getDeployment(admin, siteID, preparedID)
		if deployment.State != "failed" {
			t.Fatalf("state after restart = %q", deployment.State)
		}
		if deployment.Error == nil || deployment.Error.Code != "stale_after_restart" {
			t.Fatalf("error = %+v", deployment.Error)
		}
		if got := h.activeDeployment(admin, siteID); got != active {
			t.Fatalf("active = %s, want %s", got, active)
		}
		if root := h.siteGet("crash-upload", "/"); root.Status != http.StatusOK || !contains(root.Body, `data-fixture="plain"`) {
			t.Fatalf("site after recovery: status=%d", root.Status)
		}
	})

	t.Run("validating before restart", func(t *testing.T) {
		h := newHarness(t)
		admin := h.bootstrapAdmin()
		siteID := h.newSite(admin, "Crash Validate", "crash-validate")
		h.deployBundle(admin, siteID, zipFixture(t, "plain"))
		active := h.activeDeployment(admin, siteID)

		deploymentID := h.prepareAndUpload(admin, siteID, zipFixture(t, "vite"))
		h.execSQL("UPDATE deployments SET state = 'validating' WHERE id = ?", deploymentID)
		staging := filepath.Join(h.cfg.DataDir, "sites", siteID, "staging", deploymentID, "public")
		if err := os.MkdirAll(staging, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staging, "half.html"), []byte("partial"), 0o644); err != nil {
			t.Fatal(err)
		}

		h.restart()
		deployment := h.getDeployment(admin, siteID, deploymentID)
		if deployment.State != "failed" {
			t.Fatalf("state = %q", deployment.State)
		}
		if _, err := os.Stat(filepath.Join(h.cfg.DataDir, "sites", siteID, "staging", deploymentID)); !os.IsNotExist(err) {
			t.Fatalf("staging dir was not removed: %v", err)
		}
		if got := h.activeDeployment(admin, siteID); got != active {
			t.Fatalf("active = %s, want %s", got, active)
		}
	})

	t.Run("ready before switch survives restart", func(t *testing.T) {
		h := newHarness(t)
		admin := h.bootstrapAdmin()
		siteID := h.newSite(admin, "Crash Ready", "crash-ready")
		old, _ := h.deployBundle(admin, siteID, zipFixture(t, "plain"))
		deploymentID := h.prepareAndUpload(admin, siteID, zipFixture(t, "astro"))
		if validated := h.validateDeployment(admin, siteID, deploymentID); validated.Status != http.StatusOK {
			t.Fatalf("validate: %s", validated)
		}
		h.restart()
		if got := h.getDeployment(admin, siteID, deploymentID).State; got != "ready" {
			t.Fatalf("ready release state after restart = %q", got)
		}
		if got := h.activeDeployment(admin, siteID); got != old.ID {
			t.Fatalf("active = %s, want %s", got, old.ID)
		}
		published := h.publishDeployment(admin, siteID, deploymentID, old.ID)
		if published.Status != http.StatusOK {
			t.Fatalf("publish after restart: status=%d body=%s", published.Status, published)
		}
		if root := h.siteGet("crash-ready", "/"); root.Status != http.StatusOK || !contains(root.Body, `data-fixture="astro"`) {
			t.Fatalf("new release not served: status=%d", root.Status)
		}
	})

	t.Run("publishing with pointer is confirmed", func(t *testing.T) {
		h := newHarness(t)
		admin := h.bootstrapAdmin()
		siteID := h.newSite(admin, "Crash Switch", "crash-switch")
		h.deployBundle(admin, siteID, zipFixture(t, "plain"))
		deploymentID := h.prepareAndUpload(admin, siteID, zipFixture(t, "vite"))
		if validated := h.validateDeployment(admin, siteID, deploymentID); validated.Status != http.StatusOK {
			t.Fatalf("validate: %s", validated)
		}
		h.execSQL("UPDATE sites SET active_deployment_id = ? WHERE id = ?", deploymentID, siteID)
		h.execSQL("UPDATE deployments SET state = 'publishing' WHERE id = ?", deploymentID)

		h.restart()
		if got := h.getDeployment(admin, siteID, deploymentID).State; got != "active" {
			t.Fatalf("state after recovery = %q", got)
		}
		if root := h.siteGet("crash-switch", "/"); root.Status != http.StatusOK || !contains(root.Body, `data-fixture="vite"`) {
			t.Fatalf("site after confirmed switch: status=%d body=%s", root.Status, root)
		}
	})

	t.Run("publishing without pointer fails", func(t *testing.T) {
		h := newHarness(t)
		admin := h.bootstrapAdmin()
		siteID := h.newSite(admin, "Crash Orphan", "crash-orphan")
		old, _ := h.deployBundle(admin, siteID, zipFixture(t, "plain"))
		deploymentID := h.prepareAndUpload(admin, siteID, zipFixture(t, "astro"))
		if validated := h.validateDeployment(admin, siteID, deploymentID); validated.Status != http.StatusOK {
			t.Fatalf("validate: %s", validated)
		}
		h.execSQL("UPDATE deployments SET state = 'publishing' WHERE id = ?", deploymentID)

		h.restart()
		if got := h.getDeployment(admin, siteID, deploymentID).State; got != "failed" {
			t.Fatalf("state = %q", got)
		}
		if got := h.activeDeployment(admin, siteID); got != old.ID {
			t.Fatalf("active = %s, want %s", got, old.ID)
		}
	})

	t.Run("corrupted active falls back to previous", func(t *testing.T) {
		h := newHarness(t)
		admin := h.bootstrapAdmin()
		siteID := h.newSite(admin, "Crash Corrupt", "crash-corrupt")
		first, _ := h.deployBundle(admin, siteID, zipFixture(t, "plain"))
		second, _ := h.deployBundle(admin, siteID, zipFixture(t, "astro"))
		indexPath := filepath.Join(h.releaseDir(siteID, second.ID), "public", "index.html")
		body, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		corrupted := append([]byte{}, body...)
		corrupted[0] ^= 0xff
		if err := os.WriteFile(indexPath, corrupted, 0o644); err != nil {
			t.Fatal(err)
		}

		h.restart()
		if got := h.activeDeployment(admin, siteID); got != first.ID {
			t.Fatalf("active after repair = %s, want %s", got, first.ID)
		}
		if root := h.siteGet("crash-corrupt", "/"); root.Status != http.StatusOK || !contains(root.Body, `data-fixture="plain"`) {
			t.Fatalf("fallback serving: status=%d", root.Status)
		}
		deployment := h.getDeployment(admin, siteID, second.ID)
		if deployment.State != "failed" {
			t.Fatalf("corrupted deployment state = %q", deployment.State)
		}
	})

	t.Run("corrupted active without previous becomes unpublished", func(t *testing.T) {
		h := newHarness(t)
		admin := h.bootstrapAdmin()
		siteID := h.newSite(admin, "Crash Broken", "crash-broken")
		only, _ := h.deployBundle(admin, siteID, zipFixture(t, "plain"))
		indexPath := filepath.Join(h.releaseDir(siteID, only.ID), "public", "index.html")
		if err := os.WriteFile(indexPath, []byte("broken"), 0o644); err != nil {
			t.Fatal(err)
		}

		h.restart()
		if got := h.activeDeployment(admin, siteID); got != "" {
			t.Fatalf("active = %q, want empty", got)
		}
		response := h.siteGet("crash-broken", "/")
		if response.Status != http.StatusNotFound {
			t.Fatalf("site status = %d", response.Status)
		}
	})
}

// TestA002_05_CLIStartupDoesNotRecover proves that an offline CLI process (which
// opens the same database) cannot mark a running Core's in-flight deployment as
// failed.
func TestA002_05_CLIStartupDoesNotRecover(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "CLI Recovery", "cli-recovery")
	h.deployBundle(admin, siteID, zipFixture(t, "plain"))
	deploymentID := h.prepareAndUpload(admin, siteID, zipFixture(t, "vite"))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cliApp, err := app.Open(ctx, h.cfg, app.Options{SkipRecovery: true, Now: time.Now, Logger: discardLogger()})
	if err != nil {
		t.Fatalf("open CLI app: %v", err)
	}
	if err := cliApp.Close(); err != nil {
		t.Fatalf("close CLI app: %v", err)
	}

	if state := h.getDeployment(admin, siteID, deploymentID).State; state != "uploaded" {
		t.Fatalf("CLI startup changed deployment state to %q", state)
	}
}

package tests

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// TestA008ReleaseProductionComposeHasOnlyCore verifies the rendered release
// profile, not the overlay text: Compose merging must remove the local Caddy
// service and must probe Core with the configured production management host.
func TestA008ReleaseProductionComposeHasOnlyCore(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not installed")
	}
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		t.Skip("docker compose is not available")
	}

	cmd := exec.Command(
		"docker", "compose",
		"-f", "../deploy/release/compose.yaml",
		"-f", "../deploy/release/compose.production.yaml",
		"config", "--format", "json",
	)
	cmd.Env = append(cmd.Environ(),
		"CORE_IMAGE=example.invalid/core@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"MANAGEMENT_HOSTS=manage.example.test",
		"SITE_BASE_DOMAIN=sites.example.test",
		"ACME_EMAIL=ops@example.test",
	)
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("render production compose: %v", err)
	}

	var rendered struct {
		Services map[string]struct {
			Healthcheck struct {
				Test []string `json:"test"`
			} `json:"healthcheck"`
		} `json:"services"`
	}
	if err := json.Unmarshal(raw, &rendered); err != nil {
		t.Fatalf("decode rendered compose: %v", err)
	}
	if len(rendered.Services) != 1 {
		t.Fatalf("production services = %v, want only core", mapKeys(rendered.Services))
	}
	core, ok := rendered.Services["core"]
	if !ok {
		t.Fatalf("production services = %v, core missing", mapKeys(rendered.Services))
	}
	if got := strings.Join(core.Healthcheck.Test, " "); !strings.Contains(got, "manage.example.test") {
		t.Fatalf("production healthcheck = %q, want management host", got)
	}
}

func mapKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	return keys
}

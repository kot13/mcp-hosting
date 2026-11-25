package tests

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDeliveryArtifactsEnforceHardening guards the non-functional requirements
// that are visible only in configuration files: loopback-only publication,
// non-root container, disabled Caddy admin API and CI coverage.
func TestDeliveryArtifactsEnforceHardening(t *testing.T) {
	compose := string(repoFile(t, "deploy", "compose.yaml"))

	assertContains(t, "compose: no-new-privileges", compose, "no-new-privileges:true")
	assertContains(t, "compose: read-only rootfs", compose, "read_only: true")
	assertContains(t, "compose: caddy runs non-root", compose, `user: "1000:1000"`)
	assertContains(t, "compose: dropped capabilities", compose, "cap_drop:")
	assertContains(t, "compose: loopback-only published port", compose, "127.0.0.1:${MCP_HOSTING_HTTP_PORT:-8080}:8080")
	assertContains(t, "compose: internal core expose", compose, "expose:")
	assertNotContains(t, "compose: no docker socket", compose, "/var/run/docker.sock")
	if count := strings.Count(compose, "\n    ports:"); count != 1 {
		t.Fatalf("compose must publish exactly one port mapping, found %d", count)
	}

	dockerfile := string(repoFile(t, "Dockerfile"))
	assertContains(t, "dockerfile: scratch base", dockerfile, "FROM scratch")
	assertContains(t, "dockerfile: non-root user", dockerfile, "USER 65532:65532")
	assertContains(t, "dockerfile: volume ownership", dockerfile, "--chown=65532:65532")
	assertContains(t, "dockerfile: healthcheck", dockerfile, "HEALTHCHECK")
	assertNotContains(t, "dockerfile: no build tooling in runtime", dockerfile, "apk add")
	assertNotContains(t, "dockerfile: no node runtime", dockerfile, "node")

	caddyfile := string(repoFile(t, "deploy", "Caddyfile"))
	assertContains(t, "caddyfile: admin disabled", caddyfile, "admin off")
	assertContains(t, "caddyfile: no automatic https in stage 001", caddyfile, "auto_https off")
	assertContains(t, "caddyfile: proxy to core", caddyfile, "reverse_proxy core:8080")

	workflow := string(repoFile(t, ".github", "workflows", "ci.yml"))
	for _, needle := range []string{"gofmt", "go vet", "go test", "-race", "govulncheck", "go build"} {
		assertContains(t, "ci: "+needle, workflow, needle)
	}

	ciScript := string(repoFile(t, "scripts", "ci.sh"))
	assertContains(t, "ci script: gofmt", ciScript, "gofmt -l")
	assertContains(t, "ci script: race", ciScript, "-race")

	gitignore := string(repoFile(t, ".gitignore"))
	assertContains(t, "gitignore: tooling cache", gitignore, ".cache")

	for _, script := range []string{"ci.sh", "smoke.sh"} {
		info, err := os.Stat(filepath.Join("..", "scripts", script))
		if err != nil {
			t.Fatalf("scripts/%s: %v", script, err)
		}
		if info.Mode()&0o111 == 0 {
			t.Fatalf("scripts/%s must be executable", script)
		}
	}

	readme := string(repoFile(t, "README.md"))
	for _, needle := range []string{"docker compose", "hosting bootstrap", "go test", "A001", "A002", "Website Bundle"} {
		assertContains(t, "readme: "+needle, readme, needle)
	}
	manifestSchema := string(repoFile(t, "schemas", "website-bundle", "manifest-v1.schema.json"))
	assertContains(t, "bundle: manifest schema", manifestSchema, `"schema_version"`)
	bundleDocs := string(repoFile(t, "schemas", "website-bundle", "README.md"))
	assertContains(t, "bundle: format documentation", bundleDocs, "Website Bundle")
}

// TestLicenseArtifacts enforces the licensing decision (ADR-0001): AGPL-3.0-only
// for the core, Apache-2.0 for specifications and schemas.
func TestLicenseArtifacts(t *testing.T) {
	agpl := repoFile(t, "LICENSE")
	assertContains(t, "license: AGPL title", string(agpl), "GNU AFFERO GENERAL PUBLIC LICENSE")
	assertContains(t, "license: AGPL version", string(agpl), "Version 3, 19 November 2007")

	apache := repoFile(t, "LICENSE-APACHE-2.0")
	assertContains(t, "license: Apache title", string(apache), "Apache License")
	assertContains(t, "license: Apache version", string(apache), "Version 2.0, January 2004")

	for _, path := range [][]string{{"specs", "LICENSE"}, {"schemas", "LICENSE"}} {
		if !bytes.Equal(repoFile(t, path...), apache) {
			t.Fatalf("%s must contain the canonical Apache-2.0 text", filepath.Join(path...))
		}
	}

	notice := string(repoFile(t, "NOTICE"))
	for _, needle := range []string{
		"AGPL-3.0-only", "Apache-2.0", "modernc.org/sqlite", "BSD-3-Clause", "MIT", "CLA or DCO",
	} {
		assertContains(t, "notice: "+needle, notice, needle)
	}

	readme := string(repoFile(t, "README.md"))
	for _, needle := range []string{"AGPL-3.0-only", "Apache-2.0", "NOTICE", "ADR-0001"} {
		assertContains(t, "readme licensing: "+needle, readme, needle)
	}

	dockerfile := string(repoFile(t, "Dockerfile"))
	assertContains(t, "dockerfile: license label", dockerfile, `org.opencontainers.image.licenses="AGPL-3.0-only"`)
	assertContains(t, "dockerfile: license texts in image", dockerfile, "/licenses/")

	adr := string(repoFile(t, "docs", "adr", "0001-license.md"))
	assertContains(t, "adr-0001: accepted", adr, "принято")
	assertContains(t, "adr-0001: core license", adr, "AGPL-3.0-only")
	assertContains(t, "adr-0001: specs license", adr, "Apache-2.0")
}

func assertContains(t *testing.T, name, haystack, needle string) {
	t.Helper()
	if !strings.Contains(haystack, needle) {
		t.Fatalf("%s: %q not found", name, needle)
	}
}

func assertNotContains(t *testing.T, name, haystack, needle string) {
	t.Helper()
	if strings.Contains(haystack, needle) {
		t.Fatalf("%s: %q must not be present", name, needle)
	}
}

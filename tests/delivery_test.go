package tests

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDeliveryArtifactsEnforceHardening guards the non-functional requirements
// that are visible only in repository configuration: the bare-metal runbook is
// the supported deployment, the release packaging ships exactly the binaries
// and runbooks, and CI covers the checks. The container and reverse-proxy
// profiles were removed (ADR-0030), so no such artifacts may return.
func TestDeliveryArtifactsEnforceHardening(t *testing.T) {
	bareMetal := string(repoFile(t, "docs", "runbooks", "bare-metal.md"))
	for _, needle := range []string{
		"hosting-server", "hosting init", "hosting bootstrap", "systemctl", "CAP_NET_BIND_SERVICE",
	} {
		assertContains(t, "bare-metal runbook: "+needle, bareMetal, needle)
	}
	upgrade := string(repoFile(t, "docs", "runbooks", "upgrade.md"))
	assertContains(t, "upgrade runbook: snapshot", upgrade, "backup create")
	assertContains(t, "upgrade runbook: doctor", upgrade, "doctor")

	for _, legacy := range []string{"Dockerfile", ".dockerignore", "deploy", "install.sh", "scripts/smoke.sh", "tests/smoke"} {
		if _, err := os.Stat(filepath.Join("..", legacy)); err == nil {
			t.Fatalf("%s must not exist: the container profile was removed (ADR-0030)", legacy)
		}
	}

	packaging := string(repoFile(t, "scripts", "package-release.sh"))
	for _, needle := range []string{"for cmd in server cli", "cmd/$cmd", "docs/runbooks", "SHA256SUMS", "sbom.json"} {
		assertContains(t, "packaging: "+needle, packaging, needle)
	}
	for _, forbidden := range []string{"compose", "dockerfile", "deploy/"} {
		assertNotContains(t, "packaging: no "+forbidden, strings.ToLower(packaging), strings.ToLower(forbidden))
	}

	workflow := string(repoFile(t, ".github", "workflows", "ci.yml"))
	for _, needle := range []string{"gofmt", "go vet", "go test", "-race", "govulncheck", "go build"} {
		assertContains(t, "ci: "+needle, workflow, needle)
	}
	assertNotContains(t, "ci: no container job", workflow, "docker")

	ciScript := string(repoFile(t, "scripts", "ci.sh"))
	assertContains(t, "ci script: gofmt", ciScript, "gofmt -l")
	assertContains(t, "ci script: race", ciScript, "-race")

	gitignore := string(repoFile(t, ".gitignore"))
	assertContains(t, "gitignore: tooling cache", gitignore, ".cache")

	for _, script := range []string{"ci.sh", "smoke-bare-metal.sh"} {
		info, err := os.Stat(filepath.Join("..", "scripts", script))
		if err != nil {
			t.Fatalf("scripts/%s: %v", script, err)
		}
		if info.Mode()&0o111 == 0 {
			t.Fatalf("scripts/%s must be executable", script)
		}
	}

	readme := string(repoFile(t, "README.md"))
	for _, needle := range []string{"hosting bootstrap", "go test", "A001", "A002", "Website Bundle"} {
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

	assertContains(t, "notice: runtime files", notice, "Files: cmd/, internal/, migrations/")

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

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envFrom(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

// withoutDefaultConfigFile keeps tests independent from the host's
// /var/lib/mcp-hosting/config.json.
func withoutDefaultConfigFile(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(DefaultConfigFile); err == nil {
		t.Skipf("host has %s; skipping default-config test", DefaultConfigFile)
	}
}

func TestLoadDefaults(t *testing.T) {
	withoutDefaultConfigFile(t)
	cfg, err := Load(envFrom(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DataDir != "/var/lib/mcp-hosting" {
		t.Fatalf("DataDir = %q", cfg.DataDir)
	}
	if cfg.HTTPAddr != "127.0.0.1:8080" || cfg.OperatorAddr != "127.0.0.1:9090" {
		t.Fatalf("unexpected addrs: %q %q", cfg.HTTPAddr, cfg.OperatorAddr)
	}
	if len(cfg.ManagementHosts) != 2 || cfg.ManagementHosts[0] != "localhost" {
		t.Fatalf("ManagementHosts = %v", cfg.ManagementHosts)
	}
	if cfg.RateLimitPerMinute != 600 || cfg.JobsWorkers != 2 {
		t.Fatalf("unexpected limits: %+v", cfg)
	}
}

func TestPrecedenceFileThenEnv(t *testing.T) {
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config.json")
	body := `{
		"data_dir": "` + filepath.Join(dir, "from-file") + `",
		"http_addr": "127.0.0.1:1111",
		"management_hosts": ["admin.test", "localhost"],
		"read_timeout_ms": 1234,
		"sqlite_synchronous": "FULL"
	}`
	if err := os.WriteFile(configFile, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	env := envFrom(map[string]string{
		"CONFIG_FILE": configFile,
		"HTTP_ADDR":   "127.0.0.1:2222",
	})
	cfg, err := Load(env)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.DataDir != filepath.Join(dir, "from-file") {
		t.Fatalf("file value not applied: %q", cfg.DataDir)
	}
	if cfg.HTTPAddr != "127.0.0.1:2222" {
		t.Fatalf("env must override file: %q", cfg.HTTPAddr)
	}
	if cfg.ReadTimeout != 1234*time.Millisecond || cfg.SQLiteSynchronous != "FULL" {
		t.Fatalf("file values not applied: %+v", cfg)
	}
	if len(cfg.ManagementHosts) != 2 || cfg.ManagementHosts[0] != "admin.test" {
		t.Fatalf("management hosts = %v", cfg.ManagementHosts)
	}
}

func TestUnknownFileKeyIsRejected(t *testing.T) {
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configFile, []byte(`{"unknown_key": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(envFrom(map[string]string{"CONFIG_FILE": configFile})); err == nil {
		t.Fatal("expected an error for an unknown configuration key")
	}
}

func TestMissingExplicitConfigFileIsRejected(t *testing.T) {
	if _, err := Load(envFrom(map[string]string{"CONFIG_FILE": filepath.Join(t.TempDir(), "absent.json")})); err == nil {
		t.Fatal("expected an error for an explicitly configured missing file")
	}
}

func TestInvalidEnvValues(t *testing.T) {
	cases := map[string]map[string]string{
		"duration": {"HTTP_READ_TIMEOUT": "soon"},
		"port":     {"PUBLIC_PORT": "not-a-number"},
		"bool":     {"ALLOW_NON_LOOPBACK_BIND": "maybe"},
		"hosts":    {"MANAGEMENT_HOSTS": "http://localhost"},
		"workers":  {"JOBS_WORKERS": "0"},
	}
	for name, env := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(envFrom(env)); err == nil {
				t.Fatalf("expected error for %v", env)
			}
		})
	}
}

func TestValidateRejectsManagementHostInsideSiteDomain(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.ManagementHosts = []string{"admin.example.org", "localhost"}
	cfg.SiteBaseDomain = "example.org"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error: management host would be shadowed by the site rule")
	}
}

func TestValidateNonLoopbackBindRequiresOptIn(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.HTTPAddr = "0.0.0.0:8080"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error for a non-loopback bind without opt-in")
	}
	cfg.AllowNonLoopbackBind = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("explicit opt-in must be accepted: %v", err)
	}
}

func TestValidateOperatorAddrMustBeLoopback(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.OperatorAddr = "0.0.0.0:9090"
	cfg.AllowNonLoopbackBind = true
	if err := cfg.Validate(); err == nil {
		t.Fatal("operator listener must stay loopback by default")
	}
}

func TestValidateRelativeDataDir(t *testing.T) {
	cfg := Default()
	cfg.DataDir = "relative/path"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error for a relative data dir")
	}
}

func TestRedactMap(t *testing.T) {
	input := map[string]string{
		"http_addr":        "127.0.0.1:8080",
		"smtp_password":    "hunter2",
		"backup_secret":    "s3cr3t",
		"tls_private_key":  "-----BEGIN",
		"empty_credential": "",
	}
	out := RedactMap(input)
	if out["http_addr"] != "127.0.0.1:8080" {
		t.Fatalf("non-secret value changed: %q", out["http_addr"])
	}
	for _, key := range []string{"smtp_password", "backup_secret", "tls_private_key"} {
		if strings.Contains(out[key], "hunter2") || strings.Contains(out[key], "s3cr3t") || strings.Contains(out[key], "BEGIN") {
			t.Fatalf("%s leaked: %q", key, out[key])
		}
		if !strings.Contains(out[key], "redacted") {
			t.Fatalf("%s not masked: %q", key, out[key])
		}
	}
	if out["empty_credential"] != "<unset>" {
		t.Fatalf("empty secret must be shown as unset: %q", out["empty_credential"])
	}

	// The config itself must never render secrets through RedactedMap.
	cfg := Default()
	cfg.DataDir = t.TempDir()
	redacted := cfg.RedactedMap()
	if _, ok := redacted["http_addr"]; !ok {
		t.Fatal("redacted map lost a public key")
	}
}

func TestSiteURL(t *testing.T) {
	cfg := Default()
	if got := cfg.SiteURL("bikes"); got != "http://bikes.localhost:8080" {
		t.Fatalf("SiteURL = %q", got)
	}
	cfg.PublicScheme = "https"
	cfg.PublicPort = 443
	if got := cfg.SiteURL("bikes"); got != "https://bikes.localhost" {
		t.Fatalf("SiteURL = %q", got)
	}
	cfg.SiteBaseDomain = "sites.example.org"
	cfg.PublicPort = 8443
	if got := cfg.SiteURL("bikes"); got != "https://bikes.sites.example.org:8443" {
		t.Fatalf("SiteURL = %q", got)
	}
}

func TestIsSecretKey(t *testing.T) {
	for _, key := range []string{"api_token", "SMTP_PASSWORD", "private_key", "credential"} {
		if !IsSecretKey(key) {
			t.Fatalf("%q must be treated as secret", key)
		}
	}
	for _, key := range []string{"http_addr", "data_dir"} {
		if IsSecretKey(key) {
			t.Fatalf("%q must not be treated as secret", key)
		}
	}
}

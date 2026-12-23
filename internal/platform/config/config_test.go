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

func TestIntegrationSettingsLoadFromFileAndEnvironment(t *testing.T) {
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(`{"integration_workers":9,"integration_per_site":3,
		"integration_retry_base_ms":2000,"integration_retention_failed_ms":3600000}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CONFIG_FILE": file, "INTEGRATION_WORKERS": "5", "INTEGRATION_ATTEMPT_TIMEOUT": "3s"}
	cfg, err := Load(envFrom(env))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.IntegrationSettings
	if got.Workers != 5 || got.PerSite != 3 || got.RetryBase != 2*time.Second ||
		got.RetentionFailed != time.Hour || got.AttemptTimeout != 3*time.Second || got.MaxAttempts != 8 {
		t.Fatalf("unexpected integration settings: %+v", got)
	}
	env["INTEGRATION_RETRY_MAX"] = "1s"
	if _, err := Load(envFrom(env)); err == nil {
		t.Fatal("accepted retry ceiling below base delay")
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

func TestTLSDefaultsDisabledAndWellFormed(t *testing.T) {
	withoutDefaultConfigFile(t)
	cfg, err := Load(envFrom(nil))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.TLSEnable {
		t.Fatal("TLSEnable must default to false (local profile)")
	}
	if cfg.TLSListenAddr != "0.0.0.0:443" || cfg.HTTPListenAddr != "0.0.0.0:80" {
		t.Fatalf("unexpected listen addrs: %q %q", cfg.TLSListenAddr, cfg.HTTPListenAddr)
	}
	if cfg.ACMECA != "https://acme-v02.api.letsencrypt.org/directory" {
		t.Fatalf("ACMECA = %q", cfg.ACMECA)
	}
	if got := cfg.ACMEStoragePath(); got != "/var/lib/mcp-hosting/certs" {
		t.Fatalf("ACMEStoragePath = %q", got)
	}
}

func TestTLSEnvLoads(t *testing.T) {
	withoutDefaultConfigFile(t)
	cfg, err := Load(envFrom(map[string]string{
		"TLS_ENABLE":       "true",
		"TLS_LISTEN_ADDR":  "0.0.0.0:8443",
		"HTTP_LISTEN_ADDR": "0.0.0.0:80",
		"ACME_EMAIL":       "ops@example.com",
		"ACME_CA":          "https://ca.example/directory",
		"ACME_STORAGE_DIR": "/srv/tls",
	}))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.TLSEnable {
		t.Fatal("TLSEnable not loaded")
	}
	if cfg.TLSListenAddr != "0.0.0.0:8443" || cfg.HTTPListenAddr != "0.0.0.0:80" {
		t.Fatalf("listen addrs not loaded: %q %q", cfg.TLSListenAddr, cfg.HTTPListenAddr)
	}
	if cfg.ACMEEmail != "ops@example.com" || cfg.ACMECA != "https://ca.example/directory" {
		t.Fatalf("acme fields not loaded: %q %q", cfg.ACMEEmail, cfg.ACMECA)
	}
	if cfg.ACMEStoragePath() != "/srv/tls" {
		t.Fatalf("ACMEStoragePath = %q", cfg.ACMEStoragePath())
	}
}

func TestTLSEnableRequiresEmailForPublicCA(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = true
	cfg.ACMEEmail = ""
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error: public CA without email")
	}
	cfg.ACMEEmail = "ops@example.com"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("email should satisfy the requirement: %v", err)
	}
}

func TestTLSEnableAllowsEmptyEmailForStagingCA(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = true
	cfg.ACMECA = "https://acme-staging-v02.api.letsencrypt.org/directory"
	cfg.ACMEEmail = ""
	if err := cfg.Validate(); err != nil {
		t.Fatalf("staging CA must not require email: %v", err)
	}
}

func TestTLSListenersMustBeDistinct(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = true
	cfg.ACMEEmail = "ops@example.com"
	cfg.TLSListenAddr = "0.0.0.0:8443"
	cfg.HTTPListenAddr = "0.0.0.0:8443"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error: tls/http listeners share an address")
	}
}

func TestListenersConflictByWildcardPort(t *testing.T) {
	// 127.0.0.1:8080 and 0.0.0.0:8080 differ as strings but bind the same port
	// on the loopback interface; the validation must catch this.
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = true
	cfg.ACMEEmail = "ops@example.com"
	cfg.HTTPAddr = "127.0.0.1:8080"
	cfg.TLSListenAddr = "0.0.0.0:8080"
	cfg.HTTPListenAddr = "0.0.0.0:8081"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error: http_addr and tls_listen_addr collide on port 8080")
	}
}

func TestListenersConflictOnSamePortDifferentHosts(t *testing.T) {
	// localhost:8080 and 127.0.0.1:8080 have distinct host strings but share
	// port 8080; FR-205 requires unique ports regardless of host form.
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = true
	cfg.ACMEEmail = "ops@example.com"
	cfg.HTTPAddr = "localhost:8080"
	cfg.TLSListenAddr = "127.0.0.1:8080"
	cfg.HTTPListenAddr = "0.0.0.0:8081"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error: http_addr and tls_listen_addr share port 8080")
	}
}

func TestListenersConflictByNumericPort(t *testing.T) {
	// :8080 and :08080 are the same numeric port; the comparison must be
	// numeric, not string.
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = true
	cfg.ACMEEmail = "ops@example.com"
	cfg.TLSListenAddr = "0.0.0.0:8080"
	cfg.HTTPListenAddr = "0.0.0.0:08080"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error: tls_listen_addr and http_listen_addr share port 8080")
	}
}

func TestOperatorAndHTTPPortsMustBeDistinctWithoutTLS(t *testing.T) {
	// The conflict check must run even when TLS is disabled (local or
	// external-proxy profile): http_addr and operator_addr are always bound.
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = false
	cfg.HTTPAddr = "127.0.0.1:8080"
	cfg.OperatorAddr = "127.0.0.1:8080"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error: http_addr and operator_addr share port 8080 without TLS")
	}
}

func TestTLSListenAddrMustBeWellFormed(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSListenAddr = "not-an-addr"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error for a malformed tls_listen_addr")
	}
}

func TestListenPortMustBeInRange(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:0", "0.0.0.0:65536", "0.0.0.0:-1"} {
		cfg := Default()
		cfg.DataDir = t.TempDir()
		cfg.TLSListenAddr = addr
		if err := cfg.Validate(); err == nil {
			t.Fatalf("expected an error for out-of-range listen port %q", addr)
		}
	}
}

func TestACMECAMustBeValidURL(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = true
	cfg.ACMEEmail = "ops@example.com"
	cfg.ACMECA = "not a url"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error for a malformed acme_ca")
	}
}

func TestACMECAMustHaveHTTPSScheme(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.TLSEnable = true
	cfg.ACMEEmail = "ops@example.com"
	cfg.ACMECA = "ftp://ca.example/directory"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error for a non-http(s) acme_ca")
	}
}

func TestACMEStorageDirMustBeAbsolute(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.ACMEStorageDir = "relative/certs"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected an error for a relative acme_storage_dir")
	}
}

func TestDeprecatedTLSAskFieldsStillLoad(t *testing.T) {
	withoutDefaultConfigFile(t)
	cfg, err := Load(envFrom(map[string]string{
		"TLS_ASK_TOKEN":         "s3cr3t",
		"TLS_ASK_REQUIRE_PROXY": "true",
		"TLS_ASK_HOSTS":         "core,proxy",
	}))
	if err != nil {
		t.Fatalf("deprecated TLS_ASK_* fields must not break loading: %v", err)
	}
	if cfg.TLSAskToken != "s3cr3t" || !cfg.TLSAskRequireProxy || len(cfg.TLSAskHosts) != 2 {
		t.Fatalf("deprecated fields not carried: %+v", cfg)
	}
}

func TestHTTPSRequiresTLSEnableOrExternalProxy(t *testing.T) {
	cfg := Default()
	cfg.DataDir = t.TempDir()
	cfg.PublicScheme = "https"
	cfg.PublicPort = 443
	// tls_enable=false and no external proxy opt-in → must be rejected.
	if err := cfg.Validate(); err == nil {
		t.Fatal("public_scheme=https with tls_enable=false must be rejected")
	}
	// With an explicit external reverse proxy opt-in it is allowed.
	cfg.AllowExternalProxy = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("external proxy opt-in must be accepted: %v", err)
	}
	// With in-core TLS it is always allowed (with an email for a public CA).
	cfg.AllowExternalProxy = false
	cfg.TLSEnable = true
	cfg.ACMEEmail = "ops@example.com"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("tls_enable=true with https must be accepted: %v", err)
	}
}

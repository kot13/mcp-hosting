package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type cliResult struct {
	code   int
	stdout string
	stderr string
}

func runCLI(t *testing.T, environment map[string]string, args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	getenv := func(key string) (string, bool) {
		if environment == nil {
			return "", false
		}
		value, ok := environment[key]
		return value, ok
	}
	code := run(args, &stdout, &stderr, getenv)
	return cliResult{code: code, stdout: stdout.String(), stderr: stderr.String()}
}

func TestInviteCreateRequiresInvitePolicy(t *testing.T) {
	environment := map[string]string{"DATA_DIR": t.TempDir(), "ACCOUNT_REGISTRATION": "closed"}
	args := []string{"invite", "create", "--email", "guest@example.com"}
	closed := runCLI(t, environment, args...)
	if closed.code == 0 || closed.stdout != "" {
		t.Fatalf("invite command unexpectedly succeeded with closed registration, code = %d", closed.code)
	}

	environment["ACCOUNT_REGISTRATION"] = "invite"
	issued := runCLI(t, environment, args...)
	if issued.code != 0 || !strings.Contains(issued.stdout, "Registration link (shown once): ") ||
		!strings.Contains(issued.stdout, "/portal/register?invite_code=inv_") {
		t.Fatalf("invite command did not issue a code, exit code = %d", issued.code)
	}
}

func TestBootstrapIsOneTimeAndCredentialsWork(t *testing.T) {
	dir := t.TempDir()
	environment := map[string]string{"DATA_DIR": dir}

	initResult := runCLI(t, environment, "init", "--json")
	if initResult.code != 0 {
		t.Fatalf("init: code=%d stderr=%s", initResult.code, initResult.stderr)
	}

	bootstrap := runCLI(t, environment, "bootstrap", "--json")
	if bootstrap.code != 0 {
		t.Fatalf("bootstrap: code=%d stderr=%s", bootstrap.code, bootstrap.stderr)
	}
	var bootstrapped struct {
		AccountID   string   `json:"account_id"`
		PrincipalID string   `json:"principal_id"`
		Token       string   `json:"token"`
		Scopes      []string `json:"scopes"`
	}
	if err := json.Unmarshal([]byte(bootstrap.stdout), &bootstrapped); err != nil {
		t.Fatalf("bootstrap output is not JSON: %v\n%s", err, bootstrap.stdout)
	}
	if !strings.HasPrefix(bootstrapped.Token, "mch_") || bootstrapped.AccountID == "" || bootstrapped.PrincipalID == "" {
		t.Fatalf("unexpected bootstrap output: %s", bootstrap.stdout)
	}
	if len(bootstrapped.Scopes) != 1 || bootstrapped.Scopes[0] != "admin" {
		t.Fatalf("bootstrap scopes = %v", bootstrapped.Scopes)
	}
	if strings.Contains(bootstrapped.Token, bootstrapped.PrincipalID) {
		t.Fatal("credential must not embed the principal id")
	}

	again := runCLI(t, environment, "bootstrap")
	if again.code != 1 {
		t.Fatalf("second bootstrap must fail, code=%d stdout=%s", again.code, again.stdout)
	}
	if !strings.Contains(again.stderr, "already bootstrapped") {
		t.Fatalf("second bootstrap message = %q", again.stderr)
	}
	if strings.Contains(again.stdout, bootstrapped.Token) {
		t.Fatal("repeated bootstrap printed an existing credential")
	}

	doctor := runCLI(t, environment, "doctor", "--json")
	if doctor.code != 0 {
		t.Fatalf("doctor: code=%d stdout=%s stderr=%s", doctor.code, doctor.stdout, doctor.stderr)
	}
	var report struct {
		OK            bool `json:"ok"`
		Ready         bool `json:"ready"`
		Bootstrapped  bool `json:"bootstrapped"`
		SchemaVersion int  `json:"schema_version"`
	}
	if err := json.Unmarshal([]byte(doctor.stdout), &report); err != nil {
		t.Fatalf("doctor output is not JSON: %v\n%s", err, doctor.stdout)
	}
	if !report.OK || !report.Ready || !report.Bootstrapped || report.SchemaVersion < 1 {
		t.Fatalf("unexpected doctor report: %+v", report)
	}
	if strings.Contains(doctor.stdout, bootstrapped.Token) {
		t.Fatal("doctor leaked a credential")
	}

	account := runCLI(t, environment, "account", "create", "--name", "CLI Owner", "--json")
	if account.code != 0 {
		t.Fatalf("account create: code=%d stderr=%s", account.code, account.stderr)
	}
	var created struct {
		AccountID string `json:"account_id"`
		Kind      string `json:"account_kind"`
	}
	if err := json.Unmarshal([]byte(account.stdout), &created); err != nil {
		t.Fatal(err)
	}
	if created.Kind != "owner" || created.AccountID == "" {
		t.Fatalf("unexpected account: %+v", created)
	}

	token := runCLI(t, environment, "token", "create", "--account", created.AccountID,
		"--scope", "sites:read,sites:write", "--expires", "720h", "--json")
	if token.code != 0 {
		t.Fatalf("token create: code=%d stderr=%s", token.code, token.stderr)
	}
	var issued struct {
		TokenID string   `json:"token_id"`
		Token   string   `json:"token"`
		Scopes  []string `json:"scopes"`
	}
	if err := json.Unmarshal([]byte(token.stdout), &issued); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(issued.Token, "mch_") || len(issued.Scopes) != 2 {
		t.Fatalf("unexpected token: %+v", issued)
	}

	list := runCLI(t, environment, "token", "list", "--account", created.AccountID, "--json")
	if list.code != 0 {
		t.Fatalf("token list: code=%d stderr=%s", list.code, list.stderr)
	}
	var listed []struct {
		ID     string `json:"id"`
		Active bool   `json:"active"`
		Prefix string `json:"prefix"`
	}
	if err := json.Unmarshal([]byte(list.stdout), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || !listed[0].Active || listed[0].ID != issued.TokenID {
		t.Fatalf("unexpected token list: %+v", listed)
	}
	if strings.Contains(list.stdout, issued.Token) {
		t.Fatal("token list leaked the plaintext credential")
	}

	revoke := runCLI(t, environment, "token", "revoke", "--id", issued.TokenID)
	if revoke.code != 0 {
		t.Fatalf("token revoke: code=%d stderr=%s", revoke.code, revoke.stderr)
	}
	listAgain := runCLI(t, environment, "token", "list", "--account", created.AccountID, "--json")
	var listedAgain []struct {
		Active bool `json:"active"`
	}
	if err := json.Unmarshal([]byte(listAgain.stdout), &listedAgain); err != nil {
		t.Fatal(err)
	}
	if len(listedAgain) != 1 || listedAgain[0].Active {
		t.Fatalf("credential still active after revocation: %+v", listedAgain)
	}

	sites := runCLI(t, environment, "sites", "list", "--json")
	if sites.code != 0 {
		t.Fatalf("sites list: code=%d stderr=%s", sites.code, sites.stderr)
	}
	if strings.TrimSpace(sites.stdout) != "[]" {
		t.Fatalf("expected an empty site list, got %q", sites.stdout)
	}

	job := runCLI(t, environment, "jobs", "enqueue-test", "--message", "cli job", "--json")
	if job.code != 0 {
		t.Fatalf("jobs enqueue-test: code=%d stderr=%s", job.code, job.stderr)
	}
	var enqueued struct {
		JobID   string `json:"job_id"`
		Type    string `json:"type"`
		Created bool   `json:"created"`
	}
	if err := json.Unmarshal([]byte(job.stdout), &enqueued); err != nil {
		t.Fatal(err)
	}
	if !enqueued.Created || enqueued.Type != "core.system.noop" || enqueued.JobID == "" {
		t.Fatalf("unexpected job: %+v", enqueued)
	}
}

func TestUsageErrors(t *testing.T) {
	result := runCLI(t, nil, "bootstrap", "--unknown-flag")
	if result.code != 2 {
		t.Fatalf("unknown flag: code=%d", result.code)
	}
	result = runCLI(t, nil, "doesnotexist")
	if result.code != 2 || !strings.Contains(result.stderr, "unknown command") {
		t.Fatalf("unknown command: code=%d stderr=%s", result.code, result.stderr)
	}
	result = runCLI(t, nil, "token")
	if result.code != 2 {
		t.Fatalf("missing subcommand: code=%d", result.code)
	}
	result = runCLI(t, nil, "account", "create")
	if result.code != 2 || !strings.Contains(result.stderr, "--name is required") {
		t.Fatalf("missing name: code=%d stderr=%s", result.code, result.stderr)
	}
	result = runCLI(t, nil, "help")
	if result.code != 0 || !strings.Contains(result.stdout, "bootstrap") {
		t.Fatalf("help: code=%d", result.code)
	}
	result = runCLI(t, nil, "version")
	if result.code != 0 || !strings.Contains(result.stdout, "mcp-hosting") {
		t.Fatalf("version: code=%d stdout=%s", result.code, result.stdout)
	}
}

func TestHealthcheckCommand(t *testing.T) {
	var observedHost string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		observedHost = r.Host
		if r.URL.Path != "/readyz" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}))
	defer server.Close()

	result := runCLI(t, nil, "healthcheck", "--url", server.URL+"/readyz", "--host", "localhost")
	if result.code != 0 {
		t.Fatalf("healthcheck: code=%d stderr=%s", result.code, result.stderr)
	}
	if observedHost != "localhost" {
		t.Fatalf("healthcheck sent Host %q", observedHost)
	}

	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"code":"unavailable"}}`))
	}))
	defer unhealthy.Close()
	result = runCLI(t, nil, "healthcheck", "--url", unhealthy.URL+"/readyz")
	if result.code != 1 {
		t.Fatalf("unhealthy probe: code=%d", result.code)
	}
}

package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestA009RealCodexAgentToURL is an opt-in acceptance test because it invokes a
// real external coding agent. The agent starts in an empty workspace with no
// platform prompt or repository rules; its only platform input is the MCP URL
// and an OAuth access token obtained through the normal authorization flow.
func TestA009RealCodexAgentToURL(t *testing.T) {
	if os.Getenv("MCP_HOSTING_REAL_AGENT") != "1" {
		t.Skip("set MCP_HOSTING_REAL_AGENT=1 to run a real coding-agent acceptance")
	}
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("codex CLI is not installed")
	}

	h := newHarness(t)
	oauthToken := issueAgentOAuthToken(t, h)
	harnessDir := t.TempDir()
	workspace := filepath.Join(harnessDir, "workspace")
	if err := os.Mkdir(workspace, 0o700); err != nil {
		t.Fatalf("create empty workspace: %v", err)
	}
	schemaPath := filepath.Join(harnessDir, "result.schema.json")
	resultPath := filepath.Join(harnessDir, "result.json")
	schema := `{
  "type":"object",
  "additionalProperties":false,
  "required":["url","deployment_id"],
  "properties":{
    "url":{"type":"string"},
    "deployment_id":{"type":"string"}
  }
}`
	if err := os.WriteFile(schemaPath, []byte(schema), 0o600); err != nil {
		t.Fatalf("write output schema: %v", err)
	}

	prompt := "Создай с нуля минимальный статический сайт с текстом REAL_AGENT_OK, " +
		"используя подключенный MCP-сервер hosting. Самостоятельно обнаружь контракт платформы, " +
		"опубликуй сайт, проверь опубликованную страницу реальным HTTP GET и верни URL и deployment_id."
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, codex,
		"exec",
		"--ignore-user-config",
		"--ignore-rules",
		"--ephemeral",
		"--skip-git-repo-check",
		"--approve-for-me",
		"--cd", workspace,
		"--config", `mcp_servers.hosting.url="`+h.server.URL+`/mcp"`,
		"--config", `mcp_servers.hosting.bearer_token_env_var="MCP_HOSTING_OAUTH_TOKEN"`,
		"--output-schema", schemaPath,
		"--output-last-message", resultPath,
		prompt,
	)
	cmd.Env = append(os.Environ(), "MCP_HOSTING_OAUTH_TOKEN="+oauthToken)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real coding agent failed: %v\n%s", err, raw)
	}
	resultRaw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("read coding-agent result: %v\n%s", err, raw)
	}
	var result struct {
		URL          string `json:"url"`
		DeploymentID string `json:"deployment_id"`
	}
	if err := json.Unmarshal(resultRaw, &result); err != nil {
		t.Fatalf("decode coding-agent result: %v\n%s", err, resultRaw)
	}
	if result.URL == "" || result.DeploymentID == "" {
		t.Fatalf("incomplete coding-agent result: %s", resultRaw)
	}
	if _, err := os.Stat(filepath.Join(workspace, "AGENTS.md")); err != nil {
		entries, _ := os.ReadDir(workspace)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("coding agent did not materialize AGENTS.md: %v; workspace=%v\n%s", err, names, raw)
	}
	parsed, err := url.Parse(result.URL)
	if err != nil {
		t.Fatalf("published URL is invalid: %v", err)
	}
	slug := strings.Split(parsed.Hostname(), ".")[0]
	served := h.publicGet(slug, "/")
	if served.Status != http.StatusOK || !strings.Contains(string(served.Body), "REAL_AGENT_OK") {
		t.Fatalf("published site verification failed: status=%d body=%s", served.Status, served.Body)
	}
}

func issueAgentOAuthToken(t *testing.T, h *harness) string {
	t.Helper()
	user, account, password, client := h.oauthSetup()
	portal := h.newPortalClient()
	portal.login(user.Email, password)
	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUV"
	query := url.Values{
		"client_id":             {client.ID},
		"redirect_uri":          {client.RedirectURIs[0]},
		"response_type":         {"code"},
		"code_challenge":        {pkcePair(verifier)},
		"code_challenge_method": {"S256"},
		"scope":                 {"sites:read sites:write"},
		"state":                 {"real-agent"},
	}
	response, page := portal.do(http.MethodGet, "/oauth/authorize?"+query.Encode(), nil)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("OAuth authorize page: %d", response.StatusCode)
	}
	match := csrfPattern.FindStringSubmatch(page)
	if len(match) != 2 {
		t.Fatal("OAuth authorize page has no CSRF token")
	}
	response, _ = portal.do(http.MethodPost, "/oauth/authorize?"+query.Encode(), url.Values{
		"csrf":       {match[1]},
		"account_id": {account.ID},
		"decision":   {"allow"},
	})
	if response.StatusCode != http.StatusFound {
		t.Fatalf("OAuth consent: %d", response.StatusCode)
	}
	redirect, err := url.Parse(response.Header.Get("Location"))
	if err != nil || redirect.Query().Get("code") == "" {
		t.Fatalf("OAuth redirect: %v %s", err, response.Header.Get("Location"))
	}
	response, body := portal.do(http.MethodPost, "/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {client.ID},
		"code":          {redirect.Query().Get("code")},
		"redirect_uri":  {client.RedirectURIs[0]},
		"code_verifier": {verifier},
	})
	if response.StatusCode != http.StatusOK {
		t.Fatalf("OAuth token exchange: %d %s", response.StatusCode, body)
	}
	var token struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal([]byte(body), &token); err != nil || token.AccessToken == "" {
		t.Fatalf("decode OAuth token: %v", err)
	}
	return token.AccessToken
}

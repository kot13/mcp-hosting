package tests

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"mcp-hosting/internal/platform/agentknowledge"
	"mcp-hosting/internal/platform/config"
)

func TestA010RealCodexAgentPublishesDynamicSite(t *testing.T) {
	codex := realAgentExecutable(t)
	public := httptest.NewUnstartedServer(nil)
	t.Cleanup(public.Close)
	port := public.Listener.Addr().(*net.TCPAddr).Port
	worker := buildRenderWorker(t)
	h := newHarness(t, func(c *config.Config) {
		c.PublicPort = port
		c.RenderWorkerPath = worker
	})
	backend, err := url.Parse(h.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(backend)
	var productGETs, sitemapGETs atomic.Int64
	public.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/products/example/":
				productGETs.Add(1)
			case "/sitemap.xml":
				sitemapGETs.Add(1)
			}
		}
		proxy.ServeHTTP(w, r)
	})
	public.Start()

	const prompt = "Используя только подключённый MCP-сервер hosting и опубликованный им контракт, " +
		"создай с нуля сайт с серверным HTML-каталогом коллекции товаров, главной страницей и карточкой /products/example/. " +
		"Карточка должна показывать название REAL_DYNAMIC_AGENT_OK и значение цены в младших единицах как PRICE=12345, " +
		"а /sitemap.xml должен включать карточку. Материализуй инструкции проекта из контракта, опубликуй через MCP " +
		"и проверь карточку реальным HTTP GET. После публикации обнови цену через MCP до 54321, повтори HTTP GET карточки " +
		"и sitemap. Верни публичный URL карточки и deployment_id. Укажи только заявленные в контракте возможности."
	result := runRealAgent(t, h, codex, prompt, true)
	if productGETs.Load() < 2 || sitemapGETs.Load() == 0 {
		t.Fatalf("the agent did not verify the public pages: product GETs=%d, sitemap GETs=%d",
			productGETs.Load(), sitemapGETs.Load())
	}
	published, err := url.Parse(result.URL)
	if err != nil || published.Scheme != "http" || published.Path != "/products/example/" ||
		published.Port() != strconv.Itoa(port) ||
		!strings.HasSuffix(published.Hostname(), ".localhost") {
		t.Fatal("agent returned an unexpected published URL")
	}
	slug := strings.TrimSuffix(published.Hostname(), ".localhost")
	release, err := h.app.Deployments.ResolveActive(t.Context(), slug)
	if err != nil || release.DeploymentID != result.DeploymentID || len(release.RoutesJSON) == 0 {
		t.Fatal("the reported deployment is not the active dynamic release")
	}
	check := func() {
		t.Helper()
		page := h.publicGet(slug, published.Path)
		if page.Status != http.StatusOK || !strings.Contains(string(page.Body), "REAL_DYNAMIC_AGENT_OK") ||
			!strings.Contains(string(page.Body), "PRICE=54321") {
			t.Fatalf("unexpected dynamic page after the record update: status %d", page.Status)
		}
		sitemap := h.publicGet(slug, "/sitemap.xml")
		if sitemap.Status != http.StatusOK || !strings.Contains(string(sitemap.Body), published.String()) {
			t.Fatalf("published URL missing from sitemap: status %d", sitemap.Status)
		}
	}
	check()
	h.cfg.MCPEnabled = false
	h.restart()
	check()
	t.Logf("verified dynamic publication via MCP, deployment=%s", result.DeploymentID)
}

// The official MCP client can publish using inline knowledge without a
// resources/list or resources/read request.
func TestA010ProtocolOnlyClientPublishesDynamicSite(t *testing.T) {
	h := newHarness(t)
	session := h.mcpConnect(t, issueAgentOAuthToken(t, h))
	topics := []string{"dynamic-pages", "template-syntax", "route-configuration", "query-bindings", "template-functions", "pagination", "dynamic-seo"}
	contract := callToolOK(t, session, "get_development_contract", map[string]any{
		"response_mode": "inline", "topics": topics,
	})
	dynamic, _ := contract["dynamic_pages"].(map[string]any)
	if dynamic["supported"] != true || dynamic["template_engine"] != "go-html-v1" {
		t.Fatal("inline contract does not describe the active dynamic capability")
	}
	inline, _ := contract["topics"].([]any)
	if len(inline) != len(topics) {
		t.Fatal("inline contract omitted dynamic topics")
	}
	for _, entry := range inline {
		topic, _ := entry.(map[string]any)
		if content, _ := topic["content"].(string); content == "" {
			t.Fatalf("inline topic %v has no body", topic["id"])
		}
	}
	raw, err := json.Marshal(contract["project_instructions"])
	if err != nil {
		t.Fatal(err)
	}
	var instructions agentknowledge.ProjectInstructions
	if err := json.Unmarshal(raw, &instructions); err != nil {
		t.Fatal(err)
	}
	if status, err := agentknowledge.MaterializeProjectInstructions(t.TempDir(), instructions); err != nil || status != agentknowledge.MergeCreated {
		t.Fatalf("materialize instructions: %s, %v", status, err)
	}

	const slug = "protocol-dynamic"
	siteID := h.siteIDFromMCP(t, session, "Protocol Dynamic", slug)
	bundle := dynamicHelperBundle(t, true)
	prepared := callToolOK(t, session, "prepare_deployment", map[string]any{
		"site_id": siteID, "size_bytes": len(bundle), "sha256": sha256Hex(bundle),
	})
	deployment, _ := prepared["deployment"].(map[string]any)
	deploymentID, _ := deployment["id"].(string)
	uploadURL, _ := prepared["upload_url"].(string)
	if status, _ := h.uploadBundleURL(t, uploadURL, bundle); status != http.StatusOK {
		t.Fatalf("upload status %d", status)
	}
	validated := callToolOK(t, session, "validate_deployment", map[string]any{
		"site_id": siteID, "deployment_id": deploymentID,
	})
	if validated["valid"] != true {
		t.Fatal("dynamic bundle validation failed")
	}
	callToolOK(t, session, "publish_deployment", map[string]any{
		"site_id": siteID, "deployment_id": deploymentID, "idempotency_key": "protocol-dynamic",
	})
	page := h.publicGet(slug, "/")
	if page.Status != http.StatusOK || !strings.Contains(string(page.Body), "<h1>Home</h1>") {
		t.Fatalf("published dynamic root: %d", page.Status)
	}
}

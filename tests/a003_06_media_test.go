package tests

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/config"
)

// TestA003_06_MediaLifecycle covers upload, publication, public read and delete
// with quotas and references (A003-06).
func TestA003_06_MediaLifecycle(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Media", "media-site")

	body := []byte("fake-png-bytes-for-testing")
	mediaID, listResponse := h.mediaUpload(admin, siteID, "image/png", body)
	if mediaID == "" {
		t.Fatalf("media upload failed: %s", listResponse)
	}
	if listResponse.Status != http.StatusOK {
		t.Fatalf("media list: %s", listResponse)
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	listResponse.decode(t, &list)
	if len(list.Items) != 1 || list.Items[0]["id"] != mediaID {
		t.Fatalf("media list = %+v", list.Items)
	}
	if list.Items[0]["public"] != false {
		t.Fatal("media must be private after upload")
	}

	// Private objects are not served.
	if status := h.publicGet("media-site", "/_media/"+mediaID).Status; status != http.StatusNotFound {
		t.Fatalf("private media served: %d", status)
	}

	// Publishing makes it public with immutable caching.
	published := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/media/"+mediaID+"/publish",
		map[string]any{"public": true}, withToken(admin))
	if published.Status != http.StatusOK {
		t.Fatalf("publish media: %s", published)
	}
	fetched := h.publicGet("media-site", "/_media/"+mediaID)
	if fetched.Status != http.StatusOK {
		t.Fatalf("public media status = %d", fetched.Status)
	}
	if got := string(fetched.Body); got != string(body) {
		t.Fatalf("media body = %q", got)
	}
	if got := fetched.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("content type = %q", got)
	}
	if got := fetched.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("nosniff header = %q", got)
	}
	if got := fetched.Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Fatalf("cache control = %q", got)
	}
	if got := fetched.Header.Get("ETag"); !strings.HasPrefix(got, `"sha256-`) {
		t.Fatalf("etag = %q", got)
	}

	// Unpublishing hides it again.
	if response := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/media/"+mediaID+"/publish",
		map[string]any{"public": false}, withToken(admin)); response.Status != http.StatusOK {
		t.Fatalf("unpublish: %s", response)
	}
	if status := h.publicGet("media-site", "/_media/"+mediaID).Status; status != http.StatusNotFound {
		t.Fatalf("unpublished media still served: %d", status)
	}

	// Delete removes the object and is idempotent from the client's view.
	if response := h.request(http.MethodDelete, managementHost,
		"/management/v1/sites/"+siteID+"/media/"+mediaID, nil, withToken(admin)); response.Status != http.StatusOK {
		t.Fatalf("delete media: %s", response)
	}
	if response := h.request(http.MethodDelete, managementHost,
		"/management/v1/sites/"+siteID+"/media/"+mediaID, nil, withToken(admin)); response.Status != http.StatusNotFound {
		t.Fatalf("second delete status = %d", response.Status)
	}
}

// TestA003_06_MediaPolicy covers MIME policy, checksums and quotas.
func TestA003_06_MediaPolicy(t *testing.T) {
	h := newHarness(t, func(cfg *config.Config) {
		cfg.MediaMaxBytes = 1024
		cfg.MediaQuotaBytes = 1024
	})
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Media Policy", "media-policy")

	for _, mime := range []string{"image/svg+xml", "text/html", "application/javascript"} {
		response := h.request(http.MethodPost, managementHost,
			"/management/v1/sites/"+siteID+"/media",
			map[string]any{"mime": mime, "size_bytes": 10, "sha256": strings.Repeat("a", 64)},
			withToken(admin))
		if response.Status != http.StatusUnsupportedMediaType {
			t.Fatalf("%s accepted: %d %s", mime, response.Status, response)
		}
	}

	// Size above the per-object limit.
	tooBig := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/media",
		map[string]any{"mime": "image/png", "size_bytes": 4096, "sha256": strings.Repeat("a", 64)},
		withToken(admin))
	if tooBig.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized media status = %d body=%s", tooBig.Status, tooBig)
	}

	// Quota: the first object fits, the second does not.
	if _, upload := h.mediaUpload(admin, siteID, "image/png", bytes.Repeat([]byte("a"), 900)); upload.Status != http.StatusOK {
		t.Fatalf("first upload: %s", upload)
	}
	second := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/media",
		map[string]any{"mime": "image/png", "size_bytes": 500, "sha256": strings.Repeat("b", 64)},
		withToken(admin))
	if second.Status != http.StatusConflict || second.errorCode() != "media_quota_exceeded" {
		t.Fatalf("quota status = %d body=%s", second.Status, second)
	}

	// Checksum mismatch is rejected and leaves no object behind.
	payload := []byte("payload-that-does-not-match")
	sum := sha256.Sum256(payload)
	prepared := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/media",
		map[string]any{"mime": "image/png", "size_bytes": len(payload), "sha256": hex.EncodeToString(sum[:])},
		withToken(admin))
	if prepared.Status != http.StatusCreated {
		t.Fatalf("prepare: %s", prepared)
	}
	var prepareBody struct {
		UploadToken string `json:"upload_token"`
	}
	prepared.decode(t, &prepareBody)
	forged := bytes.Repeat([]byte("x"), len(payload))
	request, err := http.NewRequest(http.MethodPut,
		h.server.URL+"/management/v1/media-uploads/"+prepareBody.UploadToken, bytes.NewReader(forged))
	if err != nil {
		t.Fatal(err)
	}
	request.Host = managementHost
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("forged upload status = %d", response.StatusCode)
	}

	// A tampered token is rejected.
	bad := h.request(http.MethodPost, managementHost, "/management/v1/sites/"+siteID+"/media", nil, withToken(admin))
	_ = bad
	request, err = http.NewRequest(http.MethodPut,
		h.server.URL+"/management/v1/media-uploads/forged.token", bytes.NewReader([]byte("x")))
	if err != nil {
		t.Fatal(err)
	}
	request.Host = managementHost
	forgedResponse, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = forgedResponse.Body.Close() }()
	if forgedResponse.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged token status = %d", forgedResponse.StatusCode)
	}
}

// TestA003_06_MediaReferencesBlockDeletion proves a referenced object cannot be
// deleted and that file fields resolve to public URLs only (A003-06).
func TestA003_06_MediaReferencesBlockDeletion(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Media Refs", "media-refs")

	schema := `{"schema_version":1,"collections":[{
		"name":"products",
		"fields":{
			"title":{"type":"string","required":true},
			"photo":{"type":"file"},
			"published":{"type":"boolean","default":false}
		},
		"access":{"public_read":{"fields":["title","photo"],"where":{"published":true}},"public_write":false}
	}]}`
	h.applySchema(admin, siteID, schema)

	mediaID, _ := h.mediaUpload(admin, siteID, "image/png", []byte("photo-bytes"))
	if mediaID == "" {
		t.Fatal("media upload failed")
	}
	created := h.upsert(admin, siteID, "products", []map[string]any{
		{"title": "With photo", "photo": mediaID, "published": true},
	})
	if created.Status != http.StatusOK {
		t.Fatalf("record with file: %s", created)
	}

	// Private media in a public projection becomes null, not a broken URL.
	var page struct {
		Items []map[string]any `json:"items"`
	}
	if status := h.publicJSON(t, "media-refs", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("public read: %d", status)
	}
	if len(page.Items) != 1 || page.Items[0]["photo"] != nil {
		t.Fatalf("private media leaked: %+v", page.Items)
	}

	// Publishing the media exposes the URL.
	if response := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/media/"+mediaID+"/publish",
		map[string]any{"public": true}, withToken(admin)); response.Status != http.StatusOK {
		t.Fatalf("publish media: %s", response)
	}
	if status := h.publicJSON(t, "media-refs", "/_api/v1/collections/products", &page); status != http.StatusOK {
		t.Fatalf("public read after publish: %d", status)
	}
	if page.Items[0]["photo"] != "/_media/"+mediaID {
		t.Fatalf("public file projection = %v", page.Items[0]["photo"])
	}

	// Deleting a referenced object is refused.
	refused := h.request(http.MethodDelete, managementHost,
		"/management/v1/sites/"+siteID+"/media/"+mediaID, nil, withToken(admin))
	if refused.Status != http.StatusConflict || refused.errorCode() != "media_referenced" {
		t.Fatalf("referenced delete status = %d body=%s", refused.Status, refused)
	}

	// Removing the reference allows deletion.
	var records struct {
		Items []map[string]any `json:"items"`
	}
	h.listRecords(admin, siteID, "products", "").decode(t, &records)
	recordID, _ := records.Items[0]["id"].(string)
	if response := h.upsert(admin, siteID, "products", []map[string]any{
		{"id": recordID, "photo": nil},
	}); response.Status != http.StatusOK {
		t.Fatalf("clear reference: %s", response)
	}
	if response := h.request(http.MethodDelete, managementHost,
		"/management/v1/sites/"+siteID+"/media/"+mediaID, nil, withToken(admin)); response.Status != http.StatusOK {
		t.Fatalf("delete after clearing reference: %s", response)
	}
}

// TestA003_06_MediaIsolationAcrossSites proves media IDs do not resolve on other
// site origins.
func TestA003_06_MediaIsolationAcrossSites(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	first := h.newSite(admin, "Media A", "media-a")
	second := h.newSite(admin, "Media B", "media-b")
	mediaID, _ := h.mediaUpload(admin, first, "image/png", []byte("shared-bytes"))
	if mediaID == "" {
		t.Fatal("upload failed")
	}
	if response := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+first+"/media/"+mediaID+"/publish",
		map[string]any{"public": true}, withToken(admin)); response.Status != http.StatusOK {
		t.Fatalf("publish: %s", response)
	}
	if status := h.publicGet("media-a", "/_media/"+mediaID).Status; status != http.StatusOK {
		t.Fatalf("own media: %d", status)
	}
	if status := h.publicGet("media-b", "/_media/"+mediaID).Status; status != http.StatusNotFound {
		t.Fatalf("cross-site media: %d", status)
	}
	_ = second
	var list struct {
		Items []map[string]any `json:"items"`
	}
	h.request(http.MethodGet, managementHost, "/management/v1/sites/"+second+"/media", nil, withToken(admin)).decode(t, &list)
	if len(list.Items) != 0 {
		t.Fatalf("media leaked between sites: %+v", list.Items)
	}
}

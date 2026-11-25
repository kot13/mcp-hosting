package tests

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// collectionSchema builds a collections declaration with one products collection.
func collectionSchema(extra string) string {
	return fmt.Sprintf(`{
		"schema_version": 1,
		"collections": [{
			"name": "products",
			"fields": {
				"title": {"type":"string","required":true,"max_length":200},
				"slug": {"type":"string","required":true,"unique":true},
				"price_minor": {"type":"integer","min":0},
				"price": {"type":"decimal","scale":2},
				"published": {"type":"boolean","default":false},
				"body": {"type":"text"},
				"meta": {"type":"json"},
				"released_at": {"type":"datetime"}
			},
			"access": {
				"public_read": {
					"fields":["title","slug","price","published"],
					"where":{"published":true},
					"filterable":["slug"],
					"sortable":["title","price"]
				},
				"public_write": false
			}
		}%s]
	}`, extra)
}

// applySchema runs plan + apply and returns the resulting revision.
func (h *harness) applySchema(token, siteID, schema string) int {
	h.t.Helper()
	revision := h.schemaRevision(token, siteID)
	plan := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/plan",
		map[string]any{"expected_revision": revision, "schema": json.RawMessage(schema)}, withToken(token))
	if plan.Status != http.StatusOK {
		h.t.Fatalf("plan schema: status=%d body=%s", plan.Status, plan)
	}
	var planBody struct {
		PlanID string `json:"plan_id"`
	}
	plan.decode(h.t, &planBody)
	applied := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/schema/apply",
		map[string]any{"plan_id": planBody.PlanID, "expected_revision": revision}, withToken(token))
	if applied.Status != http.StatusOK {
		h.t.Fatalf("apply schema: status=%d body=%s", applied.Status, applied)
	}
	var result struct {
		Revision int `json:"revision"`
	}
	applied.decode(h.t, &result)
	return result.Revision
}

func (h *harness) schemaRevision(token, siteID string) int {
	h.t.Helper()
	response := h.request(http.MethodGet, managementHost, "/management/v1/sites/"+siteID+"/schema", nil, withToken(token))
	if response.Status != http.StatusOK {
		h.t.Fatalf("read schema: status=%d body=%s", response.Status, response)
	}
	var body struct {
		Revision int `json:"revision"`
	}
	response.decode(h.t, &body)
	return body.Revision
}

// upsert writes records and returns the decoded items.
func (h *harness) upsert(token, siteID, collection string, records []map[string]any) apiResponse {
	h.t.Helper()
	return h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/collections/"+collection+"/records:upsert",
		map[string]any{"records": records}, withToken(token))
}

func (h *harness) listRecords(token, siteID, collection, query string) apiResponse {
	h.t.Helper()
	return h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/collections/"+collection+"/records"+query, nil, withToken(token))
}

// publicGet performs a same-origin public read on a site host.
func (h *harness) publicGet(slug, path string) apiResponse {
	h.t.Helper()
	return h.request(http.MethodGet, slug+".localhost", path, nil)
}

// publicJSON performs a public GET and decodes the body.
func (h *harness) publicJSON(t *testing.T, slug, path string, dst any) int {
	t.Helper()
	response := h.publicGet(slug, path)
	if response.Status == http.StatusOK {
		response.decode(t, dst)
	}
	return response.Status
}

// product returns a valid products record.
func product(title, slug string, published bool) map[string]any {
	return map[string]any{
		"title":     title,
		"slug":      slug,
		"published": published,
		"price":     "12.50",
	}
}

// mediaUpload prepares and uploads a media object, returning its ID.
func (h *harness) mediaUpload(token, siteID, mime string, body []byte) (string, apiResponse) {
	h.t.Helper()
	sum := sha256.Sum256(body)
	prepared := h.request(http.MethodPost, managementHost,
		"/management/v1/sites/"+siteID+"/media",
		map[string]any{"mime": mime, "size_bytes": len(body), "sha256": hex.EncodeToString(sum[:])},
		withToken(token))
	if prepared.Status != http.StatusCreated {
		return "", prepared
	}
	var prepareBody struct {
		MediaID     string `json:"media_id"`
		UploadToken string `json:"upload_token"`
	}
	prepared.decode(h.t, &prepareBody)
	request, err := http.NewRequest(http.MethodPut,
		h.server.URL+"/management/v1/media-uploads/"+prepareBody.UploadToken, strings.NewReader(string(body)))
	if err != nil {
		h.t.Fatal(err)
	}
	request.Host = managementHost
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	uploaded := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/media", nil, withToken(token))
	return prepareBody.MediaID, uploaded
}

// bundleWithSchema builds a plain static bundle that also carries a collections
// declaration, mirroring what a real frontend repository produces.
func bundleWithSchema(t *testing.T, schema, backendSchema string) []byte {
	t.Helper()
	manifest := `{"schema_version":1,"name":"Schema Bundle","public_dir":"public","backend":{"collections":"backend/collections.json"},"routing":{"clean_urls":true,"not_found":"404.html"}}`
	entries := []zipEntry{
		{Name: "manifest.json", Body: []byte(manifest)},
		{Name: "public/index.html", Body: []byte(`<!doctype html><h1>schema bundle</h1>`)},
		{Name: "public/404.html", Body: []byte(`<!doctype html><h1>404</h1>`)},
		{Name: "backend/collections.json", Body: []byte(backendSchema)},
	}
	return makeZip(t, entries)
}

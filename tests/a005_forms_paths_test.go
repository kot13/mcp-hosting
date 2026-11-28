package tests

import (
	"net/http"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/agentknowledge"
)

// The demo-request bundle of the reported issue, kept byte-for-byte so the
// regression is reproducible: a form whose field rule narrows `name`.
const demoSchema = `{
  "schema_version": 1,
  "collections": [
    {
      "name": "demo_requests",
      "fields": {
        "name": { "type": "string", "required": true, "max_length": 100 }
      },
      "access": { "public_read": null, "public_write": false }
    }
  ]
}`

const demoForms = `{
  "schema_version": 1,
  "forms": [
    {
      "name": "demo_request",
      "collection": "demo_requests",
      "fields": {
        "name": { "required": true, "max_length": 100 }
      },
      "actions": [{ "type": "core.record.create" }]
    }
  ]
}`

const demoManifest = `{
  "schema_version": 1,
  "name": "talumi-form-repro",
  "public_dir": "public",
  "backend": {
    "collections": "backend/collections.json",
    "forms": "backend/forms.json"
  },
  "routing": { "not_found": "404.html" }
}`

const demoPage = `<!doctype html>
<html lang="ru">
<meta charset="utf-8">
<title>Запросить демо</title>
<form id="demo-request" method="post" action="/_forms/v1/demo_request">
  <label>Имя <input name="name" required maxlength="100"></label>
  <button type="submit">Отправить заявку</button>
  <p id="result" role="status"></p>
</form>`

const demoNotFound = `<!doctype html>
<html lang="ru">
<meta charset="utf-8">
<title>Страница не найдена</title>
<h1>Страница не найдена</h1>
</html>`

func demoBundle(t *testing.T, formsJSON string) []byte {
	t.Helper()
	return makeZip(t, []zipEntry{
		{Name: "manifest.json", Body: []byte(demoManifest)},
		{Name: "public/index.html", Body: []byte(demoPage)},
		{Name: "public/404.html", Body: []byte(demoNotFound)},
		{Name: "backend/collections.json", Body: []byte(demoSchema)},
		{Name: "backend/forms.json", Body: []byte(formsJSON)},
	})
}

// validationIssues reads the report of a validate call. Validation problems
// are reported in the response, not in a transport error.
func validationIssues(t *testing.T, response apiResponse) []map[string]any {
	t.Helper()
	var envelope struct {
		Validation struct {
			Valid  bool             `json:"valid"`
			Errors []map[string]any `json:"errors"`
		} `json:"validation"`
	}
	if response.Status != http.StatusOK {
		t.Fatalf("validate: %s", response)
	}
	response.decode(t, &envelope)
	if envelope.Validation.Valid {
		t.Fatalf("validation unexpectedly accepted the bundle: %s", response)
	}
	return envelope.Validation.Errors
}

// TestA005_08_FormDeclarationErrorNamesKeyPath is the regression for the issue
// where a misplaced "type" in a field rule produced `unknown field "type"`
// without a path, leaving it unclear whether the field or the action was wrong.
func TestA005_08_FormDeclarationErrorNamesKeyPath(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	siteID := h.newSite(admin, "Demo Requests", "demo-forms")

	// The original bundle validates and accepts a submission.
	goodID := h.prepareAndUpload(admin, siteID, demoBundle(t, demoForms))
	if response := h.validateDeployment(admin, siteID, goodID); response.Status != http.StatusOK {
		t.Fatalf("validate original bundle: %s", response)
	}
	if response := h.publishDeployment(admin, siteID, goodID, ""); response.Status != http.StatusOK {
		t.Fatalf("publish original bundle: %s", response)
	}
	submission := h.request(http.MethodPost, "demo-forms.localhost", "/_forms/v1/demo_request",
		map[string]any{"name": "Тестовая заявка"}, withHeader("Content-Type", "application/json"))
	if submission.Status != http.StatusCreated {
		t.Fatalf("submission: %s", submission)
	}
	list := h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/forms/demo_request/submissions?limit=50&offset=0", nil, withToken(admin))
	if list.Status != http.StatusOK || !strings.Contains(string(list.Body), `"total":1`) {
		t.Fatalf("list_submissions: %s", list)
	}

	// Adding "type" to the field rule is rejected with the exact key path.
	withType := strings.Replace(demoForms, `"name": { "required": true, "max_length": 100 }`,
		`"name": { "type": "string", "required": true, "max_length": 100 }`, 1)
	if withType == demoForms {
		t.Fatal("fixture replacement failed")
	}
	badID := h.prepareAndUpload(admin, siteID, demoBundle(t, withType))
	errors := validationIssues(t, h.validateDeployment(admin, siteID, badID))
	if len(errors) != 1 {
		t.Fatalf("errors = %+v", errors)
	}
	if errors[0]["path"] != "backend/forms.json:forms[0].fields.name.type" {
		t.Fatalf("path = %q, want backend/forms.json:forms[0].fields.name.type (%+v)", errors[0]["path"], errors[0])
	}
	if !strings.Contains(errors[0]["message"].(string), "unknown field") {
		t.Fatalf("message = %v", errors[0]["message"])
	}

	// Removing the key again validates, and the published release (untouched
	// by a failed deployment) keeps accepting submissions.
	fixedID := h.prepareAndUpload(admin, siteID, demoBundle(t, demoForms))
	if response := h.validateDeployment(admin, siteID, fixedID); response.Status != http.StatusOK {
		t.Fatalf("validate fixed bundle: %s", response)
	}
	second := h.request(http.MethodPost, "demo-forms.localhost", "/_forms/v1/demo_request",
		map[string]any{"name": "Вторая заявка"}, withHeader("Content-Type", "application/json"))
	if second.Status != http.StatusCreated {
		t.Fatalf("submission after fix: %s", second)
	}
	list = h.request(http.MethodGet, managementHost,
		"/management/v1/sites/"+siteID+"/forms/demo_request/submissions?limit=50&offset=0", nil, withToken(admin))
	if !strings.Contains(string(list.Body), `"total":2`) {
		t.Fatalf("list_submissions after fix: %s", list)
	}
}

// TestA005_09_FormsKnowledgeHasWorkingExample proves the data-and-forms topic
// and the contract carry the working example and the forms schema (Issue: the
// topic must show a valid declaration and how to read error paths).
func TestA005_09_FormsKnowledgeHasWorkingExample(t *testing.T) {
	h := newHarness(t)
	admin := h.bootstrapAdmin()
	session := h.mcpConnect(t, admin)

	contract := callToolOK(t, session, "get_development_contract", map[string]any{})
	resources, _ := contract["resources"].(map[string]any)
	for key, want := range map[string]string{
		"forms_schema":  agentknowledge.FormsSchemaURI,
		"example_forms": agentknowledge.ExampleFormsURI,
		"forms_topic":   agentknowledge.TopicURI(agentknowledge.TopicDataAndForms),
	} {
		if resources[key] != want {
			t.Fatalf("resources[%q] = %v, want %q", key, resources[key], want)
		}
	}
	forms, _ := contract["forms"].(map[string]any)
	if forms["schema"] != agentknowledge.FormsSchemaURI || forms["example"] != agentknowledge.ExampleFormsURI {
		t.Fatalf("contract.forms = %+v", forms)
	}
	if !strings.Contains(forms["error_paths"].(string), "forms[i].fields") {
		t.Fatalf("contract.forms.error_paths = %v", forms["error_paths"])
	}

	inline := callToolOK(t, session, "get_development_contract", map[string]any{
		"response_mode": "inline",
		"topics":        []string{"data-and-forms"},
	})
	var topicBody string
	for _, item := range inline["topics"].([]any) {
		entry := item.(map[string]any)
		if entry["id"] == "data-and-forms" {
			topicBody, _ = entry["content"].(string)
		}
	}
	for _, needle := range []string{
		"platform://schema/forms/v1",
		`"actions": [{ "type": "core.record.create" }]`,
		"backend/forms.json:forms[0].fields.name.type",
		"A field rule has no `type`",
		demoManifest,
	} {
		if !strings.Contains(topicBody, needle) {
			t.Fatalf("data-and-forms topic is missing %q", needle)
		}
	}
	if strings.Contains(topicBody, agentknowledge.FormExamplePlaceholder) {
		t.Fatal("data-and-forms topic kept the example placeholder")
	}

	// The example shipped as a resource is the declaration the server accepts:
	// every JSON block of the example is a valid bundle declaration.
	example, err := agentknowledge.New().Example("forms")
	if err != nil {
		t.Fatal(err)
	}
	// The example is pretty-printed without indentation; compare on the
	// whitespace-free form of each declaration.
	compact := func(doc string) string { return strings.Join(strings.Fields(doc), "") }
	trimmed := compact(example)
	for _, form := range []string{demoForms, demoManifest, demoSchema} {
		if !strings.Contains(trimmed, compact(form)) {
			t.Fatalf("working example diverged from the validated demo bundle:\n%s", form)
		}
	}
}

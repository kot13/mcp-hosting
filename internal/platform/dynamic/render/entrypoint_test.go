package render

import "testing"

// Review R3 (spec 010 P1): the entry-point check must use the release registry.
// Building a one-file registry reported every legitimate partial as a missing
// include, so a normal bundle (pages plus partials) failed validation.
func TestVerifyPageResolvesPartials(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/p.html": `<!doctype html><body>{{ template "partials/h" . }}{{ template "partials/nested/c" . }}</body>`,
	}, map[string]string{
		"partials/h.html":        `{{ define "partials/h" }}<header>hi</header>{{ end }}`,
		"partials/nested/c.html": `{{ define "partials/nested/c" }}<footer>c</footer>{{ end }}`,
	})
	if err := reg.VerifyPage("pages/p.html"); err != nil {
		t.Fatalf("entry point with partials rejected: %v", err)
	}
	if err := reg.VerifyPage("pages/absent.html"); err == nil {
		t.Fatal("unknown page must be rejected")
	}
}

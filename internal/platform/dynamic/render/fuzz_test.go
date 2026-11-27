package render

import "testing"

// FuzzBuild ensures the template registry never panics while parsing and
// AST-validating hostile template source (FR-260/261, A010-09).
func FuzzBuild(f *testing.F) {
	seeds := []string{
		`<h1>{{ .title }}</h1>`,
		`{{ if .a }}x{{ else }}y{{ end }}`,
		`{{ range .items }}{{ .name }}{{ end }}`,
		`{{ range .items }}{{ range .x.items }}{{ end }}{{ end }}`,
		`{{ call .fn }}`,
		`{{ printf "%s" .x }}`,
		`{{ range 5 }}x{{ end }}`,
		`{{ define "p" }}x{{ end }}{{ template "p" . }}`,
		`{{ $x := 1 }}{{ $x }}`,
		`{{ .a.Method }}`,
		`{{ $x = 1 }}`,
		`{{ break }}`,
		`{{ block "b" . }}x{{ end }}`,
		`{{ `,
		`{{ end }}`,
		``,
		`<script>{{ .json }}</script>`,
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, body string) {
		// Either Build rejects the source or it produces a usable registry; it
		// must never panic. A successful build must be executable or return an
		// error, never crash.
		reg, err := Build([]Source{
			{Path: "pages/x.html", Body: body},
			{Path: "partials/p.html", Body: `{{ define "p" }}<b>x</b>{{ end }}`},
		})
		if err != nil {
			return
		}
		data := map[string]any{
			"title": "t",
			"a":     true,
			"items": []map[string]any{{"name": "n", "x": map[string]any{"items": []any{}}}},
			"json":  "j",
		}
		_, _ = reg.Execute("pages/x.html", data)
	})
}

// FuzzHelperFormatting ensures the formatting helpers never panic and stay
// bounded on hostile values.
func FuzzHelperFormatting(f *testing.F) {
	f.Add("1234", "RUB")
	f.Add("-1", "JPY")
	f.Add("abc", "USD")
	f.Add("", "")
	f.Fuzz(func(t *testing.T, amount, currency string) {
		_, _ = money(amount, currency)
		_, _ = number(amount)
		_, _ = date(amount, currency)
		_ = truncate(amount, len(amount))
		_ = groupThousands(amount)
	})
}

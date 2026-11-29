package routes

import (
	"testing"

	"mcp-hosting/internal/platform/schemacontract"
)

const schemaJSON = `{"schema_version":1,"collections":[
 {"name":"products","fields":{"slug":{"type":"string","required":true,"unique":true},"title":{"type":"string"},"price":{"type":"integer"},"secret":{"type":"string"},"published":{"type":"boolean","default":false}},
  "access":{"public_read":{"fields":["id","slug","title","price"],"where":{"published":true},"filterable":["slug"],"sortable":["title"]}}},
 {"name":"leads","fields":{"email":{"type":"string","required":true}},
  "access":{}}
]}`

func parseSchema(t *testing.T) *schemacontract.Schema {
	t.Helper()
	schema, problems := schemacontract.Parse([]byte(schemaJSON))
	if len(problems) > 0 {
		t.Fatalf("schema problems: %+v", problems)
	}
	return schema
}

func checkDoc(t *testing.T, body string) []string {
	t.Helper()
	doc, issues := Parse([]byte(body), 1<<20)
	for _, is := range issues {
		if is.Severity == "error" {
			t.Fatalf("parse error: %+v", is)
		}
	}
	var codes []string
	for _, is := range CheckAgainstSchema(doc, parseSchema(t)) {
		codes = append(codes, is.Code)
	}
	return codes
}

func TestCheckAgainstSchemaValid(t *testing.T) {
	codes := checkDoc(t, `{"schema_version":1,"template_engine":"go-html-v1","routes":[
	 {"name":"product","path":"/p/{slug}/","template":"pages/p.html","queries":{"product":{"collection":"products","mode":"one","fields":["id","slug","title"],"filter":{"slug":{"from":"route.slug"}},"required":true}},"sitemap":{"query":"product","params":{"slug":"slug"}}},
	 {"name":"catalog","path":"/c/","template":"pages/c.html","queries":{"products":{"collection":"products","mode":"many","fields":["id","title"],"sort":"title","limit":20}}}
	]}`)
	if len(codes) != 0 {
		t.Fatalf("expected no issues, got %v", codes)
	}
}

func TestCheckAgainstSchemaRejects(t *testing.T) {
	cases := map[string]string{
		"unknown collection": `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/r/","template":"pages/r.html","queries":{"q":{"collection":"missing","mode":"many","fields":["id"]}}}]}`,
		"private collection": `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/r/","template":"pages/r.html","queries":{"q":{"collection":"leads","mode":"many","fields":["id"]}}}]}`,
		"non-public field":   `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/r/","template":"pages/r.html","queries":{"q":{"collection":"products","mode":"many","fields":["secret"]}}}]}`,
		"non-filterable":     `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/r/","template":"pages/r.html","queries":{"q":{"collection":"products","mode":"many","fields":["id"],"filter":{"title":"x"}}}}]}`,
		"non-sortable":       `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/r/","template":"pages/r.html","queries":{"q":{"collection":"products","mode":"many","fields":["id"],"sort":"price"}}}]}`,
		"one without unique": `{"schema_version":1,"template_engine":"go-html-v1","routes":[{"name":"r","path":"/r/{slug}/","template":"pages/r.html","queries":{"q":{"collection":"products","mode":"one","fields":["id"],"filter":{"title":{"from":"route.slug"}}}}}]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if len(checkDoc(t, body)) == 0 {
				t.Fatalf("expected an incompatibility for %s", name)
			}
		})
	}
}

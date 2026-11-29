package render

import "testing"

func TestRejectIncludeCycle(t *testing.T) {
	cases := map[string][]Source{
		"direct self include": {{Path: "pages/p.html", Body: `{{ template "pages/p.html" . }}`}},
		"two-hop cycle": {
			{Path: "pages/p.html", Body: `{{ template "partials/a" . }}`},
			{Path: "partials/a.html", Body: `{{ define "partials/a" }}{{ template "partials/b" . }}{{ end }}`},
			{Path: "partials/b.html", Body: `{{ define "partials/b" }}{{ template "partials/a" . }}{{ end }}`},
		},
		"diamond is legal": {
			{Path: "pages/p.html", Body: `{{ template "partials/a" . }}{{ template "partials/b" . }}`},
			{Path: "partials/a.html", Body: `{{ define "partials/a" }}{{ template "partials/c" . }}{{ end }}`},
			{Path: "partials/b.html", Body: `{{ define "partials/b" }}{{ template "partials/c" . }}{{ end }}`},
			{Path: "partials/c.html", Body: `{{ define "partials/c" }}c{{ end }}`},
		},
	}
	for name, srcs := range cases {
		_, err := Build(srcs)
		wantReject := name != "diamond is legal"
		if wantReject && err == nil {
			t.Errorf("%s: expected rejection", name)
		}
		if !wantReject && err != nil {
			t.Errorf("%s: expected acceptance, got %v", name, err)
		}
	}
}

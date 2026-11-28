package render

import (
	"errors"
	"math"
	"strings"
	"testing"

	"mcp-hosting/internal/platform/dynamic/routes"
)

func TestMoneyGolden(t *testing.T) {
	cases := []struct {
		minor    any
		currency string
		want     string
	}{
		{123456, "RUB", "₽1 234,56"},
		{0, "USD", "$0,00"},
		{-500, "EUR", "−€5,00"},
		{1234, "JPY", "¥1 234"},
		{999999999, "RUB", "₽9 999 999,99"},
		{7, "RUB", "₽0,07"},
	}
	for _, tc := range cases {
		got, err := money(tc.minor, tc.currency)
		if err != nil {
			t.Fatalf("money(%v,%s): %v", tc.minor, tc.currency, err)
		}
		if got != tc.want {
			t.Fatalf("money(%v,%s) = %q, want %q", tc.minor, tc.currency, got, tc.want)
		}
	}
	if _, err := money(100, "XXX"); !errors.Is(err, ErrUnknownCurrency) {
		t.Fatalf("expected unknown currency error, got %v", err)
	}
	if _, err := money("abc", "RUB"); err == nil {
		t.Fatal("expected error for non-integer minor amount")
	}
}

func TestNumberGolden(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{1234567, "1 234 567"},
		{"1234.5600", "1 234.5600"},
		{"-42", "-42"},
		{int64(999), "999"},
		{"", ""},
	}
	for _, tc := range cases {
		got, err := number(tc.in)
		if err != nil {
			t.Fatalf("number(%v): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("number(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if _, err := number(1.5); err == nil {
		t.Fatal("float must be rejected (no rounding)")
	}
	if _, err := number("12a"); err == nil {
		t.Fatal("invalid decimal must be rejected")
	}
}

func TestDateGolden(t *testing.T) {
	raw := "2026-11-27T20:12:59Z"
	for _, tc := range []struct{ format, want string }{
		{"date", "2026-11-27"},
		{"datetime", "2026-11-27 20:12"},
		{"iso", "2026-11-27T20:12:59Z"},
	} {
		got, err := date(raw, tc.format)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Fatalf("date(%s) = %q, want %q", tc.format, got, tc.want)
		}
	}
	if _, err := date(raw, "relative"); err == nil {
		t.Fatal("unsupported format must be rejected")
	}
	if got, err := date("", "date"); err != nil || got != "" {
		t.Fatalf("empty date = %q, %v", got, err)
	}
}

func helperContext() *HelperContext {
	return &HelperContext{
		SiteLanguage:    "ru",
		RouteName:       "catalog",
		PublicMedia:     map[string]struct{}{"md_abcdefghijklmnopqrstuvwxyz": {}},
		PaginationParam: "page",
		Routes: []routes.Route{
			{Name: "catalog", Path: "/catalog/"},
			{Name: "product", Path: "/products/{slug}/"},
		},
	}
}

func TestMediaURLPrivacy(t *testing.T) {
	h := helperContext()
	if got := h.mediaURL("md_abcdefghijklmnopqrstuvwxyz"); got != "/_media/md_abcdefghijklmnopqrstuvwxyz" {
		t.Fatalf("public media url = %q", got)
	}
	// Private / foreign / malformed ids never leak a URL.
	for _, id := range []any{"md_privateprivateprivatepri", "evil", "", nil, "../etc/passwd", "md_ABCDEFGHIJKLMNOPQRSTUVWXYZ"} {
		if got := h.mediaURL(id); got != "" {
			t.Fatalf("mediaURL(%v) = %q, want empty", id, got)
		}
	}
}

func TestMediaURLPreviewPrefix(t *testing.T) {
	// Media is site-global: preview must not prefix it, because the signed
	// preview prefix is a reserved root the router rejects for /_media.
	h := helperContext()
	h.PreviewPrefix = "/_platform/preview/tok"
	if got := h.mediaURL("md_abcdefghijklmnopqrstuvwxyz"); got != "/_media/md_abcdefghijklmnopqrstuvwxyz" {
		t.Fatalf("preview media url = %q", got)
	}
}

func TestAssetURL(t *testing.T) {
	h := helperContext()
	if got := h.assetURL("/assets/style.css"); got != "/assets/style.css" {
		t.Fatalf("assetURL = %q", got)
	}
	for _, bad := range []any{"../../etc/passwd", "//evil.com/x.css", "https://evil.com/x.css", "assets/x.css", "/a/../b.css", "/a\\b.css"} {
		if got := h.assetURL(bad); got != "" {
			t.Fatalf("assetURL(%v) = %q, want empty", bad, got)
		}
	}
	h.PreviewPrefix = "/_platform/preview/tok"
	if got := h.assetURL("/assets/style.css"); got != "/_platform/preview/tok/assets/style.css" {
		t.Fatalf("preview assetURL = %q", got)
	}
}

func TestURL(t *testing.T) {
	h := helperContext()
	got, err := h.url("product", "slug", "bike")
	if err != nil || got != "/products/bike/" {
		t.Fatalf("url = %q, %v", got, err)
	}
	if _, err := h.url("missing", "slug", "x"); !errors.Is(err, ErrUnknownRoute) {
		t.Fatalf("expected unknown route, got %v", err)
	}
	if _, err := h.url("product", "slug", "bad.value"); err == nil {
		t.Fatal("invalid slug must be rejected")
	}
	if _, err := h.url("product"); err == nil {
		t.Fatal("missing param must be rejected")
	}
	if _, err := h.url("catalog", "extra", "1"); err == nil {
		t.Fatal("unexpected param must be rejected")
	}
	h.PreviewPrefix = "/_platform/preview/tok"
	if got, _ := h.url("catalog"); got != "/_platform/preview/tok/catalog/" {
		t.Fatalf("preview url = %q", got)
	}
}

func TestPageURL(t *testing.T) {
	h := helperContext()
	got, err := h.pageURL(int64(1), 1)
	if err != nil || got != "/catalog/?page=2" {
		t.Fatalf("pageURL = %q, %v", got, err)
	}
	got, err = h.pageURL(int64(2), -1)
	if err != nil || got != "/catalog/" {
		t.Fatalf("pageURL back to 1 = %q, %v", got, err)
	}
	if _, err := h.pageURL(int64(1), 2); err == nil {
		t.Fatal("delta other than ±1 must be rejected")
	}
	if _, err := h.pageURL(int64(1), -1); err == nil {
		t.Fatal("page below 1 must be rejected")
	}
	h.PaginationParam = ""
	if _, err := h.pageURL(int64(1), 1); err == nil {
		t.Fatal("pageURL without pagination must fail")
	}
}

func TestHelpersInTemplate(t *testing.T) {
	reg := buildRegistry(t, map[string]string{
		"pages/x.html": `<a href="{{ url "product" "slug" "bike" }}">{{ money .p "RUB" }}</a>`,
	}, nil)
	h := &HelperContext{Routes: []routes.Route{{Name: "product", Path: "/products/{slug}/"}}}
	out, err := reg.ExecuteWithFuncs("pages/x.html", map[string]any{"p": 123456}, h.FuncMap())
	if err != nil {
		t.Fatal(err)
	}
	body := string(out)
	if !strings.Contains(body, `href="/products/bike/"`) || !strings.Contains(body, "₽1 234,56") {
		t.Fatalf("rendered = %s", body)
	}
}

// F12: pageURL must work on parameterized routes, using the route's current
// parameter values, and must reject overflow instead of panicking.
func TestPageURLOnParameterizedRoute(t *testing.T) {
	h := helperContext()
	h.RouteName = "product"
	h.RouteParams = map[string]string{"slug": "bike"}
	got, err := h.pageURL(int64(1), 1)
	if err != nil || got != "/products/bike/?page=2" {
		t.Fatalf("pageURL on parameterized route = %q, %v", got, err)
	}
	got, err = h.pageURL(int64(2), -1)
	if err != nil || got != "/products/bike/" {
		t.Fatalf("pageURL back to page 1 = %q, %v", got, err)
	}

	// A route parameter that is not a valid slug must not be emitted.
	h.RouteParams = map[string]string{"slug": "bad/value"}
	if _, err := h.pageURL(int64(1), 1); err == nil {
		t.Fatal("invalid route parameter must be rejected")
	}
	// A missing route parameter is not invented.
	h.RouteParams = map[string]string{}
	if _, err := h.pageURL(int64(1), 1); err == nil {
		t.Fatal("missing route parameter must be rejected")
	}

	// The page index is bounded (int32) so the later offset arithmetic in the
	// resolver cannot overflow; every out-of-range value is an error, never a
	// wrap-around URL.
	overflow := map[int64]int64{math.MaxInt64: 1, math.MaxInt64 - 1: 1, math.MinInt64: -1, 1<<31 - 1: 1}
	for current, delta := range overflow {
		if _, err := h.pageURL(current, delta); err == nil {
			t.Fatalf("pageURL(%d, %d) must reject overflow", current, delta)
		}
	}
}

// F12: pageURL preserves other declared query values but never emits the
// pagination parameter as well as appending it.
func TestPageURLKeepsQueryValues(t *testing.T) {
	h := helperContext()
	h.QueryValues = map[string]string{"page": "1", "sort": "price"}
	got, err := h.pageURL(int64(1), 1)
	if err != nil || got != "/catalog/?page=2&sort=price" {
		t.Fatalf("pageURL = %q, %v", got, err)
	}
}

// F13: mediaURL must accept the projected public media path that Data API puts
// in a `file` field, and only references present in the resolved context.
func TestMediaURLFromProjectedField(t *testing.T) {
	data := map[string]any{
		"product": map[string]any{
			"title": "Bike",
			"image": "/_media/md_abcdefghijklmnopqrstuvwxyz",
		},
	}
	h := &HelperContext{PublicMedia: map[string]struct{}{"md_abcdefghijklmnopqrstuvwxyz": {}}}
	product := data["product"].(map[string]any)
	if got := h.mediaURL(product["image"]); got != "/_media/md_abcdefghijklmnopqrstuvwxyz" {
		t.Fatalf("mediaURL(projected path) = %q", got)
	}
	// The bare id keeps working.
	if got := h.mediaURL("md_abcdefghijklmnopqrstuvwxyz"); got != "/_media/md_abcdefghijklmnopqrstuvwxyz" {
		t.Fatalf("mediaURL(id) = %q", got)
	}
	// Private media is projected to nil, so it can never be resolved.
	data["product"].(map[string]any)["image"] = nil
	// Private media is projected to null by the read service, and the allowlist
	// contains only confirmed ids, so nothing resolves.
	h = &HelperContext{PublicMedia: map[string]struct{}{}}
	if got := h.mediaURL("/_media/md_zzzzzzzzzzzzzzzzzzzzzzzz"); got != "" {
		t.Fatalf("unknown media resolved: %q", got)
	}
	// A crafted path with traversal never resolves.
	if got := h.mediaURL("/_media/../../etc/passwd"); got != "" {
		t.Fatalf("traversal resolved: %q", got)
	}
}

// F13: a media path in a list item resolves, and only for a confirmed id.
func TestMediaURLFromListItem(t *testing.T) {
	h := &HelperContext{PublicMedia: map[string]struct{}{"md_abcdefghijklmnopqrstuvwxyz": {}}}
	if got := h.mediaURL("/_media/md_abcdefghijklmnopqrstuvwxyz"); got != "/_media/md_abcdefghijklmnopqrstuvwxyz" {
		t.Fatalf("media from many items = %q", got)
	}
	// Visibility is not inferred from the string: an unconfirmed path is empty.
	if got := h.mediaURL("/_media/md_zzzzzzzzzzzzzzzzzzzzzzzz"); got != "" {
		t.Fatalf("unconfirmed media resolved: %q", got)
	}
}

// Review R4: media is site-global, so the preview prefix must not be applied —
// a prefixed media path is a reserved root the router rejects.
func TestMediaURLPreviewPrefixFromProjectedField(t *testing.T) {
	h := &HelperContext{PublicMedia: map[string]struct{}{"md_abcdefghijklmnopqrstuvwxyz": {}}, PreviewPrefix: "/_platform/preview/tok"}
	if got := h.mediaURL("/_media/md_abcdefghijklmnopqrstuvwxyz"); got != "/_media/md_abcdefghijklmnopqrstuvwxyz" {
		t.Fatalf("preview media url = %q", got)
	}
}

// Package render: request-specific helper functions (FR-262, FR-263).
//
// These helpers depend on bounded, immutable per-request presentation data
// (the release's route registry, the public media allowlist, the preview
// prefix, the current pagination parameter). They are installed on a CLONE of
// the cached template registry for the duration of one render and never mutate
// the cached prototype (FR-260).
package render

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"mcp-hosting/internal/platform/dynamic/routes"
)

// HelperContext is the immutable, bounded per-request state used by the
// context-dependent helpers. It is built once per page request and never
// shared across requests or written to a cached template.
type HelperContext struct {
	// SiteLanguage drives locale-sensitive formatting fallbacks.
	SiteLanguage string
	// RouteName is the current route ("" when unknown).
	RouteName string
	// Routes is the release route registry, used by url().
	Routes []routes.Route
	// PublicMedia is the set of published media ids of this site. Any id not
	// present resolves to "" (private/missing/foreign media never leak).
	PublicMedia  map[string]struct{}
	StaticAssets map[string]struct{}
	// PreviewPrefix is "" in production and the signed preview path prefix in
	// preview, e.g. "/_platform/preview/<token>".
	PreviewPrefix string
	// PaginationParam is the declared pagination parameter of the current
	// route ("" when the route has none).
	PaginationParam string
	PaginationMax   int64
	// QueryValues are the validated declared query parameters of the request.
	QueryValues map[string]string
	// RouteParams are the validated path parameters of the current request,
	// used by pageURL to rebuild a parameterized canonical path.
	RouteParams map[string]string
}

var (
	// ErrUnknownCurrency is returned by money for an unsupported ISO code.
	ErrUnknownCurrency = errors.New("render: unknown currency")
	// ErrUnknownRoute is returned by url for a name outside the registry.
	ErrUnknownRoute = errors.New("render: unknown route")
)

// supportedCurrencies maps ISO 4217 codes to their minor-unit exponent.
var supportedCurrencies = map[string]int{
	"RUB": 2, "USD": 2, "EUR": 2, "GBP": 2, "KZT": 2, "BYN": 2,
	"UAH": 2, "PLN": 2, "TRY": 2, "CHF": 2, "JPY": 0, "CNY": 2,
}

// currencySymbols gives a deterministic display symbol per currency.
var currencySymbols = map[string]string{
	"RUB": "₽", "USD": "$", "EUR": "€", "GBP": "£", "KZT": "₸", "BYN": "Br",
	"UAH": "₴", "PLN": "zł", "TRY": "₺", "CHF": "CHF", "JPY": "¥", "CNY": "¥",
}

// mediaIDPattern bounds a media identifier to the platform id shape so a
// template can never inject a path or URL through mediaURL (FR-265).
var mediaIDPattern = regexp.MustCompile(`^[a-z]+_[a-z2-7]{10,40}$`)

// mediaIDFromPath extracts the id of a canonical public media path.
func mediaIDFromPath(value string) (string, bool) {
	const prefix = "/_media/"
	if !strings.HasPrefix(value, prefix) {
		return "", false
	}
	id := strings.TrimPrefix(value, prefix)
	if !mediaIDPattern.MatchString(id) {
		return "", false
	}
	return id, true
}

// mediaURL returns a same-site public media path for an id in the request's
// public media allowlist, or "" for private/missing/foreign media. It performs
// no database or network access (helpers are precomputed, FR-262).
//
// A `file` field in the template context is already a public media path
// (Data API projects it that way), so both forms are accepted: the bare id and
// the projected path.
func (h *HelperContext) mediaURL(v any) string {
	value, ok := v.(string)
	if !ok || value == "" {
		return ""
	}
	id := value
	if strings.HasPrefix(value, "/_media/") {
		parsed, valid := mediaIDFromPath(value)
		if !valid {
			return ""
		}
		id = parsed
	}
	if !mediaIDPattern.MatchString(id) {
		return ""
	}
	if _, public := h.PublicMedia[id]; !public {
		return ""
	}
	// Media is site-global, not part of a release: its only URL is
	// /_media/<id>, which the platform serves for every origin of the site. The
	// signed preview prefix addresses a release and is reserved, so prefixing
	// the media path produced a URL the router rejects (review R4).
	return "/_media/" + id
}

// assetURL returns a canonical root-relative path to a static asset of the
// active/preview release. Traversal, absolute and external URLs are rejected
// (returns ""), and preview adds the preview prefix.
func (h *HelperContext) assetURL(v any) string {
	p, ok := v.(string)
	if !ok || p == "" {
		return ""
	}
	if strings.ContainsAny(p, "\x00\\?#%") {
		return ""
	}
	if strings.HasPrefix(p, "//") || strings.Contains(p, "://") {
		return ""
	}
	if !strings.HasPrefix(p, "/") {
		return ""
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return ""
		}
	}
	if h.StaticAssets != nil {
		if _, exists := h.StaticAssets[p]; !exists {
			return ""
		}
	}
	return h.PreviewPrefix + p
}

// url builds the canonical path of a named route with the given key/value
// pairs. The exact key set must equal the route's path parameters.
func (h *HelperContext) url(name string, kv ...any) (string, error) {
	var route *routes.Route
	for i := range h.Routes {
		if h.Routes[i].Name == name {
			route = &h.Routes[i]
			break
		}
	}
	if route == nil {
		return "", fmt.Errorf("%w: %q", ErrUnknownRoute, name)
	}
	segments, ok := routes.SplitPath(route.Path)
	if !ok {
		return "", fmt.Errorf("render: route %q has an invalid path", name)
	}
	if len(kv)%2 != 0 {
		return "", errors.New("render: url requires key/value pairs")
	}
	values := make(map[string]string, len(kv)/2)
	for i := 0; i < len(kv); i += 2 {
		key, ok := kv[i].(string)
		if !ok {
			return "", errors.New("render: url key must be a string")
		}
		if _, duplicate := values[key]; duplicate {
			return "", errors.New("render: url has repeated parameter keys")
		}
		values[key] = scalarToString(kv[i+1])
	}
	out := "/"
	for _, seg := range segments {
		if seg.Param == "" {
			out += seg.Literal + "/"
			continue
		}
		v, present := values[seg.Param]
		if !present {
			return "", fmt.Errorf("render: url %q missing parameter %q", name, seg.Param)
		}
		if !routes.ValidSlugValue(v) {
			return "", fmt.Errorf("render: url %q has an invalid %q value", name, seg.Param)
		}
		out += v + "/"
		delete(values, seg.Param)
	}
	if len(values) > 0 {
		return "", fmt.Errorf("render: url %q has unexpected parameters", name)
	}
	return h.PreviewPrefix + out, nil
}

// pageURL changes the current route's declared pagination parameter by -1/+1,
// preserving other declared query values and omitting page=1.
func (h *HelperContext) pageURL(current, delta any) (string, error) {
	cur, ok := toIntAny(current)
	if !ok {
		return "", errors.New("render: pageURL current must be an integer")
	}
	d, ok := toIntAny(delta)
	if !ok || (d != 1 && d != -1) {
		return "", errors.New("render: pageURL delta must be -1 or 1")
	}
	if h.PaginationParam == "" {
		return "", errors.New("render: pageURL used on a route without pagination")
	}
	if cur < 1 || cur == math.MaxInt64 && d == 1 {
		return "", errors.New("render: pageURL out of range")
	}
	next := cur + d
	if next < 1 || h.PaginationMax > 0 && next > h.PaginationMax {
		return "", errors.New("render: pageURL out of range")
	}
	var route *routes.Route
	for i := range h.Routes {
		if h.Routes[i].Name == h.RouteName {
			route = &h.Routes[i]
			break
		}
	}
	if route == nil {
		return "", fmt.Errorf("%w: %q", ErrUnknownRoute, h.RouteName)
	}
	// Rebuild the route's canonical path from the current request's path
	// parameters. On a parameterized route the page link is exactly what a
	// paginated category/product listing needs; refusing it made the template
	// fail at render time. A missing or invalid slug is an error rather than a
	// guessed URL.
	path, err := fillRoutePath(route.Path, h.RouteParams)
	if err != nil {
		return "", err
	}
	parts := make([]string, 0, len(h.QueryValues)+1)
	for key, val := range h.QueryValues {
		if key == h.PaginationParam {
			continue
		}
		parts = append(parts, key+"="+urlQueryEscape(val))
	}
	if next > 1 {
		parts = append(parts, h.PaginationParam+"="+strconv.FormatInt(next, 10))
	}
	result := h.PreviewPrefix + path
	if len(parts) > 0 {
		sortStrings(parts)
		result += "?" + strings.Join(parts, "&")
	}
	return result, nil
}

// fillRoutePath substitutes {param} segments with validated slug values.
// RouteParamNames lists the parameter names of a route path pattern.
func RouteParamNames(pattern string) []string {
	var names []string
	for _, seg := range strings.Split(strings.TrimSuffix(pattern, "/"), "/") {
		if name, ok := pathParam(seg); ok {
			names = append(names, name)
		}
	}
	return names
}

func fillRoutePath(pattern string, params map[string]string) (string, error) {
	segments := strings.Split(strings.TrimSuffix(pattern, "/"), "/")
	var out strings.Builder
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		out.WriteString("/")
		if name, ok := pathParam(seg); ok {
			value, present := params[name]
			if !present || !routes.ValidSlugValue(value) {
				return "", fmt.Errorf("render: pageURL missing or invalid route parameter %q", name)
			}
			out.WriteString(value)
			continue
		}
		out.WriteString(seg)
	}
	out.WriteString("/")
	return out.String(), nil
}

// pathParam reports whether a path segment is a whole {param}.
func pathParam(seg string) (string, bool) {
	if len(seg) < 3 || seg[0] != '{' || seg[len(seg)-1] != '}' {
		return "", false
	}
	name := seg[1 : len(seg)-1]
	if strings.ContainsAny(name, "{}") {
		return "", false
	}
	return name, true
}

// FuncMap returns the per-request helper functions closing over this context.
func (h *HelperContext) FuncMap() map[string]any {
	return map[string]any{
		"mediaURL": h.mediaURL,
		"assetURL": h.assetURL,
		"url":      h.url,
		"pageURL":  h.pageURL,
	}
}

// --- money / number / date (deterministic, no float) ---

// money formats an integer minor-unit amount with the given ISO 4217 currency
// exactly, without floating point (FR-262).
func money(minor any, currency any) (string, error) {
	amount, ok := toInt64Any(minor)
	if !ok {
		return "", fmt.Errorf("%w: money requires an integer minor amount", ErrMissingData)
	}
	code, ok := currency.(string)
	if !ok {
		return "", ErrUnknownCurrency
	}
	exponent, ok := supportedCurrencies[strings.ToUpper(code)]
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownCurrency, code)
	}
	symbol := currencySymbols[strings.ToUpper(code)]
	negative := amount < 0
	magnitude := uint64(amount)
	if negative {
		magnitude = uint64(-(amount + 1)) + 1
	}
	var whole, frac string
	if exponent == 0 {
		whole = strconv.FormatUint(magnitude, 10)
	} else {
		div := uint64(1)
		for i := 0; i < exponent; i++ {
			div *= 10
		}
		whole = strconv.FormatUint(magnitude/div, 10)
		remainder := magnitude % div
		digits := strconv.FormatUint(remainder, 10)
		for len(digits) < exponent {
			digits = "0" + digits
		}
		frac = digits
	}
	whole = groupThousands(whole)
	out := symbol + whole
	if frac != "" {
		out += "," + frac
	}
	if negative {
		out = "−" + out
	}
	return out, nil
}

// number formats an integer or canonical decimal string without float rounding.
func number(v any) (string, error) {
	switch t := v.(type) {
	case int:
		return groupThousands(strconv.FormatInt(int64(t), 10)), nil
	case int64:
		return groupThousands(strconv.FormatInt(t, 10)), nil
	case string:
		if t == "" {
			return "", nil
		}
		negative := strings.HasPrefix(t, "-")
		body := strings.TrimPrefix(t, "-")
		whole, frac, hasFrac := strings.Cut(body, ".")
		if !isDigits(whole) || (hasFrac && !isDigits(frac)) {
			return "", fmt.Errorf("%w: number requires an integer or decimal string", ErrMissingData)
		}
		out := groupThousands(whole)
		if hasFrac {
			out += "." + frac
		}
		if negative {
			out = "-" + out
		}
		return out, nil
	default:
		return "", fmt.Errorf("%w: number requires an integer or decimal string", ErrMissingData)
	}
}

// dateFormats is the closed allowlist of supported datetime layouts.
var dateFormats = map[string]string{
	"date":     "2006-01-02",
	"datetime": "2006-01-02 15:04",
	"iso":      time.RFC3339,
}

// date formats an RFC3339 UTC timestamp with one of the allowlisted formats.
func date(v any, format any) (string, error) {
	raw, ok := v.(string)
	if !ok || raw == "" {
		return "", nil
	}
	name, _ := format.(string)
	layout, ok := dateFormats[name]
	if !ok {
		return "", fmt.Errorf("render: unsupported date format %q", name)
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return "", errors.New("render: date requires an RFC3339 timestamp")
	}
	return parsed.UTC().Format(layout), nil
}

// --- small helpers ---

func scalarToString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case bool:
		if t {
			return "true"
		}
		return "false"
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func toIntAny(v any) (int64, bool) { return toInt64Any(v) }

func toInt64Any(v any) (int64, bool) {
	switch t := v.(type) {
	case int:
		return int64(t), true
	case int64:
		return t, true
	case float64:
		if t != float64(int64(t)) {
			return 0, false
		}
		return int64(t), true
	default:
		return 0, false
	}
}

func groupThousands(digits string) string {
	if len(digits) <= 3 {
		return digits
	}
	var b strings.Builder
	lead := len(digits) % 3
	if lead > 0 {
		b.WriteString(digits[:lead])
	}
	for i := lead; i < len(digits); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(digits[i : i+3])
	}
	return b.String()
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// urlQueryEscape escapes a query value conservatively.
func urlQueryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02X", c)
	}
	return b.String()
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

package bundle

import (
	"path"
	"strings"
)

// ReservedSegments are platform-owned root paths. Static content may never use
// them, so a bundle cannot shadow the platform API (FR-030).
var ReservedSegments = map[string]struct{}{
	"_api": {}, "_forms": {}, "_media": {}, "_analytics": {}, "_platform": {},
}

// allowedMediaTypes is the publication allowlist. Unknown extensions are
// rejected instead of being served with a guessed type (FR-022, ADR-0011).
var allowedMediaTypes = map[string]string{
	".html":  "text/html",
	".htm":   "text/html",
	".css":   "text/css",
	".js":    "text/javascript",
	".mjs":   "text/javascript",
	".json":  "application/json",
	".txt":   "text/plain",
	".xml":   "application/xml",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".webp":  "image/webp",
	".avif":  "image/avif",
	".ico":   "image/x-icon",
	".woff":  "font/woff",
	".woff2": "font/woff2",
	".ttf":   "font/ttf",
	".otf":   "font/otf",
	".eot":   "application/vnd.ms-fontobject",
	".pdf":   "application/pdf",
	".mp4":   "video/mp4",
	".webm":  "video/webm",
	".mp3":   "audio/mpeg",
	".ogg":   "audio/ogg",
	".wasm":  "application/wasm",
}

// PlatformFileNames are not publishable inside public/.
var PlatformFileNames = map[string]struct{}{
	"manifest.json": {}, "files.json": {}, "bundle.zip": {},
}

// MIMEType returns the media type of a public file. The second result is false
// when the extension is not in the allowlist.
func MIMEType(name string) (string, bool) {
	ext := strings.ToLower(path.Ext(name))
	mediaType, ok := allowedMediaTypes[ext]
	return mediaType, ok
}

// IsTextMediaType reports whether a charset should be appended to Content-Type.
func IsTextMediaType(mediaType string) bool {
	switch mediaType {
	case "text/html", "text/css", "text/javascript", "application/json", "text/plain", "application/xml", "image/svg+xml":
		return true
	}
	return false
}

// IsReservedRootPath reports whether the first URL segment is platform-owned.
func IsReservedRootPath(p string) bool {
	first := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 2)[0]
	_, reserved := ReservedSegments[strings.ToLower(first)]
	return reserved
}

// NormalizeEntryPath canonicalizes a ZIP entry name and validates it. The second
// value is a stable validation code (empty when valid).
func NormalizeEntryPath(raw string) (string, string) {
	if raw == "" {
		return "", "invalid_path"
	}
	if strings.ContainsAny(raw, "\x00\\") {
		return "", "zip_slip"
	}
	if len(raw) > 1024 {
		return "", "invalid_path"
	}
	if strings.HasPrefix(raw, "/") {
		return "", "zip_slip"
	}
	if len(raw) >= 2 && raw[1] == ':' && isASCIIAlpha(raw[0]) {
		return "", "zip_slip"
	}

	trimmed := strings.TrimSuffix(raw, "/")
	segments := strings.Split(trimmed, "/")
	for _, segment := range segments {
		switch {
		case segment == "" || segment == "." || segment == "..":
			return "", "zip_slip"
		case len(segment) > 255:
			return "", "invalid_path"
		case segment[0] == '.' && !(segment == ".well-known" && len(segments) > 0):
			return "", "hidden_path"
		}
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", "zip_slip"
	}
	if cleaned != trimmed {
		return "", "invalid_path"
	}
	return cleaned, ""
}

// NormalizePublicPath validates a public path from the manifest (for example
// routing.not_found) and returns it relative to public/.
func NormalizePublicPath(raw string) (string, bool) {
	cleaned, code := NormalizeEntryPath(strings.TrimPrefix(strings.TrimSpace(raw), "/"))
	if code != "" {
		return "", false
	}
	if _, platform := PlatformFileNames[strings.ToLower(path.Base(cleaned))]; platform {
		return "", false
	}
	return cleaned, true
}

// CheckPublicFile validates a canonical public file path against the publication
// policy. It returns a stable code and message.
func CheckPublicFile(canonical string) (code, message string) {
	if IsReservedRootPath(canonical) {
		return "reserved_path", "path uses a reserved platform prefix"
	}
	if _, platform := PlatformFileNames[strings.ToLower(path.Base(canonical))]; platform {
		return "reserved_path", "file name is reserved by the platform"
	}
	if _, ok := MIMEType(canonical); !ok {
		return "unsupported_file_type", "file type is not in the publication allowlist"
	}
	return "", ""
}

// isCaseFoldDuplicate reports whether two paths collide when lowercased.
func isCaseFoldDuplicate(a, b string) bool {
	return strings.EqualFold(a, b)
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

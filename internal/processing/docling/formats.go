package docling

import (
	"mime"
	"path"
	"strings"
)

// supportedTypes maps the content types docling converts to a canonical type.
var supportedTypes = map[string]bool{
	"application/pdf": true,
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   true,
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": true,
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         true,
	"text/html":     true,
	"text/markdown": true,
	"text/csv":      true,
	"text/asciidoc": true,
	"image/png":     true,
	"image/jpeg":    true,
	"image/tiff":    true,
	"image/bmp":     true,
	"image/webp":    true,
}

// extensionTypes maps file extensions to a content type, used when the
// declared type is missing or the generic application/octet-stream.
var extensionTypes = map[string]string{
	".pdf":      "application/pdf",
	".docx":     "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".pptx":     "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".xlsx":     "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".html":     "text/html",
	".htm":      "text/html",
	".md":       "text/markdown",
	".markdown": "text/markdown",
	".csv":      "text/csv",
	".adoc":     "text/asciidoc",
	".asciidoc": "text/asciidoc",
	".png":      "image/png",
	".jpg":      "image/jpeg",
	".jpeg":     "image/jpeg",
	".tif":      "image/tiff",
	".tiff":     "image/tiff",
	".bmp":      "image/bmp",
	".webp":     "image/webp",
}

// resolveType returns the lower-cased media type without parameters. When
// the declared type is empty or application/octet-stream it falls back to
// the type implied by objectKey's extension (which may stay octet-stream).
func resolveType(contentType, objectKey string) string {
	mt := strings.ToLower(strings.TrimSpace(contentType))
	if parsed, _, err := mime.ParseMediaType(mt); err == nil {
		mt = parsed
	} else if i := strings.IndexByte(mt, ';'); i >= 0 {
		mt = strings.TrimSpace(mt[:i])
	}
	if mt == "" || mt == "application/octet-stream" {
		if t, ok := extensionTypes[strings.ToLower(path.Ext(objectKey))]; ok {
			return t
		}
		if mt == "" {
			return "application/octet-stream"
		}
	}
	return mt
}

// Supported reports whether docling can convert a blob of the given content
// type; objectKey's extension decides when the type is generic.
func Supported(contentType, objectKey string) bool {
	return supportedTypes[resolveType(contentType, objectKey)]
}

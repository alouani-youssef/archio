package docling

import "testing"

func TestFormats_Normalize(t *testing.T) {
	cases := []struct {
		contentType, key string
		want             bool
	}{
		{"Application/PDF; charset=binary", "a/b", true},
		{"application/zip", "a/b.zip", false},
		{"application/octet-stream", "a/b.DOCX", true},
		{"application/octet-stream", "a/b.bin", false},
		{"", "a/b.pdf", true},
		{"text/plain", "a/b.txt", false},
		{"image/png", "x", true},
		{"text/markdown", "x", true},
	}
	for _, c := range cases {
		if got := Supported(c.contentType, c.key); got != c.want {
			t.Errorf("Supported(%q, %q) = %v, want %v", c.contentType, c.key, got, c.want)
		}
	}
}

func TestFormats_MislabelledTypeFallsBackToExtension(t *testing.T) {
	cases := []struct {
		contentType, key string
		supported        bool
		resolved         string
	}{
		{"text/plain", "notes.md", true, "text/markdown"},
		{"application/x-www-form-urlencoded", "r.pdf", true, "application/pdf"},
		{"application/vnd.ms-excel", "a.csv", true, "text/csv"},
		{"text/plain; charset=utf-8", "dir/README.MD", true, "text/markdown"},
		{"text/plain", "a.txt", false, "text/plain"},
		{"application/zip", "a.zip", false, "application/zip"},
		// A supported declared type wins over the extension.
		{"image/png", "photo.jpg", true, "image/png"},
	}
	for _, c := range cases {
		if got := Supported(c.contentType, c.key); got != c.supported {
			t.Errorf("Supported(%q, %q) = %v, want %v", c.contentType, c.key, got, c.supported)
		}
		if got := resolveType(c.contentType, c.key); got != c.resolved {
			t.Errorf("resolveType(%q, %q) = %q, want %q", c.contentType, c.key, got, c.resolved)
		}
	}
}

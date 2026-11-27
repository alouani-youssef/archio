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

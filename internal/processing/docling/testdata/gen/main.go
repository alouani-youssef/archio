// Command gen writes sample.pdf: a 2-page PDF with a text layer, a title and
// two section headers. Run from the testdata directory: go run ./gen sample.pdf
package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"
)

type line struct {
	font string // F1 regular, F2 bold
	size int
	text string
}

var pages = [][]line{
	{
		{"F2", 24, "Archio Document Processing Guide"},
		{"F2", 16, "1. Ingestion"},
		{"F1", 11, "Archio accepts files through its HTTP API and stores every upload as an immutable object."},
		{"F1", 11, "Each object is hashed on arrival so that identical uploads are detected and deduplicated."},
		{"F1", 11, "After the upload completes, the object is queued for background processing by a worker."},
		{"F1", 11, "The worker reads the stored file and never modifies the original bytes on disk."},
		{"F1", 11, ""},
		{"F1", 11, "Failed jobs are retried with an increasing delay before they are marked as failed."},
		{"F1", 11, "Operators can inspect the state of every job through the same API."},
	},
	{
		{"F2", 16, "2. Conversion and Search"},
		{"F1", 11, "A document converter turns each supported file into Markdown and a structured document."},
		{"F1", 11, "The structured document keeps headings, paragraphs and page numbers for every element."},
		{"F1", 11, "The text is then split into chunks that respect headings and a maximum token budget."},
		{"F1", 11, "Every chunk is embedded as a vector and stored next to its heading path."},
		{"F1", 11, ""},
		{"F1", 11, "Search queries are embedded with the same model and matched against the stored vectors."},
		{"F1", 11, "Results point back to the original document and the page where the passage was found."},
	},
}

func esc(s string) string {
	return strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(s)
}

func main() {
	var objs []string
	// 1 catalog, 2 pages, 3 F1, 4 F2, then page/content pairs.
	objs = append(objs, "<< /Type /Catalog /Pages 2 0 R >>")
	kids := ""
	for i := range pages {
		kids += fmt.Sprintf("%d 0 R ", 5+2*i)
	}
	objs = append(objs, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", kids, len(pages)))
	objs = append(objs, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	objs = append(objs, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold >>")
	for i, p := range pages {
		var c bytes.Buffer
		y := 760
		for _, l := range p {
			if l.text != "" {
				fmt.Fprintf(&c, "BT /%s %d Tf 72 %d Td (%s) Tj ET\n", l.font, l.size, y, esc(l.text))
			}
			y -= l.size + 14
			if l.font == "F2" {
				y -= 6
			}
		}
		objs = append(objs, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>", 6+2*i))
		objs = append(objs, fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", c.Len(), c.String()))
	}
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offs := make([]int, len(objs))
	for i, o := range objs {
		offs[i] = out.Len()
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	x := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, o := range offs {
		fmt.Fprintf(&out, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, x)
	if err := os.WriteFile(os.Args[1], out.Bytes(), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

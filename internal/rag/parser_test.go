package rag

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestParseTextAndMarkdown(t *testing.T) {
	const text = "\uFEFF# Start ##\r\n\r\nfirst\r\n\r\n```sh\n# inside\n```\n\n## Child\nlast"
	want := []Block{{Text: "Start", Heading: 1}, {Text: "first"}, {Text: "```sh\n# inside\n```"}, {Text: "Child", Heading: 2}, {Text: "last"}}
	for _, typ := range []string{"text/plain; charset=utf-8", "text/markdown; charset=utf-8"} {
		got, err := Parse(t.Context(), "note", typ, []byte(text))
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: %#v, %v", typ, got, err)
		}
	}
	if _, err := Parse(t.Context(), "file.jpg", "image/jpeg", nil); err == nil {
		t.Fatal("accepted unsupported format")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Parse(ctx, "note.md", "", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("parse canceled: %v", err)
	}
}

func TestParseDOCXOrderStylesAndTable(t *testing.T) {
	var buff bytes.Buffer
	z := zip.NewWriter(&buff)
	const doc = `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body>
	<w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Top</w:t></w:r></w:p>
	<w:tbl><w:tr><w:tc><w:p><w:r><w:t>A</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>B</w:t></w:r></w:p></w:tc></w:tr>
	<w:tr><w:tc><w:p><w:r><w:t>1</w:t></w:r></w:p></w:tc><w:tc><w:p><w:r><w:t>2</w:t></w:r></w:p></w:tc></w:tr></w:tbl>
	<w:p><w:pPr><w:pStyle w:val="9"/></w:pPr><w:r><w:t>Sub</w:t></w:r></w:p>
	<w:p><w:r><w:t>A &amp; B</w:t><w:tab/><w:t>C</w:t><w:br/><w:t>D</w:t></w:r></w:p>
	</w:body></w:document>`
	const styles = `<w:styles xmlns:w="urn:test"><w:style w:styleId="9"><w:name w:val="标题 9"/></w:style></w:styles>`
	for name, body := range map[string]string{"word/document.xml": doc, "word/styles.xml": styles} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := Parse(t.Context(), "report.DOCX", "application/octet-stream", buff.Bytes())
	want := []Block{{Text: "Top", Heading: 1}, {Text: "A | B\n1 | 2"}, {Text: "Sub", Heading: 9}, {Text: "A & B\tC\nD"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("blocks = %#v, %v", got, err)
	}
}

func TestParsePDFPhysicalPagesAndBlank(t *testing.T) {
	pdf := testPDF("First page", "", "Third page")
	blocks, err := Parse(t.Context(), "report", "application/pdf", pdf)
	want := []Block{{Text: "First page", Page: 1}, {Text: "Third page", Page: 3}}
	if err != nil || !reflect.DeepEqual(blocks, want) {
		t.Fatalf("blocks = %#v, %v", blocks, err)
	}
	if _, err := Parse(t.Context(), "empty.pdf", "", testPDF("", "")); err == nil {
		t.Fatal("accepted PDF with no extractable text")
	}
	if _, err := Parse(t.Context(), "broken.pdf", "", []byte("bad pdf")); err == nil {
		t.Fatal("accepted malformed PDF")
	}
}

func testPDF(pages ...string) []byte {
	var kids []string
	for i := range pages {
		kids = append(kids, fmt.Sprintf("%d 0 R", 4+i*2))
	}
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	for i, text := range pages {
		stream := fmt.Sprintf("BT /F1 12 Tf 72 700 Td (%s) Tj ET\n", text)
		objects = append(objects,
			fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R >> >> /Contents %d 0 R >>", 5+i*2),
			fmt.Sprintf("<< /Length %d >>\nstream\n%sendstream", len(stream), stream))
	}
	var out bytes.Buffer
	out.WriteString("%PDF-1.4\n")
	offsets := []int{}
	for i, obj := range objects {
		offsets = append(offsets, out.Len())
		fmt.Fprintf(&out, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	start := out.Len()
	fmt.Fprintf(&out, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, off := range offsets {
		fmt.Fprintf(&out, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, start)
	return out.Bytes()
}

func TestStructureAwareChunker(t *testing.T) {
	first := strings.Repeat("甲", 1400)
	chunks, err := (StructureAwareChunker{}).Chunk(t.Context(), "g", 22, 4, []Block{
		{Text: "Top", Heading: 1}, {Text: first, Page: 2}, {Text: strings.Repeat("乙", 210), Page: 4},
		{Text: "Detail", Heading: 2}, {Text: "sub body", Page: 5},
	})
	if err != nil || len(chunks) != 3 {
		t.Fatalf("chunks=%d err=%v", len(chunks), err)
	}
	if chunks[0].Text != first || chunks[1].Text != strings.Repeat("甲", 160)+"\n\n"+strings.Repeat("乙", 210) {
		t.Fatal("incorrect Unicode window or overlap")
	}
	for i, chunk := range chunks {
		if chunk.ChunkNo != i || chunk.DocumentID != 22 || chunk.ContentHash != checksum([]byte(chunk.Text)) {
			t.Fatalf("invalid chunk identity: %#v", chunk)
		}
	}
	if *chunks[0].PageStart != 2 || *chunks[0].PageEnd != 2 || *chunks[1].PageEnd != 4 ||
		chunks[1].SourceBlockStart != 1 || chunks[1].SourceBlockEnd != 2 ||
		!reflect.DeepEqual(chunks[2].HeadingPath, []string{"Top", "Detail"}) {
		t.Fatal("incorrect page range, block range or heading path")
	}
	natural := strings.Repeat("x", 999) + ". " + strings.Repeat("y", 700)
	chunks, err = (StructureAwareChunker{}).Chunk(t.Context(), "g", 22, 4, []Block{{Text: natural}})
	if err != nil || len(chunks) != 2 || len(chunks[0].Text) != 1000 {
		t.Fatalf("natural boundary missed: %v", err)
	}
}

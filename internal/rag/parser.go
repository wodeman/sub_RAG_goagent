package rag

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/ledongthuc/pdf"
)

const parserVersion = "go-document-v1"
const parseSchema = "go-blocks-v1"

type Block struct {
	Text    string `json:"text"`
	Heading int    `json:"heading,omitempty"`
	Page    int    `json:"page,omitempty"`
}

func Parse(ctx context.Context, name, contentType string, data []byte) ([]Block, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	media, _, _ := mime.ParseMediaType(contentType)
	switch media {
	case "application/pdf":
		return parsePDF(ctx, data)
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document":
		return parseDOCX(ctx, data)
	case "text/plain", "text/markdown", "text/x-markdown":
		return parseText(ctx, string(data))
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".pdf":
		return parsePDF(ctx, data)
	case ".docx":
		return parseDOCX(ctx, data)
	case ".txt", ".md", ".markdown":
		return parseText(ctx, string(data))
	default:
		return nil, fmt.Errorf("unsupported document type %q", media)
	}
}

func parseText(ctx context.Context, text string) ([]Block, error) {
	text = strings.TrimPrefix(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\uFEFF")
	var blocks []Block
	var paragraph []string
	flush := func() {
		if body := strings.TrimSpace(strings.Join(paragraph, "\n")); body != "" {
			blocks = append(blocks, Block{Text: body})
		}
		paragraph = paragraph[:0]
	}
	fenceSize := 0
	for line := range strings.SplitSeq(text, "\n") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		ticks := len(trimmed) - len(strings.TrimLeft(trimmed, "`"))
		if ticks >= 3 {
			if fenceSize == 0 {
				fenceSize = ticks
			} else if ticks >= fenceSize && strings.TrimSpace(trimmed[ticks:]) == "" {
				fenceSize = 0
			}
			paragraph = append(paragraph, line)
			continue
		}
		hashes := len(trimmed) - len(strings.TrimLeft(trimmed, "#"))
		if fenceSize == 0 && hashes >= 1 && hashes <= 6 && hashes < len(trimmed) &&
			(trimmed[hashes] == ' ' || trimmed[hashes] == '\t') {
			flush()
			heading := strings.TrimSpace(trimmed[hashes:])
			heading = strings.TrimSpace(closingHashes.ReplaceAllString(heading, ""))
			if heading != "" {
				blocks = append(blocks, Block{Text: heading, Heading: hashes})
			}
		} else if fenceSize == 0 && trimmed == "" {
			flush()
		} else {
			paragraph = append(paragraph, line)
		}
	}
	flush()
	return blocks, nil
}

var closingHashes = regexp.MustCompile(`[ \t]+#+$`)

var headingStyle = regexp.MustCompile(`(?i)^(?:heading|标题)[ _-]*([1-9])$`)

// The stream preserves body order. Table paragraphs are collected in their
// current cell, so they do not become separate sections.
func parseDOCX(ctx context.Context, content []byte) ([]Block, error) {
	z, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		return nil, err
	}
	styles := make(map[string]int)
	for _, f := range z.File {
		if f.Name == "word/styles.xml" {
			if err := readStyles(ctx, f, styles); err != nil {
				return nil, err
			}
		}
	}
	for _, f := range z.File {
		if f.Name == "word/document.xml" {
			return readDOCXBody(ctx, f, styles)
		}
	}
	return nil, errors.New("DOCX missing word/document.xml")
}

func styleLevel(name string) int {
	if parts := headingStyle.FindStringSubmatch(strings.TrimSpace(name)); parts != nil {
		level, _ := strconv.Atoi(parts[1])
		return level
	}
	return 0
}

func readStyles(ctx context.Context, f *zip.File, styles map[string]int) error {
	r, err := f.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	d := xml.NewDecoder(contextReader{ctx, r})
	for {
		token, err := d.Token()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "style" {
			var style struct {
				ID   string `xml:"styleId,attr"`
				Name struct {
					Value string `xml:"val,attr"`
				} `xml:"name"`
			}
			if err := d.DecodeElement(&style, &start); err != nil {
				return err
			}
			if level := styleLevel(style.Name.Value); level > 0 {
				styles[style.ID] = level
			}
		}
	}
}

func readDOCXBody(ctx context.Context, f *zip.File, styles map[string]int) ([]Block, error) {
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	d := xml.NewDecoder(contextReader{ctx, r})
	var blocks []Block
	var paragraph strings.Builder
	var rows, cells, cell []string
	var level, tableDepth int
	inParagraph := false
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		token, err := d.Token()
		if err == io.EOF {
			return blocks, nil
		}
		if err != nil {
			return nil, err
		}
		switch node := token.(type) {
		case xml.StartElement:
			switch node.Name.Local {
			case "tbl":
				tableDepth++
			case "p":
				inParagraph = true
				paragraph.Reset()
				level = 0
			case "pStyle":
				if inParagraph {
					for _, attr := range node.Attr {
						if attr.Name.Local == "val" {
							level = max(styles[attr.Value], styleLevel(attr.Value))
						}
					}
				}
			case "t":
				if inParagraph {
					var value string
					if err := d.DecodeElement(&value, &node); err != nil {
						return nil, err
					}
					paragraph.WriteString(value)
				}
			case "tab", "br", "cr":
				if inParagraph {
					if node.Name.Local == "tab" {
						paragraph.WriteByte('\t')
					} else {
						paragraph.WriteByte('\n')
					}
				}
			}
		case xml.EndElement:
			switch node.Name.Local {
			case "p":
				inParagraph = false
				if value := strings.TrimSpace(paragraph.String()); value != "" {
					if tableDepth > 0 {
						cell = append(cell, value)
					} else {
						blocks = append(blocks, Block{Text: value, Heading: level})
					}
				}
			case "tc":
				if tableDepth == 1 {
					cells = append(cells, strings.Join(cell, "\n"))
					cell = cell[:0]
				}
			case "tr":
				if tableDepth == 1 {
					rows = append(rows, strings.Join(cells, " | "))
					cells = cells[:0]
				}
			case "tbl":
				tableDepth--
				if tableDepth == 0 {
					if text := strings.TrimSpace(strings.Join(rows, "\n")); text != "" {
						blocks = append(blocks, Block{Text: text})
					}
					rows = rows[:0]
				}
			}
		}
	}
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

type pdfInput struct {
	ctx context.Context
	*bytes.Reader
}

func (r pdfInput) ReadAt(p []byte, off int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.ReadAt(p, off)
}

func parsePDF(ctx context.Context, content []byte) (blocks []Block, err error) {
	// Treat malformed streams rejected by the PDF library as parse failures.
	defer func() {
		if recover() != nil {
			blocks, err = nil, errors.New("malformed PDF")
		}
	}()
	pdfReader, err := pdf.NewReader(pdfInput{ctx, bytes.NewReader(content)}, int64(len(content)))
	if err != nil {
		return nil, err
	}
	pages := pdfReader.NumPage()
	for n := 1; n <= pages; n++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		page := pdfReader.Page(n)
		if page.V.IsNull() {
			continue
		}
		value, err := page.GetPlainText(nil)
		if err != nil {
			return nil, fmt.Errorf("PDF page %d: %w", n, err)
		}
		if value = strings.TrimSpace(value); value != "" {
			blocks = append(blocks, Block{Text: value, Page: n})
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(blocks) == 0 {
		return nil, errors.New("PDF has no extractable text")
	}
	return blocks, nil
}

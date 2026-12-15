package rag

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"unicode"
)

type Chunk struct {
	GenerationID     string   `json:"generationId"`
	DocumentID       int64    `json:"documentId"`
	VersionNo        int64    `json:"versionNo"`
	ChunkNo          int      `json:"chunkNo"`
	Text             string   `json:"text"`
	HeadingPath      []string `json:"headingPath"`
	SourceBlockStart int      `json:"sourceBlockStart"`
	SourceBlockEnd   int      `json:"sourceBlockEnd"`
	PageStart        *int     `json:"pageStart"`
	PageEnd          *int     `json:"pageEnd"`
	ContentHash      string   `json:"contentHash"`
}

type StructureAwareChunker struct{}

const (
	chunkTarget  = 1000
	chunkMax     = 1400
	chunkOverlap = 160
	chunkConfig  = "structure-aware-go-v1"
)

type blockSpan struct {
	start, end, index, page int
}

func (StructureAwareChunker) Chunk(ctx context.Context, generation string, document, version int64, blocks []Block) ([]Chunk, error) {
	chunks := []Chunk{}
	headings := []string{}
	var section []rune
	var spans []blockSpan
	flush := func() error {
		first := 0
		for start := 0; start < len(section); {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := min(len(section), start+chunkMax)
			if end < len(section) {
				for i := start + chunkTarget; i > start+chunkTarget/2; i-- {
					if strings.ContainsRune("\n.!?。！？", section[i-1]) {
						end = i
						break
					}
				}
			}
			left, right := start, end
			for left < right && unicode.IsSpace(section[left]) {
				left++
			}
			for right > left && unicode.IsSpace(section[right-1]) {
				right--
			}
			if left < right {
				for spans[first].end <= left {
					first++
				}
				body := string(section[left:right])
				c := Chunk{
					GenerationID: generation, DocumentID: document, VersionNo: version,
					ChunkNo: len(chunks), Text: body, HeadingPath: slices.Clone(headings),
					SourceBlockStart: spans[first].index, SourceBlockEnd: spans[first].index,
					ContentHash: checksum([]byte(body)),
				}
				for _, span := range spans[first:] {
					if span.start >= right {
						break
					}
					c.SourceBlockEnd = span.index
					if span.page > 0 {
						if c.PageStart == nil || span.page < *c.PageStart {
							c.PageStart = new(span.page)
						}
						if c.PageEnd == nil || span.page > *c.PageEnd {
							c.PageEnd = new(span.page)
						}
					}
				}
				chunks = append(chunks, c)
			}
			if end == len(section) {
				break
			}
			start = end - chunkOverlap
		}
		section, spans = section[:0], spans[:0]
		return nil
	}
	for index, block := range blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		body := strings.TrimSpace(block.Text)
		if body == "" {
			continue
		}
		if block.Heading > 0 {
			if err := flush(); err != nil {
				return nil, err
			}
			level := min(block.Heading, 9)
			headings = headings[:min(len(headings), level-1)]
			for len(headings) < level-1 {
				headings = append(headings, "")
			}
			headings = append(headings, body)
			continue
		}
		if len(section) > 0 {
			section = append(section, '\n', '\n')
		}
		start := len(section)
		section = append(section, []rune(body)...)
		spans = append(spans, blockSpan{start, len(section), index, block.Page})
	}
	if err := flush(); err != nil {
		return nil, err
	}
	return chunks, nil
}

func checksum(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

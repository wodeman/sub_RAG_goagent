package rag

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

var bm25Token = regexp.MustCompile(`[a-z0-9]+(?:[-/][a-z0-9]+)*`)
var bm25Stop = func() map[string]bool {
	stop := map[string]bool{}
	for _, word := range strings.Fields("a an and are as at be been being by for from has have if in into is it its of on or that the their this to was were will with without while whether why how what when where which who whose all any can could did do does during each either both than then these those they them we you your our not no nor only also show shows shown") {
		stop[word] = true
	}
	return stop
}()

func bm25Terms(text string) map[string]int {
	terms := map[string]int{}
	for _, term := range bm25Token.FindAllString(strings.ToLower(text), -1) {
		if !bm25Stop[term] {
			terms[term]++
		}
	}
	var previous rune
	runLength := 0
	for _, current := range text {
		if unicode.Is(unicode.Han, current) {
			if runLength > 0 {
				terms[string([]rune{previous, current})]++
			}
			previous = current
			runLength++
		} else {
			if runLength == 1 {
				terms[string(previous)]++
			}
			runLength = 0
		}
	}
	if runLength == 1 {
		terms[string(previous)]++
	}
	return terms
}

type posting struct{ position, count int }

type bm25Index struct {
	chunks   []candidate
	lengths  []int
	postings map[string][]posting
	average  float64
}

func newBM25Index(chunks []candidate) *bm25Index {
	idx := &bm25Index{chunks: chunks, lengths: make([]int, len(chunks)), postings: map[string][]posting{}}
	total := 0
	for i, c := range chunks {
		for term, count := range bm25Terms(c.Payload.Body) {
			idx.postings[term] = append(idx.postings[term], posting{i, count})
			idx.lengths[i] += count
		}
		total += idx.lengths[i]
	}
	if len(chunks) > 0 {
		idx.average = float64(total) / float64(len(chunks))
	}
	return idx
}

func (idx *bm25Index) search(query string, limit int) []candidate {
	if idx.average == 0 || limit <= 0 {
		return nil
	}
	frequencies := bm25Terms(query)
	terms := make([]string, 0, len(frequencies))
	for term := range frequencies {
		terms = append(terms, term)
	}
	slices.Sort(terms)
	scores := map[int]float64{}
	for _, term := range terms {
		postings := idx.postings[term]
		idf := math.Log1p((float64(len(idx.chunks)-len(postings)) + .5) / (float64(len(postings)) + .5))
		for _, p := range postings {
			tf := float64(p.count)
			norm := 1.2 * (.25 + .75*float64(idx.lengths[p.position])/idx.average)
			scores[p.position] += float64(frequencies[term]) * idf * tf * 2.2 / (tf + norm)
		}
	}
	positions := make([]int, 0, len(scores))
	for i := range scores {
		positions = append(positions, i)
	}
	slices.SortFunc(positions, func(a, b int) int {
		if score := cmp.Compare(scores[b], scores[a]); score != 0 {
			return score
		}
		return cmp.Compare(a, b)
	})
	result := make([]candidate, 0, min(limit, len(positions)))
	for _, i := range positions[:min(limit, len(positions))] {
		c := idx.chunks[i]
		c.Score = scores[i]
		result = append(result, c)
	}
	return result
}

type BM25Options struct {
	Disabled                                 bool
	MaxWorkspaces, MaxChunks, MaxSourceChars int
	RefreshInterval                          time.Duration
}

type bm25Snapshot struct {
	configID    int64
	index       *bm25Index
	hash        string
	sourceChars int
}

type bm25Slot struct {
	workspaceID int64
	snapshot    atomic.Pointer[bm25Snapshot]
	refreshing  atomic.Bool
	lastError   atomic.Pointer[string]
}

type BM25 struct {
	options BM25Options
	load    func(context.Context, int64, BM25Options, *bm25Snapshot) (*bm25Snapshot, error)
	mu      sync.Mutex
	slots   map[int64]*bm25Slot
	pending chan *bm25Slot
}

func newBM25(options BM25Options, load func(context.Context, int64, BM25Options, *bm25Snapshot) (*bm25Snapshot, error)) *BM25 {
	if options.MaxWorkspaces <= 0 {
		options.MaxWorkspaces = 8
	}
	if options.MaxChunks <= 0 {
		options.MaxChunks = 20_000
	}
	if options.MaxSourceChars <= 0 {
		options.MaxSourceChars = 4_000_000
	}
	if options.RefreshInterval <= 0 {
		options.RefreshInterval = 30 * time.Second
	}
	return &BM25{options: options, load: load, slots: map[int64]*bm25Slot{}, pending: make(chan *bm25Slot, options.MaxWorkspaces)}
}

func (b *BM25) prepare(workspaceID, configID int64) *bm25Slot {
	if b.options.Disabled {
		return nil
	}
	b.mu.Lock()
	slot := b.slots[workspaceID]
	if slot == nil && len(b.slots) < b.options.MaxWorkspaces {
		slot = &bm25Slot{workspaceID: workspaceID}
		b.slots[workspaceID] = slot
		b.schedule(slot)
	}
	b.mu.Unlock()
	if slot != nil {
		if old := slot.snapshot.Load(); old != nil && old.configID != configID && slot.lastError.Load() == nil {
			b.schedule(slot)
		}
	}
	return slot
}

func (b *BM25) schedule(slot *bm25Slot) {
	// At most one queued or running refresh per slot.
	if slot.refreshing.CompareAndSwap(false, true) {
		b.pending <- slot
	}
}

func (b *BM25) Run(ctx context.Context) {
	ticker := time.NewTicker(b.options.RefreshInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case slot := <-b.pending:
			b.refresh(ctx, slot)
		case <-ticker.C:
			b.mu.Lock()
			for _, slot := range b.slots {
				b.schedule(slot)
			}
			b.mu.Unlock()
		}
	}
}

func (b *BM25) refresh(ctx context.Context, slot *bm25Slot) {
	defer slot.refreshing.Store(false)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	next, err := b.load(ctx, slot.workspaceID, b.options, slot.snapshot.Load())
	if err != nil {
		message := err.Error()
		slot.lastError.Store(&message)
		slog.Warn("BM25 snapshot refresh failed", "workspaceId", slot.workspaceID, "error", err)
		return
	}
	slot.snapshot.Store(next)
	slot.lastError.Store(nil)
}

func (b *BM25) search(workspaceID, configID int64, query string, limit int) []candidate {
	if slot := b.prepare(workspaceID, configID); slot != nil {
		if current := slot.snapshot.Load(); current != nil && current.configID == configID && slot.lastError.Load() == nil {
			return current.index.search(query, limit)
		}
	}
	return nil
}

func (b *BM25) status(workspaceID, configID int64) map[string]any {
	status := map[string]any{
		"enabled": !b.options.Disabled, "ready": false, "servingConfigId": configID, "refreshing": false,
		"chunkCount": 0, "sourceChars": 0, "generationHash": "", "lastRefreshError": "",
		"maxSourceChars": b.options.MaxSourceChars, "maxChunks": b.options.MaxChunks,
	}
	if slot := b.prepare(workspaceID, configID); slot != nil {
		status["refreshing"] = slot.refreshing.Load()
		if current := slot.snapshot.Load(); current != nil {
			status["ready"] = current.configID == configID && slot.lastError.Load() == nil
			status["chunkCount"] = len(current.index.chunks)
			status["sourceChars"] = current.sourceChars
			status["generationHash"] = current.hash
		}
		if last := slot.lastError.Load(); last != nil {
			status["lastRefreshError"] = *last
		}
	}
	return status
}

func (s *RetrievalService) loadSnapshot(ctx context.Context, workspaceID int64, options BM25Options, old *bm25Snapshot) (*bm25Snapshot, error) {
	cfg, documents, err := s.authority.state(ctx, workspaceID, 0, documentFilter{activeOnly: true})
	if err != nil {
		return nil, err
	}
	var active []documentState
	var generations []string
	var count int64
	for _, d := range documents {
		if d.ready(cfg.ID) {
			count += d.chunkCount.Int64
			if count > int64(options.MaxChunks) {
				return nil, errors.New("BM25 snapshot exceeds chunk limit")
			}
			active = append(active, d)
			generations = append(generations, d.generation.String)
		}
	}
	slices.Sort(generations)
	hash := checksum([]byte(strings.Join(generations, "\n")))
	if old != nil && cfg.ID == old.configID && hash == old.hash {
		return old, nil
	}
	slices.SortFunc(active, func(a, b documentState) int { return cmp.Compare(a.id, b.id) })
	chunks := make([]candidate, 0, int(count))
	chars := 0
	for _, d := range active {
		artifact, err := s.readGeneration(ctx, d)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(artifact, func(a, b Chunk) int { return cmp.Compare(a.ChunkNo, b.ChunkNo) })
		for _, chunk := range artifact {
			// Java counts UTF-16 code units in the source limit and status.
			for _, r := range chunk.Text {
				chars++
				if r > 0xffff {
					chars++
				}
			}
			if chars > options.MaxSourceChars {
				return nil, errors.New("BM25 snapshot exceeds source character limit")
			}
			chunks = append(chunks, d.candidate(chunk))
		}
	}
	return &bm25Snapshot{configID: cfg.ID, index: newBM25Index(chunks), hash: hash, sourceChars: chars}, nil
}

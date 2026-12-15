package rag

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestBM25ScoresPostings(t *testing.T) {
	d := testState(20, 4)
	index := newBM25Index([]candidate{
		testCandidate(d, 0, "The npm/cache disk disk", 0),
		testCandidate(d, 1, "npm/cache log", 0),
		testCandidate(d, 2, "The empty catalog", 0),
		testCandidate(d, 3, "The npm/cache disk disk", 0),
	})
	got := index.search("THE npm/cache disk disk", 3)
	if len(got) != 3 || got[0].Payload.ChunkNo != 0 || got[1].Payload.ChunkNo != 3 || got[2].Payload.ChunkNo != 1 ||
		got[0].Score != got[1].Score || got[1].Score <= got[2].Score || len(index.search("the", 3)) != 0 {
		t.Fatalf("unexpected BM25 result: %+v", got)
	}
}

func TestBM25RefreshAtomicallyPublishesAndRetainsOldSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := testState(20, 1)
		snap := func(config int64, name string) *bm25Snapshot {
			return &bm25Snapshot{configID: config, hash: name, index: newBM25Index([]candidate{testCandidate(d, 0, name, 0)})}
		}
		started := make(chan struct{}, 3)
		release := make(chan struct{})
		var attempts atomic.Int32
		b := newBM25(BM25Options{MaxWorkspaces: 1, RefreshInterval: time.Minute}, func(ctx context.Context, _ int64, _ BM25Options, old *bm25Snapshot) (*bm25Snapshot, error) {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			switch attempts.Add(1) {
			case 1:
				return snap(12, "old"), nil
			case 2:
				return nil, errors.New("artifact changed")
			default:
				return snap(13, "new"), nil
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go b.Run(ctx)
		if got := b.search(10, 12, "old", 1); len(got) != 0 {
			t.Fatal("cold snapshot returned a candidate")
		}
		<-started
		if got := b.status(11, 12); got["ready"] != false || got["refreshing"] != false {
			t.Fatalf("slot limit ignored: %v", got)
		}
		release <- struct{}{}
		synctest.Wait()
		if got := b.search(10, 12, "old", 1); len(got) != 1 {
			t.Fatalf("old snapshot unavailable: %v", got)
		}

		slot := b.prepare(10, 12)
		b.schedule(slot)
		<-started
		if got := b.search(10, 12, "old", 1); len(got) != 1 {
			t.Fatal("refresh hid the published snapshot")
		}
		release <- struct{}{}
		synctest.Wait()
		status := b.status(10, 12)
		if status["ready"] != false || status["generationHash"] != "old" || status["lastRefreshError"] != "artifact changed" {
			t.Fatalf("unexpected failed refresh status %v", status)
		}
		if got := b.search(10, 12, "old", 1); len(got) != 0 {
			t.Fatal("failed refresh should trigger Dense fallback")
		}
		if got := b.search(10, 13, "old", 1); len(got) != 0 {
			t.Fatal("snapshot for old vector space was used")
		}

		b.schedule(slot)
		<-started
		release <- struct{}{}
		synctest.Wait()
		status = b.status(10, 13)
		if got := b.search(10, 13, "new", 1); len(got) != 1 || status["generationHash"] != "new" || status["lastRefreshError"] != "" {
			t.Fatalf("new snapshot not published: %v, %v", got, status)
		}
	})
}

func TestBM25SnapshotLimitsAndGenerationHash(t *testing.T) {
	s := evaluationFixture(t)
	expected := checksum([]byte("gen-20\ngen-21"))
	cases := []struct {
		options   BM25Options
		wantError string
	}{
		{BM25Options{MaxChunks: 3, MaxSourceChars: 100}, "chunk limit"},
		{BM25Options{MaxChunks: 4, MaxSourceChars: 1}, "source character limit"},
		{BM25Options{MaxChunks: 4, MaxSourceChars: 100}, ""},
	}
	for _, tc := range cases {
		snapshot, err := s.loadSnapshot(t.Context(), 10, tc.options, nil)
		if tc.wantError != "" {
			if err == nil || !strings.Contains(err.Error(), tc.wantError) || snapshot != nil {
				t.Fatalf("unexpected snapshot/limit %v %v", snapshot, err)
			}
		} else if err != nil || snapshot.hash != expected || len(snapshot.index.chunks) != 4 {
			t.Fatalf("unexpected snapshot %v %v", snapshot, err)
		}
	}
}

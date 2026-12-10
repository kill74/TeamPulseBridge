package failstore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestFileStoreSaveAndGetByID(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "failed-events.jsonl")
	store, err := NewFileStore(storePath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}

	saved, err := store.Save(context.Background(), SaveInput{
		EventID: "evt_123",
		Source:  "github",
		Reason:  "ERR_PUBLISH_FAILED",
		Headers: map[string]string{"X-Request-Id": "req1"},
		Body:    []byte(`{"action":"opened"}`),
	})
	if err != nil {
		t.Fatalf("save failed event: %v", err)
	}
	if saved.EventID != "evt_123" {
		t.Fatalf("unexpected event id: %s", saved.EventID)
	}
	if saved.PayloadHash == "" {
		t.Fatal("payload hash should be set")
	}

	found, err := store.GetByID(context.Background(), "evt_123")
	if err != nil {
		t.Fatalf("get failed event: %v", err)
	}
	if found.Source != "github" {
		t.Fatalf("unexpected source: %s", found.Source)
	}
	if !json.Valid(found.Body) {
		t.Fatal("body should be valid json")
	}
}

func TestFileStoreGetByIDNotFound(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "failed-events.jsonl")
	store, err := NewFileStore(storePath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	_, err = store.GetByID(context.Background(), "missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestFileStoreGetByIDHonorsContextCancellation(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "failed-events.jsonl")
	store, err := NewFileStore(storePath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := store.Save(context.Background(), SaveInput{
			EventID: "evt_" + strconv.Itoa(i),
			Source:  "github",
			Reason:  "ERR_PUBLISH_FAILED",
			Body:    []byte(`{"id":` + strconv.Itoa(i) + `}`),
		}); err != nil {
			t.Fatalf("save %d failed: %v", i, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = store.GetByID(ctx, "evt_4")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestFileStoreListRecent(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "failed-events.jsonl")
	store, err := NewFileStore(storePath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}

	for i := 1; i <= 5; i++ {
		_, err := store.Save(context.Background(), SaveInput{
			EventID: "evt_" + strconv.Itoa(i),
			Source:  "github",
			Reason:  "ERR_PUBLISH_FAILED",
			Body:    []byte(`{"id":` + strconv.Itoa(i) + `}`),
		})
		if err != nil {
			t.Fatalf("save %d failed: %v", i, err)
		}
	}

	recent, err := store.ListRecent(context.Background(), 3)
	if err != nil {
		t.Fatalf("list recent failed: %v", err)
	}
	if len(recent) != 3 {
		t.Fatalf("expected 3 events, got %d", len(recent))
	}
	if recent[0].EventID != "evt_5" || recent[1].EventID != "evt_4" || recent[2].EventID != "evt_3" {
		t.Fatalf("unexpected event order: %+v", []string{recent[0].EventID, recent[1].EventID, recent[2].EventID})
	}
}

func TestFileStoreListRecentMissingFileReturnsEmpty(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "missing.jsonl")
	store, err := NewFileStore(storePath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}

	recent, err := store.ListRecent(context.Background(), 10)
	if err != nil {
		t.Fatalf("list recent failed: %v", err)
	}
	if len(recent) != 0 {
		t.Fatalf("expected empty recent list, got %d", len(recent))
	}
}

func TestFileStoreSavePreservesRetryCountOnResave(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "failed-events.jsonl")
	store, err := NewFileStore(storePath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	ctx := context.Background()
	in := SaveInput{EventID: "evt_retry", Source: "github", Reason: "ERR_PUBLISH_FAILED", Body: []byte(`{"action":"opened"}`)}

	first, err := store.Save(ctx, in)
	if err != nil {
		t.Fatalf("first save: %v", err)
	}
	if first.RetryCount != 0 {
		t.Fatalf("expected retry_count 0 on first save, got %d", first.RetryCount)
	}
	if err := store.UpdateRetryCount(ctx, "evt_retry", 2); err != nil {
		t.Fatalf("update retry count: %v", err)
	}

	// DLQ re-save of the same event must increment (Postgres ON CONFLICT
	// semantics), not reset the budget to 0.
	second, err := store.Save(ctx, in)
	if err != nil {
		t.Fatalf("second save: %v", err)
	}
	if second.RetryCount != 3 {
		t.Fatalf("expected retry_count 3 after re-save, got %d", second.RetryCount)
	}
	recent, err := store.ListRecent(ctx, 10)
	if err != nil {
		t.Fatalf("list recent: %v", err)
	}
	if len(recent) != 1 || recent[0].RetryCount != 3 {
		t.Fatalf("expected effective retry_count 3, got %+v", recent)
	}
}

func TestFileStoreUpdateRetryCountRefreshesFailedAt(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "failed-events.jsonl")
	store, err := NewFileStore(storePath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	ctx := context.Background()
	saved, err := store.Save(ctx, SaveInput{EventID: "evt_ts", Source: "github", Reason: "ERR_PUBLISH_FAILED", Body: []byte(`{}`)})
	if err != nil {
		t.Fatalf("save: %v", err)
	}

	time.Sleep(5 * time.Millisecond)
	if err := store.UpdateRetryCount(ctx, "evt_ts", 1); err != nil {
		t.Fatalf("update retry count: %v", err)
	}
	found, err := store.GetByID(ctx, "evt_ts")
	if err != nil {
		t.Fatalf("get by id: %v", err)
	}
	if found.RetryCount != 1 {
		t.Fatalf("expected retry_count 1, got %d", found.RetryCount)
	}
	if !found.FailedAt.After(saved.FailedAt) {
		t.Fatalf("expected FailedAt refreshed by UpdateRetryCount: before=%v after=%v", saved.FailedAt, found.FailedAt)
	}
}

func TestFileStoreRewriteTightensPermissions(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "failed-events.jsonl")
	store, err := NewFileStore(storePath)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	ctx := context.Background()
	if _, err := store.Save(ctx, SaveInput{EventID: "evt_perm", Source: "github", Reason: "ERR_PUBLISH_FAILED", Body: []byte(`{}`)}); err != nil {
		t.Fatalf("save: %v", err)
	}

	// Pre-existing loose tmp file (e.g. left by an older binary) must be
	// tightened to 0600 by the rewrite, not renamed into place as-is.
	tmpPath := storePath + ".tmp"
	if err := os.WriteFile(tmpPath, []byte("stale"), 0o644); err != nil {
		t.Fatalf("seed tmp: %v", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		t.Fatalf("chmod tmp: %v", err)
	}

	if err := store.UpdateRetryCount(ctx, "evt_perm", 1); err != nil {
		t.Fatalf("update retry count (rewrite): %v", err)
	}
	info, err := os.Stat(storePath)
	if err != nil {
		t.Fatalf("stat store: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected store perm 0600 after rewrite, got %04o", perm)
	}
}

package failstore

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var ErrNotFound = errors.New("failed event not found")

type FailedEvent struct {
	EventID     string            `json:"event_id"`
	Source      string            `json:"source"`
	Reason      string            `json:"reason"`
	PayloadHash string            `json:"payload_hash"`
	FailedAt    time.Time         `json:"failed_at"`
	RetryCount  int               `json:"retry_count"`
	Headers     map[string]string `json:"headers"`
	Body        json.RawMessage   `json:"body"`
}

type SaveInput struct {
	EventID string
	Source  string
	Reason  string
	Headers map[string]string
	Body    []byte
}

type Store interface {
	Save(ctx context.Context, in SaveInput) (FailedEvent, error)
	GetByID(ctx context.Context, eventID string) (FailedEvent, error)
	ListRecent(ctx context.Context, limit int) ([]FailedEvent, error)
	Delete(ctx context.Context, eventID string) error
	UpdateRetryCount(ctx context.Context, eventID string, retryCount int) error
}

type FileStore struct {
	path string
	mu   sync.RWMutex
	// retryCounts indexes eventID -> last RetryCount so Save can preserve
	// the retry budget on re-saves in O(1) instead of scanning the whole
	// file per save. Built once at construction; maintained under mu by
	// Save/Delete/UpdateRetryCount. Assumes a single writer process.
	retryCounts map[string]int
}

func NewFileStore(path string) (*FileStore, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("failed event store path must not be empty")
	}
	// MkdirAll once at construction, not on every Save (hot path).
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create failed event store dir: %w", err)
	}
	s := &FileStore{path: path, retryCounts: make(map[string]int)}
	if err := s.buildRetryIndexLocked(); err != nil {
		return nil, err
	}
	return s, nil
}

// buildRetryIndexLocked scans the existing file once (last occurrence
// wins, matching ListRecent dedup) to seed retryCounts. Called only at
// construction, before the store is published.
func (s *FileStore) buildRetryIndexLocked() error {
	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open failed event store index scan: %w", err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var event FailedEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		if event.EventID != "" {
			s.retryCounts[event.EventID] = event.RetryCount
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan failed event store index: %w", err)
	}
	return nil
}

func (s *FileStore) ensureRetryIndexLocked() {
	if s.retryCounts == nil {
		s.retryCounts = make(map[string]int)
	}
}

func (s *FileStore) Save(_ context.Context, in SaveInput) (FailedEvent, error) {
	if strings.TrimSpace(in.Source) == "" {
		return FailedEvent{}, errors.New("source must not be empty")
	}
	if strings.TrimSpace(in.Reason) == "" {
		return FailedEvent{}, errors.New("reason must not be empty")
	}
	if len(in.Body) == 0 {
		return FailedEvent{}, errors.New("body must not be empty")
	}
	if !json.Valid(in.Body) {
		return FailedEvent{}, errors.New("body must be valid JSON")
	}

	eventID := strings.TrimSpace(in.EventID)
	if eventID == "" {
		id, err := newEventID()
		if err != nil {
			return FailedEvent{}, err
		}
		eventID = id
	}

	record := FailedEvent{
		EventID:     eventID,
		Source:      in.Source,
		Reason:      in.Reason,
		PayloadHash: hashBody(in.Body),
		FailedAt:    time.Now().UTC(),
		Headers:     cloneHeaders(in.Headers),
		Body:        append([]byte(nil), in.Body...),
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	// Preserve the retry budget on DLQ re-saves of the same event, mirroring
	// the Postgres ON CONFLICT path (retry_count + 1) instead of appending a
	// fresh record with RetryCount 0 that resets the scheduler's backoff
	// budget. O(1) via the in-memory retry index (last occurrence wins).
	s.ensureRetryIndexLocked()
	if existingCount, ok := s.retryCounts[eventID]; ok {
		record.RetryCount = existingCount + 1
	}

	line, err := json.Marshal(record)
	if err != nil {
		return FailedEvent{}, fmt.Errorf("marshal failed event: %w", err)
	}

	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return FailedEvent{}, fmt.Errorf("open failed event store: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	if _, err := f.Write(append(line, '\n')); err != nil {
		return FailedEvent{}, fmt.Errorf("write failed event: %w", err)
	}
	if err := f.Sync(); err != nil {
		return FailedEvent{}, fmt.Errorf("sync failed event store: %w", err)
	}
	s.retryCounts[eventID] = record.RetryCount

	return record, nil
}

func (s *FileStore) GetByID(ctx context.Context, eventID string) (FailedEvent, error) {
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return FailedEvent{}, errors.New("event id must not be empty")
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return FailedEvent{}, ErrNotFound
	}
	if err != nil {
		return FailedEvent{}, fmt.Errorf("open failed event store: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return FailedEvent{}, fmt.Errorf("get failed event by id: %w", ctx.Err())
		default:
		}

		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var event FailedEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		if event.EventID == eventID {
			return event, nil
		}
	}
	if err := scanner.Err(); err != nil {
		return FailedEvent{}, fmt.Errorf("scan failed event store: %w", err)
	}
	return FailedEvent{}, ErrNotFound
}

func (s *FileStore) ListRecent(ctx context.Context, limit int) ([]FailedEvent, error) {
	if limit <= 0 {
		return nil, errors.New("limit must be > 0")
	}
	if limit > 1000 {
		limit = 1000
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return []FailedEvent{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open failed event store: %w", err)
	}
	defer func() {
		_ = f.Close()
	}()

	events := make([]FailedEvent, 0, limit)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("list recent failed events: %w", ctx.Err())
		default:
		}

		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}

		var event FailedEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}

		if len(events) < limit {
			events = append(events, event)
			continue
		}
		copy(events, events[1:])
		events[len(events)-1] = event
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan failed event store: %w", err)
	}

	events = deduplicateEvents(events)

	for i, j := 0, len(events)-1; i < j; i, j = i+1, j-1 {
		events[i], events[j] = events[j], events[i]
	}
	return events, nil
}

func (s *FileStore) Delete(_ context.Context, eventID string) error {
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return errors.New("event id must not be empty")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	events, err := s.readAllLocked()
	if err != nil {
		return err
	}

	filtered := events[:0]
	for _, e := range events {
		if e.EventID != eventID {
			filtered = append(filtered, e)
		}
	}

	if len(filtered) == len(events) {
		return ErrNotFound
	}

	if err := s.rewriteFileLocked(filtered); err != nil {
		return err
	}
	s.ensureRetryIndexLocked()
	delete(s.retryCounts, eventID)
	return nil
}

func (s *FileStore) UpdateRetryCount(_ context.Context, eventID string, retryCount int) error {
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		return errors.New("event id must not be empty")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	events, err := s.readAllLocked()
	if err != nil {
		return err
	}

	found := false
	now := time.Now().UTC()
	for i := range events {
		if events[i].EventID == eventID {
			events[i].RetryCount = retryCount
			// Refresh the attempt timestamp so the scheduler's backoff
			// measures elapsed time since this attempt, not since the
			// event first failed (Postgres sets failed_at = NOW() too).
			// Update every occurrence: append-only re-saves can leave
			// duplicates and readers disagree on first- vs last-wins.
			events[i].FailedAt = now
			found = true
		}
	}

	if !found {
		return ErrNotFound
	}

	if err := s.rewriteFileLocked(events); err != nil {
		return err
	}
	s.ensureRetryIndexLocked()
	s.retryCounts[eventID] = retryCount
	return nil
}

// readAllLocked reads all events from the file. Must be called while holding s.mu.
func (s *FileStore) readAllLocked() ([]FailedEvent, error) {
	f, err := os.Open(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open failed event store: %w", err)
	}
	defer func() { _ = f.Close() }()

	var events []FailedEvent
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var event FailedEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			continue
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan failed event store: %w", err)
	}
	return events, nil
}

// rewriteFileLocked atomically rewrites the file with the given events. Must be called while holding s.mu.
func (s *FileStore) rewriteFileLocked(events []FailedEvent) error {
	tmpPath := s.path + ".tmp"
	// 0600 from creation: os.Create would use 0666&^umask (world-readable),
	// leaking failed-event bodies (webhook payloads) to other local users.
	// Chmod also tightens a pre-existing loose tmp file, since OpenFile's
	// perm only applies when the file is first created.
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("chmod temp file: %w", err)
	}

	enc := json.NewEncoder(f)
	for _, event := range events {
		if err := enc.Encode(event); err != nil {
			_ = f.Close()
			_ = os.Remove(tmpPath)
			return fmt.Errorf("encode event: %w", err)
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	// Fsync the parent directory so the rename itself survives a crash;
	// syncing only the file's contents does not guarantee the new name.
	return syncParentDir(s.path)
}

// syncParentDir fsyncs the directory containing path.
func syncParentDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("open parent dir: %w", err)
	}
	defer func() { _ = dir.Close() }()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync parent dir: %w", err)
	}
	return nil
}

func deduplicateEvents(events []FailedEvent) []FailedEvent {
	seen := make(map[string]int, len(events))
	result := make([]FailedEvent, 0, len(events))
	for _, e := range events {
		idx, ok := seen[e.EventID]
		if ok {
			result[idx] = e
		} else {
			seen[e.EventID] = len(result)
			result = append(result, e)
		}
	}
	return result
}

func hashBody(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func cloneHeaders(in map[string]string) map[string]string {
	if len(in) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func newEventID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate event id: %w", err)
	}
	return "fev_" + hex.EncodeToString(b), nil
}

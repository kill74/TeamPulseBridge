package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"teampulsebridge/services/ingestion-gateway/internal/apperr"

	"teampulsebridge/services/ingestion-gateway/internal/config"
	"teampulsebridge/services/ingestion-gateway/internal/failstore"
	"teampulsebridge/services/ingestion-gateway/internal/queue"
	"teampulsebridge/services/ingestion-gateway/internal/replay"
)

func main() {
	os.Exit(runReplay())
}

func runReplay() int {
	var (
		filePath       string
		eventID        string
		sourceOverride string
		dryRun         bool
		timeout        time.Duration
		headerFlags    kvFlags
	)

	flag.StringVar(&filePath, "file", "", "Path to replay input JSON file")
	flag.StringVar(&eventID, "event-id", "", "Failed-event ID to replay from failed event store")
	flag.StringVar(&sourceOverride, "source", "", "Source override (required for raw payload replay)")
	flag.BoolVar(&dryRun, "dry-run", false, "Validate input and print summary without publishing")
	flag.DurationVar(&timeout, "timeout", 10*time.Second, "Publish timeout")
	flag.Var(&headerFlags, "header", "Header override in the form Key=Value (repeatable)")
	flag.Parse()

	filePath = strings.TrimSpace(filePath)
	eventID = strings.TrimSpace(eventID)
	if (filePath == "" && eventID == "") || (filePath != "" && eventID != "") {
		exitf("provide exactly one input source: -file or -event-id")
		return 1
	}
	if timeout <= 0 {
		exitf("timeout must be > 0")
		return 1
	}

	cfg := config.LoadFromEnv()
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var (
		event replay.Event
		err   error
	)
	switch {
	case filePath != "":
		event, err = loadEventFromFile(filePath, sourceOverride, map[string]string(headerFlags))
	case eventID != "":
		event, err = loadEventFromStore(cfg, eventID, map[string]string(headerFlags))
	}
	if err != nil {
		exitWithAppError(err)
		return 1
	}

	if dryRun {
		fmt.Printf("dry-run ok: source=%s bytes=%d headers=%d\n", event.Source, len(event.Body), len(event.Headers))
		return 0
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	pub, err := buildPublisher(ctx, cfg, logger)
	if err != nil {
		exitWithAppError(apperr.New("cmd.replay.buildPublisher", apperr.CodeReplayConfigInvalid, "build publisher failed", err))
		return 1
	}
	defer func() {
		_ = pub.Close()
	}()

	if err := pub.Publish(ctx, event.Source, event.Body, event.Headers); err != nil {
		exitWithAppError(apperr.New("cmd.replay.publish", apperr.CodeReplayPublishFailed, "publish replay event failed", err))
		return 1
	}

	logger.Info("replay published",
		"source", event.Source,
		"bytes", len(event.Body),
		"headers", len(event.Headers),
		"backend", cfg.QueueBackend,
	)
	return 0
}

// maxReplayFileBytes caps replay input files (16 MiB); webhook bodies are
// capped at 1 MiB upstream, so anything larger is operator error/abuse.
const maxReplayFileBytes = 16 << 20

func loadEventFromFile(path, sourceOverride string, headerOverrides map[string]string) (replay.Event, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return replay.Event{}, apperr.New("cmd.replay.loadFile", apperr.CodeReplayReadFailed, "invalid replay file path", err)
	}
	resolvedPath, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return replay.Event{}, apperr.New("cmd.replay.loadFile", apperr.CodeReplayReadFailed, "cannot resolve symlinks in path", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return replay.Event{}, apperr.New("cmd.replay.loadFile", apperr.CodeReplayReadFailed, "cannot determine working directory", err)
	}
	// Resolve cwd through symlinks too (e.g. /tmp -> /private/tmp on macOS,
	// or a symlinked project dir): comparing a fully-resolved file path
	// against an unresolved cwd both rejects valid in-tree files and, via
	// prefix matching, can accept sibling trees.
	resolvedCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return replay.Event{}, apperr.New("cmd.replay.loadFile", apperr.CodeReplayReadFailed, "cannot resolve working directory symlinks", err)
	}
	// Containment via Rel, not string prefix: HasPrefix(path, cwd) accepts
	// sibling directories such as "<cwd>-evil/file". Rel escapes the tree
	// exactly when it is ".." or starts with "../".
	rel, err := filepath.Rel(resolvedCwd, resolvedPath)
	if err != nil {
		return replay.Event{}, apperr.New("cmd.replay.loadFile", apperr.CodeReplayReadFailed,
			"file path must be within current directory",
			fmt.Errorf("cannot relate path %q to %q: %w", resolvedPath, resolvedCwd, err))
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return replay.Event{}, apperr.New("cmd.replay.loadFile", apperr.CodeReplayReadFailed,
			"file path must be within current directory",
			fmt.Errorf("path %q not under %q", resolvedPath, resolvedCwd))
	}
	raw, err := readReplayFile(resolvedPath)
	if err != nil {
		return replay.Event{}, apperr.New("cmd.replay.loadFile", apperr.CodeReplayReadFailed, "read replay file failed", err)
	}
	event, err := replay.ParseInput(raw, sourceOverride, headerOverrides)
	if err != nil {
		return replay.Event{}, apperr.New("cmd.replay.loadFile", apperr.CodeReplayInputInvalid, "invalid replay input", err)
	}
	return event, nil
}

// readReplayFile reads path capped at maxReplayFileBytes: the Stat check
// rejects oversized files cheaply, and LimitReader(+1) bounds the read if
// the file grows (or lies about its size) between Stat and Read.
func readReplayFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxReplayFileBytes {
		return nil, fmt.Errorf("replay file %q is %d bytes, exceeds %d byte limit", path, info.Size(), maxReplayFileBytes)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("replay file %q is not a regular file", path)
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxReplayFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxReplayFileBytes {
		return nil, fmt.Errorf("replay file %q exceeds %d byte limit", path, maxReplayFileBytes)
	}
	return raw, nil
}

func loadEventFromStore(cfg config.Config, eventID string, headerOverrides map[string]string) (replay.Event, error) {
	var store failstore.Store
	if strings.TrimSpace(cfg.DatabaseURL) != "" {
		pool, err := pgxpool.New(context.Background(), cfg.DatabaseURL)
		if err != nil {
			return replay.Event{}, apperr.New("cmd.replay.loadStore", apperr.CodeReplayConfigInvalid, "connect to database failed", err)
		}
		defer pool.Close()
		ps, err := failstore.NewPostgresStore(pool)
		if err != nil {
			return replay.Event{}, apperr.New("cmd.replay.loadStore", apperr.CodeReplayConfigInvalid, "create postgres store failed", err)
		}
		store = ps
	} else {
		path := strings.TrimSpace(cfg.FailedStorePath)
		if path == "" {
			path = "data/failed-events.jsonl"
		}
		fs, err := failstore.NewFileStore(path)
		if err != nil {
			return replay.Event{}, apperr.New("cmd.replay.loadStore", apperr.CodeReplayConfigInvalid, "invalid failed event store configuration", err)
		}
		store = fs
	}

	record, err := store.GetByID(context.Background(), eventID)
	if errors.Is(err, failstore.ErrNotFound) {
		return replay.Event{}, apperr.New("cmd.replay.loadStore", apperr.CodeReplayEventNotFound, "failed event not found", err)
	}
	if err != nil {
		return replay.Event{}, apperr.New("cmd.replay.loadStore", apperr.CodeReplayReadFailed, "read failed event failed", err)
	}

	event := replay.Event{
		Source:  record.Source,
		Headers: record.Headers,
		Body:    append([]byte(nil), record.Body...),
	}
	if event.Headers == nil {
		event.Headers = make(map[string]string)
	}
	for k, v := range headerOverrides {
		event.Headers[k] = v
	}
	return event, nil
}

func buildPublisher(ctx context.Context, cfg config.Config, logger *slog.Logger) (queue.Publisher, error) {
	switch cfg.QueueBackend {
	case "", "log":
		return queue.NewLogPublisher(logger), nil
	case "pubsub":
		if strings.TrimSpace(cfg.PubSubProjectID) == "" || strings.TrimSpace(cfg.PubSubTopicID) == "" {
			return nil, fmt.Errorf("pubsub replay requires PUBSUB_PROJECT_ID and PUBSUB_TOPIC_ID")
		}
		return queue.NewPubSubPublisher(ctx, cfg.PubSubProjectID, cfg.PubSubTopicID, logger)
	default:
		return nil, fmt.Errorf("unsupported queue backend %q", cfg.QueueBackend)
	}
}

type kvFlags map[string]string

func (f *kvFlags) String() string {
	if f == nil || len(*f) == 0 {
		return ""
	}
	return fmt.Sprintf("%v", map[string]string(*f))
}

func (f *kvFlags) Set(value string) error {
	if *f == nil {
		*f = make(map[string]string)
	}
	parts := strings.SplitN(value, "=", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid header %q: expected Key=Value", value)
	}
	key := strings.TrimSpace(parts[0])
	if key == "" {
		return fmt.Errorf("invalid header %q: key must not be empty", value)
	}
	(*f)[key] = parts[1]
	return nil
}

func exitf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "replay: "+format+"\n", args...)
}

func exitWithAppError(err error) {
	code := apperr.CodeOf(err)
	if code == "" {
		exitf("%v", err)
		return
	}
	fmt.Fprintf(os.Stderr, "replay: [%s] %v\n", code, err)
}

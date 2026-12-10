package dedup

import (
	"sync"
	"time"
)

const memoryShards = 32

// memoryShard is one stripe of the sharded dedup map. Striping spreads the
// global lock that previously blocked all webhooks on every Seen().
type memoryShard struct {
	mu   sync.RWMutex
	seen map[string]time.Time
}

type Memory struct {
	enabled  bool
	ttl      time.Duration
	shards   [memoryShards]*memoryShard
	stop     chan struct{}
	stopOnce sync.Once
}

func NewMemory(enabled bool, ttl time.Duration) *Memory {
	return NewMemoryWithCap(enabled, ttl, 0)
}

// NewMemoryWithCap keeps its historical signature for callers, but the
// maxEntries argument is intentionally ignored: the previous behaviour
// evicted arbitrary (unexpired) entries once a shard overflowed, which
// silently let duplicates through. Entries now live until their TTL.
func NewMemoryWithCap(enabled bool, ttl time.Duration, _ int) *Memory {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	m := &Memory{
		enabled: enabled,
		ttl:     ttl,
		stop:    make(chan struct{}),
	}
	for i := range m.shards {
		m.shards[i] = &memoryShard{seen: make(map[string]time.Time)}
	}
	go m.periodicCleanup()
	return m
}

func (m *Memory) periodicCleanup() {
	ticker := time.NewTicker(m.ttl / 2)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			m.cleanupExpired()
		case <-m.stop:
			return
		}
	}
}

func (m *Memory) shardFor(key string) *memoryShard {
	// Inline FNV-1a 32: hash/fnv heap-allocates and Write([]byte(key)) copies.
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= prime32
	}
	return m.shards[h%memoryShards]
}

func (m *Memory) cleanupExpired() {
	now := time.Now().UTC()
	// Delete ONLY expired entries. The previous opportunistic cap dropped
	// arbitrary unexpired entries once a shard exceeded a size threshold
	// (map iteration order = random victims), so a flood of distinct keys
	// could evict a live key and let its duplicate through within the TTL.
	// Memory is instead bounded by the TTL window: entries cannot outlive
	// ttl, and periodicCleanup sweeps every ttl/2.
	for _, sh := range m.shards {
		sh.mu.Lock()
		for k, ts := range sh.seen {
			if !ts.After(now) {
				delete(sh.seen, k)
			}
		}
		sh.mu.Unlock()
	}
}

func (m *Memory) Stop() {
	m.stopOnce.Do(func() {
		close(m.stop)
	})
}

func (m *Memory) Forget(key string) {
	if !m.enabled || key == "" {
		return
	}
	sh := m.shardFor(key)
	sh.mu.Lock()
	delete(sh.seen, key)
	sh.mu.Unlock()
}

// Seen returns true if key has already been observed within the dedup window.
func (m *Memory) Seen(key string) bool {
	return m.SeenWithContext(key)
}

// SeenWithContext is the fast path: RWMutex read first, write only on insert.
func (m *Memory) SeenWithContext(key string) bool {
	if !m.enabled || key == "" {
		return false
	}
	now := time.Now().UTC()
	sh := m.shardFor(key)
	sh.mu.RLock()
	expiry, ok := sh.seen[key]
	if ok && expiry.After(now) {
		sh.mu.RUnlock()
		return true
	}
	sh.mu.RUnlock()

	sh.mu.Lock()
	// Re-check under write lock (lost race).
	if expiry, ok := sh.seen[key]; ok && expiry.After(time.Now().UTC()) {
		sh.mu.Unlock()
		return true
	}
	sh.seen[key] = now.Add(m.ttl)
	sh.mu.Unlock()
	return false
}

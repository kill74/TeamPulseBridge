package dedup

import (
	"fmt"
	"testing"
	"time"
)

func TestMemorySeen_DeduplicatesWithinTTL(t *testing.T) {
	d := NewMemory(true, time.Minute)
	if d.Seen("github:abc") {
		t.Fatal("first event should not be marked duplicate")
	}
	if !d.Seen("github:abc") {
		t.Fatal("second event should be marked duplicate")
	}
}

func TestMemoryForget_AllowsRetryAfterFailedPublish(t *testing.T) {
	d := NewMemory(true, time.Minute)
	if d.Seen("github:abc") {
		t.Fatal("first event should not be marked duplicate")
	}
	d.Forget("github:abc")
	if d.Seen("github:abc") {
		t.Fatal("forgotten event should be accepted again")
	}
}

func TestMemorySeen_Disabled(t *testing.T) {
	d := NewMemory(false, time.Minute)
	if d.Seen("github:abc") {
		t.Fatal("disabled dedup should never mark duplicates")
	}
	if d.Seen("github:abc") {
		t.Fatal("disabled dedup should never mark duplicates")
	}
}

func TestMemorySeen_CleansUpExpiredEntries(t *testing.T) {
	ttl := 50 * time.Millisecond
	d := NewMemory(true, ttl)

	if d.Seen("test:1") {
		t.Fatal("first event should not be marked duplicate")
	}

	time.Sleep(ttl * 2)

	if d.Seen("test:1") {
		t.Fatal("expired entry should not be marked duplicate after TTL")
	}

	d.Stop()
}

func TestMemoryCleanupDoesNotEvictUnexpiredEntriesOverCap(t *testing.T) {
	// Tiny cap: the old cleanup dropped arbitrary unexpired entries once a
	// shard overflowed its share, letting duplicates through.
	d := NewMemoryWithCap(true, time.Minute, 32)
	defer d.Stop()

	const n = 200
	keys := make([]string, 0, n)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("github:event-%d", i)
		keys = append(keys, key)
		if d.Seen(key) {
			t.Fatalf("first Seen(%q) should not be duplicate", key)
		}
	}

	d.cleanupExpired()

	for _, key := range keys {
		if !d.Seen(key) {
			t.Fatalf("unexpired key %q was evicted by cleanup; duplicate would slip through", key)
		}
	}
}

func TestMemoryCleanupStillDeletesExpiredEntries(t *testing.T) {
	d := NewMemory(true, 20*time.Millisecond)
	defer d.Stop()

	if d.Seen("github:old") {
		t.Fatal("first event should not be marked duplicate")
	}
	time.Sleep(40 * time.Millisecond)
	d.cleanupExpired()

	// After expiry+cleanup the shard must not retain the key, and Seen
	// treats it as fresh again.
	sh := d.shardFor("github:old")
	sh.mu.RLock()
	_, retained := sh.seen["github:old"]
	sh.mu.RUnlock()
	if retained {
		t.Fatal("expired entry retained after cleanupExpired")
	}
	if d.Seen("github:old") {
		t.Fatal("expired entry should not be marked duplicate after TTL")
	}
}

func TestMemoryStop_DoesNotPanic(t *testing.T) {
	d := NewMemory(true, time.Minute)
	d.Stop()

	if d.Seen("test:1") {
		t.Fatal("should not panic after stop")
	}
}

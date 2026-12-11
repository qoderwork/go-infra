package cache

import (
	"sync"
	"testing"
	"time"

	"github.com/qoderwork/go-infra/assert"
)

func TestLRURemoveOldest(t *testing.T) {
	c := NewLRU(2)
	c.Add("a", 1)
	c.Add("b", 2)
	c.RemoveOldest() // "a" is the least recently used

	_, ok := c.Get("a")
	assert.False(t, ok, "a should be removed")
	if v, ok := c.Get("b"); !ok || v.(int) != 2 {
		t.Fatalf("b = %v, %v, want 2 true", v, ok)
	}
	assert.Equal(t, 1, c.Len())
}

func TestLRUEvictedCallbackReceivesKeyAndValue(t *testing.T) {
	type ev struct {
		k Key
		v int
	}
	var got []ev
	c := NewLRU(2)
	c.OnEvicted = func(k Key, v any) { got = append(got, ev{k, v.(int)}) }

	c.Add("a", 1)
	c.Add("b", 2)
	c.Add("c", 3) // evicts "a"

	assert.Len(t, got, 1)
	assert.Equal(t, Key("a"), got[0].k)
	assert.Equal(t, 1, got[0].v)
}

func TestLRUKeysMostRecentlyUsedFirst(t *testing.T) {
	c := NewLRU(5)
	c.Add("a", 1)
	c.Add("b", 2)
	c.Add("c", 3)
	c.Get("a") // touch "a" so it becomes most recent

	keys := c.Keys()
	assert.Len(t, keys, 3)
	assert.Equal(t, Key("a"), keys[0], "most recently used must come first")
}

// TestLRUPeekDoesNotReorder verifies Peek returns the value without changing
// recency, whereas Get does.
func TestLRUPeekDoesNotReorder(t *testing.T) {
	c := NewLRU(5)
	c.Add("a", 1)
	c.Add("b", 2)

	v, ok := c.Peek("a")
	assert.True(t, ok)
	assert.Equal(t, 1, v.(int))
	// Recency unchanged: "a" was added first and only Peeked, so "b" stays newest.
	assert.Equal(t, Key("b"), c.Keys()[0], "Peek must not move the key to front")

	c.Get("a") // now it becomes most recently used
	assert.Equal(t, Key("a"), c.Keys()[0])
}

func TestThreadSafeLRUGetMissReturnsZeroValue(t *testing.T) {
	c := NewThreadSafeLRU(3)
	v, ok := c.Get("missing")
	assert.False(t, ok)
	assert.Nil(t, v, "missing key must yield a nil interface value")
}

func TestThreadSafeLRUPeekConcurrent(t *testing.T) {
	c := NewThreadSafeLRU(64)
	for i := 0; i < 64; i++ {
		c.Add(i, i)
	}
	// Peek takes only a read lock: many concurrent Peeks must not race or block.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 64; i++ {
				v, ok := c.Peek(i)
				if !ok || v.(int) != i {
					t.Errorf("Peek(%d) = %v, %v", i, v, ok)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestThreadSafeLRURemoveOldestAndClear(t *testing.T) {
	c := NewThreadSafeLRU(2)
	c.Add("a", 1)
	c.Add("b", 2)
	c.RemoveOldest()
	_, ok := c.Get("a")
	assert.False(t, ok, "oldest removed")

	c.Add("c", 3)
	c.Clear()
	assert.Equal(t, 0, c.Len())
}

// TestLRUPeekDoesNotChangeRecency is the reason Peek exists: looking up a key
// must not promote it, so it stays the eviction candidate.
func TestLRUPeekDoesNotChangeRecency(t *testing.T) {
	c := NewLRU(2)
	c.Add("a", 1)
	c.Add("b", 2)
	if v, ok := c.Peek("a"); !ok || v.(int) != 1 {
		t.Fatalf("Peek(a) = %v, %v, want 1 true", v, ok)
	}
	c.Add("c", 3) // evicts "a" only if Peek left it least recently used
	if _, ok := c.Get("a"); ok {
		t.Fatal("Peek must not mark a as recently used")
	}
	if v, ok := c.Get("c"); !ok || v.(int) != 3 {
		t.Fatalf("c = %v, %v, want 3 true", v, ok)
	}
}

func TestThreadSafeLRUPeek(t *testing.T) {
	c := NewThreadSafeLRU(2)
	c.Add("a", 1)
	if v, ok := c.Peek("a"); !ok || v.(int) != 1 {
		t.Fatalf("Peek(a) = %v, %v, want 1 true", v, ok)
	}
	if v, ok := c.Peek("missing"); ok || v != nil {
		t.Fatalf("Peek(missing) = %v, %v, want nil false", v, ok)
	}
}

// TestThreadSafeLRUConcurrentEvictedExactlyOnce backs the delivery guarantee stated on
// NewThreadSafeLRUWithEviction. Handing the pending list off inside the lock is what makes
// it correct, and also what could go wrong: drained too late and another operation delivers
// this batch (order shuffled, still once), drained by the wrong owner and a batch is lost.
// Every key is unique across goroutines, so after the final Clear each key must have been
// reported exactly once. The callback re-enters the cache, which is where a naive drain
// would hand a batch to the wrong caller.
func TestThreadSafeLRUConcurrentEvictedExactlyOnce(t *testing.T) {
	const workers, perWorker, capacity = 8, 500, 8

	var mu sync.Mutex
	counts := make(map[Key]int, workers*perWorker)

	var c *ThreadSafeLRU
	c = NewThreadSafeLRUWithEviction(capacity, func(k Key, v any) {
		c.Peek(k)
		_ = c.Len()
		_ = c.Keys()
		mu.Lock()
		counts[k]++
		mu.Unlock()
	})

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(base int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				k := base + i
				c.Add(k, k)
			}
		}(w * (perWorker + 1))
	}

	// Re-entering the cache from Clear's callbacks can evict more entries, so Clear
	// belongs inside the measured window, with a watchdog: a drain that fires under
	// the lock would self-deadlock here rather than fail an assertion.
	done := make(chan struct{})
	go func() {
		wg.Wait()
		c.Clear()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("eviction callbacks did not finish")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(counts) != workers*perWorker {
		t.Fatalf("%d distinct keys reported, want %d", len(counts), workers*perWorker)
	}
	for k, n := range counts {
		if n != 1 {
			t.Fatalf("key %v reported %d times, want exactly once", k, n)
		}
	}
}

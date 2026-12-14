package queue

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestMSQueueEmptyAndFIFO(t *testing.T) {
	q := NewMSQueue[int]()
	if !q.IsEmpty() || q.Len() != 0 {
		t.Fatalf("new queue should be empty: empty=%v len=%d", q.IsEmpty(), q.Len())
	}
	if _, ok := q.Dequeue(); ok {
		t.Fatal("Dequeue on an empty queue must return false")
	}
	for i := 0; i < 100; i++ {
		q.Enqueue(i)
	}
	if q.Len() != 100 {
		t.Fatalf("expected 100 queued items, got %d", q.Len())
	}
	for i := 0; i < 100; i++ {
		v, ok := q.Dequeue()
		if !ok || v != i {
			t.Fatalf("Dequeue #%d = %d, %v", i, v, ok)
		}
	}
	if _, ok := q.Dequeue(); ok || !q.IsEmpty() {
		t.Fatal("queue should be empty after draining")
	}
}

func TestMSQueueInterleavedOperations(t *testing.T) {
	q := NewMSQueue[string]()
	q.Enqueue("a")
	q.Enqueue("b")
	if v, ok := q.Dequeue(); !ok || v != "a" {
		t.Fatalf("expected a, got %q %v", v, ok)
	}
	q.Enqueue("c")
	q.Enqueue("d")
	want := []string{"b", "c", "d"}
	for _, w := range want {
		if v, ok := q.Dequeue(); !ok || v != w {
			t.Fatalf("expected %q, got %q %v", w, v, ok)
		}
	}
}

func TestMSQueueMultiProducer(t *testing.T) {
	const producers, perProducer = 8, 500
	q := NewMSQueue[int]()
	var wg sync.WaitGroup
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perProducer; i++ {
				q.Enqueue(p*perProducer + i)
			}
		}()
	}
	wg.Wait()
	if q.Len() != producers*perProducer {
		t.Fatalf("expected %d items, got %d", producers*perProducer, q.Len())
	}

	// Drain with several consumers and check that every value arrived once.
	seen := make([]bool, producers*perProducer)
	var mu sync.Mutex
	var cwg sync.WaitGroup
	for c := 0; c < 8; c++ {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			for {
				v, ok := q.Dequeue()
				if !ok {
					return
				}
				mu.Lock()
				if seen[v] {
					t.Errorf("value %d delivered twice", v)
				}
				seen[v] = true
				mu.Unlock()
			}
		}()
	}
	cwg.Wait()
	for i, ok := range seen {
		if !ok {
			t.Fatalf("value %d was lost", i)
		}
	}
	if !q.IsEmpty() {
		t.Fatalf("queue should be empty, len=%d", q.Len())
	}
}

func TestMSQueueConcurrentProducersAndConsumers(t *testing.T) {
	const producers, perProducer, consumers = 4, 1000, 4
	total := int64(producers * perProducer)
	q := NewMSQueue[int]()
	var consumed atomic.Int64
	var cwg sync.WaitGroup
	for c := 0; c < consumers; c++ {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			for consumed.Load() < total {
				if _, ok := q.Dequeue(); ok {
					consumed.Add(1)
				}
			}
		}()
	}
	var pwg sync.WaitGroup
	for p := 0; p < producers; p++ {
		pwg.Add(1)
		go func() {
			defer pwg.Done()
			for i := 0; i < perProducer; i++ {
				q.Enqueue(i)
			}
		}()
	}
	pwg.Wait()
	cwg.Wait()
	if consumed.Load() != total {
		t.Fatalf("consumed %d of %d items", consumed.Load(), total)
	}
	if !q.IsEmpty() {
		t.Fatalf("queue should be empty, len=%d", q.Len())
	}
}

// TestMSQueueDequeueAdvanceFallingTail pins the branch in Dequeue where
// head == tail but head.next != nil, i.e. the tail pointer has fallen behind
// the real list. The code there is a single line — q.tail.CompareAndSwap(tail,
// next) — and until this test existed it was only reachable on a scheduler
// race: with one producer and one consumer the tail is always advanced by
// Enqueue, so the branch never fired and coverage of queue/msqueue.go drifted
// between runs (observed 94.0% on CI versus 95.7-96.6% locally, which made the
// coverage ratchet fail on main while passing on develop for the same commit).
//
// Enqueue advances tail with a best-effort CAS, so a lost CAS legitimately
// leaves tail behind — the state below is reachable in production, not an
// artefact. Reaching it deterministically means rewinding tail to head after
// the list has grown, which is exactly what a lost CAS produces.
func TestMSQueueDequeueAdvanceFallingTail(t *testing.T) {
	q := NewMSQueue[int]()

	// Build a list of three nodes: sentinel -> 1 -> 2.
	q.Enqueue(1)
	q.Enqueue(2)

	if q.Len() != 2 {
		t.Fatalf("setup: len=%d, want 2", q.Len())
	}

	// Rewind tail to head so the queue looks like "producer linked the nodes
	// but never got to publish the new tail". head == tail while
	// head.next != nil is precisely the lagging-tail state.
	head := q.head.Load()
	q.tail.Store(head)

	// Dequeue must still deliver the real first element: it has to notice the
	// lagging tail, advance it, then take the value. A queue that trusted the
	// tail pointer here would wrongly report "empty".
	v, ok := q.Dequeue()
	if !ok {
		t.Fatal("Dequeue reported empty on a non-empty queue with a lagging tail")
	}
	if v != 1 {
		t.Fatalf("Dequeue = %d, want 1 (FIFO must survive the tail repair)", v)
	}

	// The repair must have advanced tail past the sentinel: otherwise every
	// later operation would redo the same repair.
	if q.tail.Load() == head {
		t.Fatal("tail was not advanced while repairing")
	}

	// The remaining element must still be dequeuable in order.
	v, ok = q.Dequeue()
	if !ok || v != 2 {
		t.Fatalf("second Dequeue = (%d, %v), want (2, true)", v, ok)
	}
	if _, ok := q.Dequeue(); ok {
		t.Fatal("queue should be drained")
	}
	if !q.IsEmpty() {
		t.Fatalf("IsEmpty=%v after draining, len=%d", q.IsEmpty(), q.Len())
	}
}

// TestMSQueueEnqueueAdvanceFallingTail pins the symmetric branch in Enqueue:
// tail points at a node whose next is already set. Enqueue must help the tail
// catch up instead of linking behind it, or the new node would be attached to
// the wrong place and the FIFO order would break. Same reachability argument
// as above: the help advance is a CAS that can lose.
func TestMSQueueEnqueueAdvanceFallingTail(t *testing.T) {
	q := NewMSQueue[int]()

	q.Enqueue(1)
	q.Enqueue(2)

	// Rewind tail to the sentinel, leaving sentinel.next = node(1).
	head := q.head.Load()
	q.tail.Store(head)

	// Enqueue must walk forward and append after node(2), not after the
	// sentinel — appending to a node whose next is non-nil would corrupt the
	// list.
	q.Enqueue(3)

	var got []int
	for {
		v, ok := q.Dequeue()
		if !ok {
			break
		}
		got = append(got, v)
	}
	want := []int{1, 2, 3}
	if len(got) != len(want) {
		t.Fatalf("drained %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("drained %v, want %v", got, want)
		}
	}
}

package queue

import (
	"testing"
)

func TestPush(t *testing.T) {
	q := NewCirQueue[int](5)

	for i := 1; i <= 100; i++ {
		q.Push(i)
	}
	if q.Size() != 5 {
		t.Errorf("Size() = %d, want %d", q.Size(), 5)
	}
	t.Log(q.Range())
}

// TestCirQueueSizeAndIsFull covers both sides of the `over` flag, which the
// earlier single test never reached with over=false once the ring had wrapped.
func TestCirQueueSizeAndIsFull(t *testing.T) {
	q := NewCirQueue[int](3)

	if q.Size() != 0 {
		t.Fatalf("empty Size() = %d, want 0", q.Size())
	}
	if q.IsFull() {
		t.Fatal("empty queue must not report full")
	}

	q.Push(1)
	if q.Size() != 1 || q.IsFull() {
		t.Fatalf("after 1 push: Size()=%d IsFull()=%v, want 1 false", q.Size(), q.IsFull())
	}

	q.Push(2)
	q.Push(3)
	if q.Size() != 3 {
		t.Fatalf("full Size() = %d, want 3", q.Size())
	}
	if !q.IsFull() {
		t.Fatal("queue holding exactly `size` items must report full")
	}

	// Overwriting keeps it full: the flag must not clear on wrap.
	q.Push(4)
	if !q.IsFull() || q.Size() != 3 {
		t.Fatalf("after overwrite: Size()=%d IsFull()=%v, want 3 true", q.Size(), q.IsFull())
	}
}

// TestCirQueueRangeBeforeWrap pins the not-yet-wrapped branch of Range, where
// the read must start at index 0 rather than at the write cursor.
func TestCirQueueRangeBeforeWrap(t *testing.T) {
	q := NewCirQueue[int](4)

	q.Push(10)
	q.Push(20)

	got := q.Range()
	want := []int{10, 20}
	if len(got) != len(want) {
		t.Fatalf("Range() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Range() = %v, want %v", got, want)
		}
	}

	if got := NewCirQueue[int](4).Range(); len(got) != 0 {
		t.Fatalf("Range() on an empty queue = %v, want empty", got)
	}
}

// TestCirQueueRangeAfterWrap pins the wrapped branch: after overwriting, the
// oldest surviving element sits at the write cursor and the read must start
// there to preserve order.
func TestCirQueueRangeAfterWrap(t *testing.T) {
	q := NewCirQueue[int](3)

	// Push 5 values into a 3-slot ring: 4 and 5 overwrite 1 and 2.
	for i := 1; i <= 5; i++ {
		q.Push(i)
	}

	got := q.Range()
	want := []int{3, 4, 5}
	if len(got) != len(want) {
		t.Fatalf("Range() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Range() = %v, want %v (oldest element must come first)", got, want)
		}
	}
}

func TestCirQueueSingleSlot(t *testing.T) {
	q := NewCirQueue[int](1)

	q.Push(1)
	if q.Size() != 1 || !q.IsFull() {
		t.Fatalf("Size()=%d IsFull()=%v, want 1 true", q.Size(), q.IsFull())
	}

	q.Push(2)
	got := q.Range()
	if len(got) != 1 || got[0] != 2 {
		t.Fatalf("Range() = %v, want [2]", got)
	}
}

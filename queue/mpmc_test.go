package queue

import (
	"errors"
	"math/bits"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/qoderwork/go-infra/assert"
)

func TestMPMCCapacityRoundsUpToPowerOfTwo(t *testing.T) {
	for _, tc := range []struct{ want, capacity int }{
		{2, 0},
		{2, 1},
		{2, 2},
		{4, 3},
		{8, 5},
		{8, 8},
		{1024, 1024},
		{4096, 4095},
	} {
		assert.Equal(t, tc.want, NewMPMC[int](tc.capacity).Cap(), "capacity %d", tc.capacity)
	}
}

func TestNewMPMCRejectsUnusableCapacity(t *testing.T) {
	// 超过这个值之后，槽位数无法安全地转回 int。
	tooBig := (1 << (bits.UintSize - 2)) + 1
	if !panics(func() { NewMPMC[int](tooBig) }) {
		t.Error("NewMPMC should panic for a capacity above the addressable bound")
	}
	if !panics(func() { NewMPMC[int](-1) }) {
		t.Error("NewMPMC should panic for a negative capacity")
	}
}

func panics(f func()) (got bool) {
	defer func() {
		if recover() != nil {
			got = true
		}
	}()
	f()
	return false
}

func TestMPMCEnqueueDequeueFIFO(t *testing.T) {
	q := NewMPMC[int](8)

	for i := 1; i <= 3; i++ {
		assert.NoError(t, q.Enqueue(i))
	}
	assert.Equal(t, 3, q.Len())
	assert.False(t, q.IsEmpty())

	for i := 1; i <= 3; i++ {
		v, err := q.Dequeue()
		assert.NoError(t, err)
		assert.Equal(t, i, v)
	}
	assert.True(t, q.IsEmpty())
}

func TestMPMCUsesItsWholeCapacity(t *testing.T) {
	q := NewMPMC[int](4)

	// 不需要为区分“满”与“空”牺牲槽位，所以必须正好装得下 Cap() 个元素。
	for i := 0; i < q.Cap(); i++ {
		assert.NoError(t, q.Enqueue(i))
	}
	assert.ErrorIs(t, q.Enqueue(q.Cap()), ErrQueueFull)
	assert.Equal(t, q.Cap(), q.Len())

	for i := 0; i < q.Cap(); i++ {
		v, err := q.Dequeue()
		assert.NoError(t, err)
		assert.Equal(t, i, v)
	}
	_, err := q.Dequeue()
	assert.ErrorIs(t, err, ErrQueueEmpty)
}

func TestMPMCDequeueOnEmptyQueue(t *testing.T) {
	q := NewMPMC[int](2)
	v, err := q.Dequeue()
	assert.ErrorIs(t, err, ErrQueueEmpty)
	assert.Equal(t, 0, v)
}

// TestMPMCReusesSlotsForManyLaps 反复填充并抽干同一批槽位，专门覆盖序号轮次推进：
// 释放值只要差一个，就会在这里暴露出来。
func TestMPMCReusesSlotsForManyLaps(t *testing.T) {
	q := NewMPMC[int](2)

	next := 0
	for lap := 0; lap < 500; lap++ {
		start := next
		for i := 0; i < q.Cap(); i++ {
			assert.NoError(t, q.Enqueue(next))
			next++
		}
		for i := 0; i < q.Cap(); i++ {
			v, err := q.Dequeue()
			assert.NoError(t, err)
			assert.Equal(t, start+i, v)
		}
	}
	assert.True(t, q.IsEmpty())
}

func TestMPMCSlotPaddingKeepsSequenceCountersApart(t *testing.T) {
	// counterPad 由 counterSize 推导；一旦 atomic.Uint64 不再是 8 字节，
	// 这段算术就错了，false sharing 会重新出现。
	assert.Equal(t, uintptr(counterSize), unsafe.Sizeof(atomic.Uint64{}))
	assert.Equal(t, uintptr(cacheLineSize), unsafe.Sizeof(paddedCounter{}))
	assert.True(t, unsafe.Sizeof(slot[int]{}) >= cacheLineSize,
		"slot[int] size %d must be at least one cache line", unsafe.Sizeof(slot[int]{}))

	// 真正需要保证的性质：相邻槽位的 seq 字必须被隔开。
	q := NewMPMC[int](4)
	first, second := &q.buffer[0].seq, &q.buffer[1].seq
	gap := uintptr(unsafe.Pointer(second)) - uintptr(unsafe.Pointer(first))
	assert.True(t, gap >= cacheLineSize, "neighbouring slot seq words are %d bytes apart", gap)
}

// TestMPMCDequeueClearsSlotReference 守护对 val 的清零：已抽干的槽位若仍持有指针，
// 一个有界队列就会替它已经不再承载的对象续命。
func TestMPMCDequeueClearsSlotReference(t *testing.T) {
	q := NewMPMC[*int64](2)

	item := new(int64)
	*item = 7
	assert.NoError(t, q.Enqueue(item))

	got, err := q.Dequeue()
	assert.NoError(t, err)
	if got != item {
		t.Fatalf("Dequeue = %p, want %p", got, item)
	}
	assert.Nil(t, q.buffer[0].val)
}

func TestMPMCCloseRejectsEnqueueAndDrainsPendingItems(t *testing.T) {
	q := NewMPMC[int](4)

	assert.NoError(t, q.Enqueue(1))
	assert.NoError(t, q.Enqueue(2))
	q.Close()

	assert.True(t, q.IsClosed())
	assert.ErrorIs(t, q.Enqueue(3), ErrQueueClosed)

	// Close 之后，已发布的元素依然可读。
	for _, want := range []int{1, 2} {
		v, err := q.Dequeue()
		assert.NoError(t, err)
		assert.Equal(t, want, v)
	}

	// 排空且已关闭：这是终止态，而不是 ErrQueueEmpty。
	v, err := q.Dequeue()
	assert.ErrorIs(t, err, ErrQueueClosed)
	assert.Equal(t, 0, v)

	// 幂等。
	q.Close()
	_, err = q.Dequeue()
	assert.ErrorIs(t, err, ErrQueueClosed)
}

// TestMPMCRejectedEnqueuesStillDeregister 守护 Enqueue 的登记/注销配对：无论是被
// “满”拒绝还是被“已关闭”拒绝，在飞计数都必须回到零。漏掉任何一条出口的
// leaveProducer，症状不是 panic 而是 Close 永久自旋，所以用带看门狗的 Close
// 加一次对 state 的直接断言，两种失败方式都盖住。
func TestMPMCRejectedEnqueuesStillDeregister(t *testing.T) {
	q := NewMPMC[int](2)

	// 先确定性地走到“满”这条拒绝路径，再关队列，否则 Close 可能抢在前面，
	// 这条路径一次都不执行、守卫也就形同虚设。
	assert.NoError(t, q.Enqueue(1))
	assert.NoError(t, q.Enqueue(2))
	assert.ErrorIs(t, q.Enqueue(3), ErrQueueFull)
	closeWithin(t, q, "after a full-rejection")

	// 再让生产者与 Close 重叠，覆盖拒绝与关闭握手交织的情形。
	var pushing sync.WaitGroup
	pushing.Add(1)
	go func() {
		defer pushing.Done()
		for i := 0; i < 1000; i++ {
			_ = q.Enqueue(i)
		}
	}()
	closeWithin(t, q, "during traffic")
	pushing.Wait()

	for i := 0; i < 4; i++ {
		assert.ErrorIs(t, q.Enqueue(i), ErrQueueClosed)
	}
	closeWithin(t, q, "after closed-path rejections")

	// 只剩关闭位：任何残留的在飞登记都会让这个值大于 closedBit。
	assert.Equal(t, closedBit, q.state.v.Load())
}

// closeWithin 调用 Close 并要求它在限定时间内返回。
func closeWithin(t *testing.T, q *MPMC[int], label string) {
	t.Helper()

	done := make(chan struct{})
	go func() {
		q.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s: Close did not return; an Enqueue left the active-producer count nonzero", label)
	}
}

// waitUntil 轮询到条件成立为止，返回是否在超时前成立。
func waitUntil(cond func() bool, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		runtime.Gosched()
	}
	return true
}

// TestMPMCCloseWaitsForInFlightProducer 钉住 Close 的不丢失承诺：只要还有生产者登记为在飞，
// Close 就不能返回。提前返回的话，Dequeue 就可能在一个元素即将送达时报告 ErrQueueClosed。
// 这条等待平时靠 Enqueue 与 Close 撞车才能走到，所以这里直接登记一个假的在飞生产者：
// 关闭位一旦置上，剩下的出口只有这个循环，Close 被钉在那里——不依赖调度器。
func TestMPMCCloseWaitsForInFlightProducer(t *testing.T) {
	q := NewMPMC[int](4)
	q.state.v.Add(1) // 等价于一个已通过 enterProducer、还没 leaveProducer 的 Enqueue

	closed := make(chan struct{})
	go func() {
		q.Close()
		close(closed)
	}()

	if !waitUntil(q.IsClosed, 2*time.Second) {
		t.Fatal("Close 没有置上关闭位")
	}
	select {
	case <-closed:
		t.Fatal("仍有生产者在飞时 Close 就返回了")
	case <-time.After(100 * time.Millisecond):
	}

	// 最后一个生产者退出后 Close 必须立刻走完。
	q.leaveProducer()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("生产者全部退出后 Close 仍未返回")
	}
	// 只剩关闭位：等待循环退出时不应留下任何在飞登记。
	assert.Equal(t, closedBit, q.state.v.Load())
}

// TestMPMCPublishRetriesOnStaleTail 覆盖 publish 的「tail 读陈旧了」重取分支（mpmc.go:217）。
// 这个窗口只在两次原子读之间被另一个生产者推开 tail 时才存在，串行执行下永远撞不到——
// CI 上 queue 的覆盖率就是因此从 99.1% 掉到 94.9%。所以按它真实的样子构造：
// 槽 0 已发布（seq=1）、tail 的真实值是 1，而本次读到的 pos 是推进之前的 0。
// 通道握手保证 poison 写入对消费者的首次读可见，因此这条分支必定被执行，不是碰运气。
func TestMPMCPublishRetriesOnStaleTail(t *testing.T) {
	q := NewMPMC[int](4)
	assert.NoError(t, q.Enqueue(7))

	ready := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(ready)
		<-release
		done <- q.Enqueue(8)
	}()
	<-ready
	q.tail.v.Store(0) // 只回拨 pos 的来源，槽 0 的发布状态保持真实
	release <- struct{}{}

	// 这个状态里没有任何东西会替它推进 tail，提前返回就说明重取分支根本没走。
	select {
	case err := <-done:
		t.Fatalf("Enqueue 在 tail 交回之前就返回了（%v），重取分支未被执行", err)
	case <-time.After(100 * time.Millisecond):
	}

	// 交回真实 tail：publish 重读到 pos=1，申领槽 1 并发布。
	q.tail.v.Store(1)
	assert.NoError(t, <-done)

	// 陈旧读只是多绕一圈，FIFO 不能被它打乱。
	for _, want := range []int{7, 8} {
		v, err := q.Dequeue()
		assert.NoError(t, err)
		assert.Equal(t, want, v)
	}
	_, err := q.Dequeue()
	assert.ErrorIs(t, err, ErrQueueEmpty)
}

// TestMPMCDequeueRetriesOnStaleHead 是 Dequeue 侧的对称用例（mpmc.go:259）：读到 head=0 之后，
// 另一个消费者把 head 推到 1 并抽干了槽 0，于是槽 0 的序号已经属于下一轮。
// 与 publish 那条一样，这只有并行时才撞得到，所以同样用握手把陈旧的 pos 摆出来。
func TestMPMCDequeueRetriesOnStaleHead(t *testing.T) {
	q := NewMPMC[int](4)
	assert.NoError(t, q.Enqueue(7))
	assert.NoError(t, q.Enqueue(8))

	// 真实地抽干槽 0：head 变成 1，槽 0 的序号被释放到下一轮。
	v, err := q.Dequeue()
	assert.NoError(t, err)
	assert.Equal(t, 7, v)

	type got struct {
		value int
		err   error
	}
	ready := make(chan struct{})
	release := make(chan struct{})
	done := make(chan got, 1)
	go func() {
		close(ready)
		<-release
		value, err := q.Dequeue()
		done <- got{value, err}
	}()
	<-ready
	q.head.v.Store(0) // 交出一个陈旧的 head
	release <- struct{}{}

	select {
	case g := <-done:
		t.Fatalf("Dequeue 在 head 交回之前就返回了（%d, %v），重取分支未被执行", g.value, g.err)
	case <-time.After(100 * time.Millisecond):
	}

	// 重读到真实的 head=1，消费者继续取走槽 1。
	q.head.v.Store(1)
	res := <-done
	assert.NoError(t, res.err)
	assert.Equal(t, 8, res.value)

	_, err = q.Dequeue()
	assert.ErrorIs(t, err, ErrQueueEmpty)
}

// TestMPMCDequeueWaitsForPeerDraining 钉住 Dequeue 里最窄的一条分支（mpmc.go:256）：
// 队列已关闭、无在飞生产者，head 还落后于 tail，但 head 指向的槽位却是"本轮未发布"。
// 这正是"另一个消费者已经把 head 推过来、还没释放槽位"的中间态——此时绝不能
// 误报 ErrQueueClosed（还有元素在途），只能留在循环里等对方收尾。
//
// 这个窗口比 stale-head 更窄：它要求 closedBit 与"槽位 seq 落后"同时成立，串行跑
// 几乎撞不到，加压时 5 次采样里 5 次都没覆盖到，是 queue 覆盖率抖动的最后一项。
// 所以按它的真实样子把状态摆出来，用通道握手保证消费者进入循环后才交回 seq。
func TestMPMCDequeueWaitsForPeerDraining(t *testing.T) {
	q := NewMPMC[int](4)
	assert.NoError(t, q.Enqueue(1))
	assert.NoError(t, q.Enqueue(2))

	// 模拟另一消费者已把 head 从 0 推到 1、但还没释放槽 1：
	// head=1、tail=2（head != tail），槽 1 的 seq 回拨到 1（落后于 pos+1=2）。
	q.head.v.Store(1)
	q.buffer[1&q.mask].seq.Store(1)
	q.Close() // state = closedBit，且没有在飞生产者

	type got struct {
		value int
		err   error
	}
	ready := make(chan struct{})
	release := make(chan struct{})
	done := make(chan got, 1)
	go func() {
		close(ready)
		<-release
		v, err := q.Dequeue()
		done <- got{v, err}
	}()
	<-ready
	release <- struct{}{}

	// 此状态下没有任何东西会推进 seq：若 Dequeue 提前返回，就说明它没有走
	// 等待分支，而是误判了"已关闭且已排空"。
	select {
	case g := <-done:
		t.Fatalf("Dequeue 在槽位交回之前就返回了（%d, %v），等待分支未命中", g.value, g.err)
	case <-time.After(100 * time.Millisecond):
	}

	// 另一消费者收尾完成：槽 1 恢复为已发布。等待中的 Dequeue 应在下一轮取到 2。
	q.buffer[1&q.mask].seq.Store(2)
	res := <-done
	assert.NoError(t, res.err)
	assert.Equal(t, 2, res.value)

	// 队列此时才真正排空，再取应当报告关闭而不是空。
	_, err := q.Dequeue()
	assert.ErrorIs(t, err, ErrQueueClosed)
}

// TestMPMCCloseDuringTrafficKeepsEveryAcceptedItem 是关闭竞争用例的回归测试：
// 一个通过了关闭检查但尚未发布的生产者仍处在自己的临界区内，因此只要还有生产者在飞，
// 消费者就不能断定“已关闭且已排空”。凡是 Enqueue 返回 nil 的元素，必须仍然可被取出。
func TestMPMCCloseDuringTrafficKeepsEveryAcceptedItem(t *testing.T) {
	const producers, perProducer = 4, 2000

	q := NewMPMC[int64](64)

	var accepted, dequeued atomic.Int64
	var pwg, cwg sync.WaitGroup

	for c := 0; c < 2; c++ {
		cwg.Add(1)
		go func() {
			defer cwg.Done()
			for {
				_, err := q.Dequeue()
				switch {
				case err == nil:
					dequeued.Add(1)
				case errors.Is(err, ErrQueueEmpty):
					runtime.Gosched()
				case errors.Is(err, ErrQueueClosed):
					return
				default:
					t.Errorf("unexpected Dequeue error: %v", err)
					return
				}
			}
		}()
	}

	for p := 0; p < producers; p++ {
		pwg.Add(1)
		go func(base int64) {
			defer pwg.Done()
			for i := int64(0); i < perProducer; i++ {
				for {
					err := q.Enqueue(base + i)
					switch {
					case err == nil:
						accepted.Add(1)
					case errors.Is(err, ErrQueueClosed):
						return
					case errors.Is(err, ErrQueueFull):
						runtime.Gosched()
					default:
						t.Errorf("unexpected Enqueue error: %v", err)
						return
					}
					break
				}
			}
		}(int64(p) * perProducer)
	}

	// 在生产者仍在推送时关闭：如果排空判定写错，被接受的元素就会滞留在这个窗口里。
	time.Sleep(time.Millisecond)
	q.Close()
	pwg.Wait()
	cwg.Wait()

	got, want := dequeued.Load(), accepted.Load()
	assert.True(t, got > 0, "no traffic was exercised")
	assert.Equal(t, want, got, "elements accepted by Enqueue but never returned by Dequeue")
}

func TestMPMCConcurrentExactlyOnce(t *testing.T) {
	const producers, consumers, perProducer = 8, 8, 1000
	const total = producers * perProducer

	q := NewMPMC[int](1024)

	received := make([]int32, total)
	var drained atomic.Int64
	var wg sync.WaitGroup

	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func(base int) {
			defer wg.Done()
			for i := 0; i < perProducer; i++ {
				for q.Enqueue(base+i) != nil {
					runtime.Gosched()
				}
			}
		}(p * perProducer)
	}

	for c := 0; c < consumers; c++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for drained.Load() < total {
				v, err := q.Dequeue()
				if err != nil {
					runtime.Gosched()
					continue
				}
				received[v]++
				drained.Add(1)
			}
		}()
	}

	wg.Wait()

	assert.Equal(t, int64(total), drained.Load())
	for i, count := range received {
		if count != 1 {
			t.Fatalf("item %d delivered %d times, want exactly once", i, count)
		}
	}
	assert.True(t, q.IsEmpty())
}

func TestMPMCString(t *testing.T) {
	q := NewMPMC[int](4)
	assert.NoError(t, q.Enqueue(1))
	assert.Equal(t, "MPMC{capacity: 4, len: 1, closed: false}", q.String())

	// Close 不会丢弃已发布的元素，因此占用估计仍然把它算在内。
	q.Close()
	assert.Equal(t, "MPMC{capacity: 4, len: 1, closed: true}", q.String())
}

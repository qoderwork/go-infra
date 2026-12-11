// Package queue 提供队列实现。
package queue

import (
	"errors"
	"fmt"
	"math/bits"
	"runtime"
	"sync/atomic"
)

// MPMC 返回的哨兵错误。它们是静态值，因此热路径不分配任何内存，
// 调用方可以用 errors.Is 分支判断。
var (
	// ErrQueueFull 表示在尝试的那一刻队列没有空闲槽位。“满”可能是假象：
	// 某个消费者可能已经决定释放槽位但尚未完成释放。重试即可区分
	// 真的满了和瞬时满了。
	ErrQueueFull = errors.New("queue: full")

	// ErrQueueEmpty 表示在尝试的那一刻没有已发布的元素可读。与 ErrQueueFull
	// 同理，“空”也可能是瞬时的：某个生产者可能已预留槽位但尚未写入负载。
	ErrQueueEmpty = errors.New("queue: empty")

	// ErrQueueClosed 由 Close 之后的 Enqueue 返回；Dequeue 只有在队列已关闭、
	// 没有生产者仍处于临界区内、且所有已发布元素都已被取走时才返回它。
	ErrQueueClosed = errors.New("queue: closed")
)

// cacheLineSize 是填充粒度，用于把热点原子变量隔开，避免相邻槽位之间、
// 以及 head 与 tail 之间产生 false sharing。x86-64 和多数 ARM64 都是 64 字节；
// 少数高端核是 128 字节，本常量有意不追那个值。
const cacheLineSize = 64

// 生产者注册字段把两个事实压进同一个原子变量，使 Close 无需互斥锁就能与
// 在飞的 Enqueue 建立先后关系：
//   - 第 63 位（closedBit）：队列已关闭，新的生产者不得进入；
//   - 第 0..62 位：当前处于临界区内的 Enqueue 调用数。
const (
	closedBit  uint64 = 1 << 63
	activeMask        = closedBit - 1
)

// counterSize 是 atomic.Uint64 未填充时的大小（其内部只有一个 uint64）。
// mpmc_test.go 会对该值做断言，因为 counterPad 由它推导而来：一旦这个前提
// 悄悄失效，填充就会重新引入 false sharing 而不是消除它。
const (
	counterSize = 8
	counterPad  = cacheLineSize - counterSize
)

// paddedCounter 让一个原子计数器独占一条 cache line，与邻居隔离。
type paddedCounter struct {
	v atomic.Uint64
	_ [counterPad]byte
}

// slot 是环形缓冲区中的一个位置。seq 是生产者/消费者握手所发布的内容，
// 因此它不能与相邻槽位的 seq 共用一条 cache line——填充把槽位撑到至少 64 字节
// （实测 slot[int] 为 72 字节，slot[[128]byte] 为 192），所以相邻 seq 必定分处不同 line。
//
// 代价是 val 落在本槽位的尾部（偏移 64），会与下一个槽位的 seq 共用一条 line（sizeof(T)
// 不是 64 的整数倍时）。这不是要消除的伪共享：val 正是双方需要交接的数据本身，
// 而且 Go 没有对齐属性、填充长度又不能依赖 unsafe.Sizeof(T)，泛型下无法把步长凑到
// 64 的整数倍。唯一能完全分开的写法是拆成 seqs []paddedCounter 与 vals []T 两个平行数组，
// 实测比当前布局慢一到两成（同一轮基准：拆分版 1P1C 38ns、16P16C 223ns，未拆分版
// 31ns、209ns）：一次操作要多摸一条无关的 cache line。
type slot[T any] struct {
	seq atomic.Uint64
	_   [counterPad]byte
	val T
}

// MPMC 是一个有界、非阻塞的多生产者/多消费者 FIFO 队列。
// 零值不可用，请用 NewMPMC 创建。
//
// 算法是 Dmitry Vyukov 的有界多生产者/多消费者队列：两个单调递增的位置计数器
// （head、tail）索引一圈槽位，每个槽位带一个序号，表明自己处于环形缓冲的第几轮。
// 生产者只能申领自己 tail 位置所指的那个槽位，且必须等到该槽位的序号表明它已被抽干；
// 消费者只能申领序号表明“该确切位置已发布负载”的槽位。由于“就绪证据”和“被申领的位置”
// 是同一个槽位，任何判定都不依赖对两个不同计数器取到一致快照，而这正是环形缓冲与计数器
// 混合实现发生死锁的那类缺陷。
//
// 语义：
//
//   - Enqueue 与 Dequeue 从不阻塞、也不等待空间或数据：它们返回
//     ErrQueueFull / ErrQueueEmpty。因竞争导致的重试在内部完成。
//     这些重试分支是“读到位置后 head/tail 已被别人推走”的陈旧读重取，不是在等对手
//     完成发布：埋点计数显示 1 对 1 时两者都是 0 次，16 对 16 时每次运行约 7 万次。
//     实测把这里的 runtime.Gosched 换成纯自旋会更慢（4/8/16 对分别约 +6%/+8%/+11%），
//     因为抢不到位置的线程占住了一个本可让出的核。
//   - 容量全部可用（不需要为区分“满”与“空”牺牲一个槽位），且位置是 64 位的，
//     因此 32 位实现里那些回绕边界情况在这里不存在。
//   - Close 拒绝后续 Enqueue，等待已进入临界区的生产者离开，并保证已发布的元素
//     仍然可读；Dequeue 只在队列排空之后才报告 ErrQueueClosed。因此 Enqueue 成功
//     返回的元素绝不会丢失。
//   - 内存占用：每个槽位至少占一条 cache line 加 sizeof(T)，所以大容量在负载之外
//     大约还要为每个元素付出 64 字节。
//
// 性能（本包的 BenchmarkMPMC*，2026-12-11，i9-11900，8 字节元素，容量 1024）：
// 单生产者单消费者搬运一个元素约 28ns，比同容量缓冲 channel（约 58ns）快约 2 倍。
// 但配对数一多结论反转——4 对约 155ns、16 对约 210ns，而 channel 稳定在约 60-90ns，
// 原因是调用方对“满”的 Enqueue 或“空”的 Dequeue 做重试时，会占掉一个 channel 本可以让出的核。
// 所以本队列的优势在于生产者/消费者不能阻塞的场景（轮询循环、非阻塞关停、有延迟预算要求），
// 而工作负载本来愿意睡在 channel 上时它反而更慢。上面单对的数字里，约有 11ns 是为 Close
// 的不丢失保证所支付的那两次原子更新（见 BenchmarkMPMCProducerToken）。
//
// Len、IsEmpty、Cap 都只是参考值；只有 Enqueue 或 Dequeue 返回的错误才是同步点。
type MPMC[T any] struct {
	head  paddedCounter
	tail  paddedCounter
	state paddedCounter

	buffer []slot[T]
	mask   uint64
	size   uint64
}

// NewMPMC 创建一个给定容量的有界 MPMC 队列。
//
// capacity 向上取到 2 的幂，并且最小值钳到 2。当 capacity 超过“槽位可安全寻址与计数”
// 的最大 2 的幂时会 panic——这是编程错误而非运行期状况（那种分配本来也不可能成功）。
func NewMPMC[T any](capacity int) *MPMC[T] {
	// 这个上界让三处转换可证明在范围内：size 的 int -> uint64、
	// Cap/Len 的 uint64 -> int，以及 make 里的槽位数。
	const maxCapacity = uint64(1) << (bits.UintSize - 2)

	if capacity < 0 || uint64(capacity) > maxCapacity {
		panic("queue: NewMPMC capacity out of range")
	}

	size := uint64(2)
	if c := uint64(capacity); c > 2 {
		// 上面的范围检查保证 c 不超过 uint，因此转换不会截断待向上取整的值。
		size = uint64(1) << bits.Len(uint(c-1))
	}

	buf := make([]slot[T], size)
	for i := uint64(0); i < size; i++ {
		// 序号等于自身下标的槽位，表示该下标的第一次写入可以发生；后续轮次由此推进。
		buf[i].seq.Store(i)
	}

	return &MPMC[T]{
		buffer: buf,
		mask:   size - 1,
		size:   size,
	}
}

// enterProducer 把一个在飞的 Enqueue 登记进来，或者报告队列已关闭。
// 每次成功登记都必须与 leaveProducer 配对。
//
// 无竞争时每对调用约 11ns，占单生产者热路径的约四成（2026-12-11 实测于 i9-11900），
// 而它换来的正是不丢失保证：没有在飞计数，Dequeue 就无法区分“已排空”与
// “某个生产者已过关闭检查、但还没申领槽位”，从而可能在仍有元素即将送达时
// 提前返回 ErrQueueClosed。
func (q *MPMC[T]) enterProducer() bool {
	// 用一次 FetchAdd 而不是 CAS 循环：这个字在每个生产者的每次 Enqueue 上都会被写，
	// 反复重试的 CAS 只会给热路径增加竞争而无收益。若关闭位已置上，我们把这次自增
	// 立刻退还；Close 可能观察到这个瞬时计数而多空转一轮，这是偏保守的方向。
	//
	// 63 位计数溢出到关闭位需要 2^63 个活跃生产者，因此不再单独做上界检查。
	if q.state.v.Add(1)&closedBit != 0 {
		q.leaveProducer()
		return false
	}
	return true
}

// leaveProducer 撤销一次在飞 Enqueue 登记。与同时置上关闭位是安全的：
// 对一个带 bit 63 的值减一，bit 63 仍然保持置位。
func (q *MPMC[T]) leaveProducer() {
	q.state.v.Add(^uint64(0))
}

// Enqueue 把 val 放入队列。没有空闲槽位时返回 ErrQueueFull，Close 生效后返回
// ErrQueueClosed。在 Close 运行时已经登记为在飞生产者的调用会正常完成，
// 其元素仍然可读。
//
// 登记与注销之间只有一个出口，因此 leaveProducer 恰好调用一次。写成 defer 同样正确，
// 但实测在单线程热路径上贵约 10%（约 3ns）；而写成“每个 return 前手工注销”的多出口
// 形式，任何日后新增的提前 return 只要漏掉一次，state 的在飞计数就永久非零，
// Close 会无限自旋——所以取单出口这种既省 defer 又没有泄漏面的写法。
func (q *MPMC[T]) Enqueue(val T) error {
	if !q.enterProducer() {
		return ErrQueueClosed
	}
	err := q.publish(val)
	q.leaveProducer()
	return err
}

// publish 申领 tail 所指的那个槽位、写入负载并发布。调用方必须已成功 enterProducer，
// 并且在本函数返回后 leaveProducer，否则 Close 会等待一个并不存在的在飞生产者。
func (q *MPMC[T]) publish(val T) error {
	for {
		pos := q.tail.v.Load()
		s := &q.buffer[pos&q.mask]

		// 先做无符号相减，再按有符号偏移解释：真实差值不会超过容量，而容量远小于
		// 2^62，所以无论两个计数器已经推进到哪里，这个判断都成立。
		switch diff := int64(s.seq.Load() - pos); {
		case diff == 0:
			// 槽位在本轮是空闲的，申领该位置。若 CAS 输给另一个生产者，双方都重新读取一切。
			if q.tail.v.CompareAndSwap(pos, pos+1) {
				s.val = val
				// 通过 seq 发布才使 val 对随后申领到该槽位的消费者可见：Go 的
				// sync/atomic 操作是顺序一致的，因此这次存储同时把对 s.val 的写排在它之前。
				s.seq.Store(pos + 1)
				return nil
			}
		case diff < 0:
			// 槽位里还留着上一轮未被抽干的元素。
			return ErrQueueFull
		default:
			// seq 领先于 pos，只可能是读取之后 tail 已经推进；重新读取。
			runtime.Gosched()
		}
	}
}

// Dequeue 取出并返回最老的可读元素。当尚无可读元素且队列仍开放（或某个生产者正在发布）时
// 返回 ErrQueueEmpty；只有队列已关闭且已完全排空时才返回 ErrQueueClosed。
func (q *MPMC[T]) Dequeue() (T, error) {
	var zero T

	for {
		pos := q.head.v.Load()
		s := &q.buffer[pos&q.mask]

		// 可读的槽位是“恰好为该位置发布过”的槽位，即 seq == pos+1。
		switch diff := int64(s.seq.Load() - (pos + 1)); {
		case diff == 0:
			if q.head.v.CompareAndSwap(pos, pos+1) {
				val := s.val
				// 清掉引用，避免已抽干的槽位钉住一个再也没人读的指针或大对象。
				s.val = zero
				// 把槽位交还给下一轮的生产者。
				s.seq.Store(pos + q.size)
				return val, nil
			}
		case diff < 0:
			// 该位置还没有发布过元素。只要还有生产者登记在册，或队列仍是开放的，
			// 元素就可能出现，所以这只是“暂时为空”。
			if q.state.v.Load() != closedBit {
				return zero, ErrQueueEmpty
			}
			// 已关闭且无在飞生产者，而这两个事实都是单调的，因此 tail 不可能再推进：
			// 于是 head == tail 是一个稳定的观察，含义是“所有已发布的元素都被取走了”。
			// head 先于 tail 读取，而 head 只增不减，所以偏旧的 head 只会推迟这个结论，
			// 不会造成误判。
			if q.head.v.Load() == q.tail.v.Load() {
				return zero, ErrQueueClosed
			}
			// 另一个消费者正在收尾排空。留在循环里，不要提前报告关闭。
			runtime.Gosched()
		default:
			// seq 领先，说明读取之后 head 已经推进；重新读取。
			runtime.Gosched()
		}
	}
}

// Close 关闭队列：后续 Enqueue 被拒绝，而已发布的元素保持可读，
// 直到 Dequeue 报告 ErrQueueClosed。
//
// Close 是幂等的。它会自旋等待已进入临界区的生产者退出，因此是阻塞操作：
// 不要在持锁时或在延迟敏感的路径上调用。Enqueue 自身从不等待空间，
// 所以那些生产者总能完成。
func (q *MPMC[T]) Close() {
	for {
		state := q.state.v.Load()
		if state&closedBit != 0 {
			break
		}
		if q.state.v.CompareAndSwap(state, state|closedBit) {
			break
		}
	}

	for q.state.v.Load()&activeMask != 0 {
		runtime.Gosched()
	}
}

// Len 返回队列中元素数量的近似值。并发推进会让两次加载跨越多次操作，
// 因此结果会被钳到容量以内，且不能用作同步条件。
func (q *MPMC[T]) Len() int {
	head := q.head.v.Load()
	tail := q.tail.v.Load()

	// tail >= head 在任何时刻都成立，且 head 先读取，所以相减不会下溢。
	if n := tail - head; n < q.size {
		return int(n)
	}
	return int(q.size)
}

// IsEmpty 报告 Len 当前是否为零。并发使用仅供参考。
func (q *MPMC[T]) IsEmpty() bool {
	return q.Len() == 0
}

// IsClosed 报告是否已调用过 Close。
func (q *MPMC[T]) IsClosed() bool {
	return q.state.v.Load()&closedBit != 0
}

// Cap 返回可用容量，即请求容量向上取到的 2 的幂。
func (q *MPMC[T]) Cap() int {
	return int(q.size)
}

// String 报告队列的容量形态与当前占用估计。
func (q *MPMC[T]) String() string {
	return fmt.Sprintf("MPMC{capacity: %d, len: %d, closed: %t}", q.size, q.Len(), q.IsClosed())
}

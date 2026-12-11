package queue

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// benchmarkMPMCRoundtrip 让固定数量的元素从生产者流向消费者，并报告吞吐。
// 生产者写完后调用 Close；消费者一直抽干到收到终止态 ErrQueueClosed，
// 因此被测循环也如实带上了真实负载里的关闭握手成本。
//
// 计数使用各 goroutine 的本地值、结束时汇总一次：如果每个元素都去动一个共享原子变量，
// 测到的就是那条 cache line，而不是队列。
func benchmarkMPMCRoundtrip(b *testing.B, producers, consumers int) {
	const itemsPerProducer = 100_000

	b.SetBytes(int64(itemsPerProducer * producers))
	b.ResetTimer()
	for b.Loop() {
		q := NewMPMC[int64](1024)

		var pwg, cwg sync.WaitGroup

		for p := 0; p < producers; p++ {
			pwg.Add(1)
			go func(base int64) {
				defer pwg.Done()
				for i := int64(0); i < itemsPerProducer; i++ {
					for q.Enqueue(base+i) != nil {
						runtime.Gosched()
					}
				}
			}(int64(p) * itemsPerProducer)
		}

		var got atomic.Int64
		for c := 0; c < consumers; c++ {
			cwg.Add(1)
			go func() {
				defer cwg.Done()
				local := int64(0)
				for {
					if _, err := q.Dequeue(); err != nil {
						if err == ErrQueueClosed {
							break
						}
						runtime.Gosched()
						continue
					}
					local++
				}
				got.Add(local)
			}()
		}

		// 等所有生产者结束后再 Close，让消费者走“已排空且已关闭”这条路径，
		// 而不是流量进行中的那条。
		pwg.Wait()
		q.Close()
		cwg.Wait()

		if want := int64(itemsPerProducer * producers); got.Load() != want {
			b.Fatalf("delivered %d items, want %d", got.Load(), want)
		}
	}
}

func BenchmarkMPMC1P1C(b *testing.B)   { benchmarkMPMCRoundtrip(b, 1, 1) }
func BenchmarkMPMC4P4C(b *testing.B)   { benchmarkMPMCRoundtrip(b, 4, 4) }
func BenchmarkMPMC8P8C(b *testing.B)   { benchmarkMPMCRoundtrip(b, 8, 8) }
func BenchmarkMPMC16P16C(b *testing.B) { benchmarkMPMCRoundtrip(b, 16, 16) }

// BenchmarkMPMCSequential 单独衡量两次位置 CAS 加序号存储的单线程成本，
// 也就是任何加锁队列在考虑竞争之前都必须支付的底线。
func BenchmarkMPMCSequential(b *testing.B) {
	q := NewMPMC[int64](1024)

	b.SetBytes(8)
	b.ResetTimer()
	for b.Loop() {
		if err := q.Enqueue(1); err != nil {
			b.Fatal(err)
		}
		if _, err := q.Dequeue(); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkMPMCProducerToken 只测注册字段本身：enterProducer 的一次 FetchAdd 加上
// leaveProducer 的对应递减。这正是每次 Enqueue 为“关闭时排空”语义付出的代价，
// 也是决定是否改用 channel 式 Close 时应参照的数字。
func BenchmarkMPMCProducerToken(b *testing.B) {
	q := NewMPMC[int64](8)

	b.ResetTimer()
	for b.Loop() {
		q.enterProducer()
		q.leaveProducer()
	}
}

func BenchmarkMPMCProducerTokenParallel(b *testing.B) {
	q := NewMPMC[int64](8)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			q.enterProducer()
			q.leaveProducer()
		}
	})
}

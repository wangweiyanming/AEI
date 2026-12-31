package redis

import (
	"context"
	"os"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	cache "github.com/aei/aei/internal/storage/cache/contract"
)

// benchCache 建立基准测试用的后端。
//
// 默认用进程内 miniredis——结果反映"客户端 + 本实现"的开销，不含网络往返，
// 因此**可复现、可进 CI**。要测真实 Redis（含网络与服务端开销）时设
// AEI_BENCH_REDIS_ADDR 指向一个真实实例，例如：
//
//	AEI_BENCH_REDIS_ADDR=127.0.0.1:6379 go test ./internal/storage/cache/impl/redis -bench=. -benchtime=5s
func benchCache(b *testing.B) *Cache {
	b.Helper()
	addr := os.Getenv("AEI_BENCH_REDIS_ADDR")
	backend := "miniredis"
	if addr == "" {
		srv, err := miniredis.Run()
		if err != nil {
			b.Fatalf("启动 miniredis 失败：%v", err)
		}
		b.Cleanup(srv.Close)
		addr = srv.Addr()
	} else {
		backend = "redis(" + addr + ")"
	}
	c, err := Open(Options{Addr: addr}, nil)
	if err != nil {
		b.Fatalf("连接失败：%v", err)
	}
	b.Cleanup(func() { _ = c.Close() })
	b.Logf("后端：%s", backend)
	return c
}

func seed(b *testing.B, c *Cache, n int) {
	b.Helper()
	ctx := context.Background()
	for i := 0; i < n; i++ {
		req := cache.SetRequest{Key: "aei:bench:" + strconv.Itoa(i), Value: []byte("payload-" + strconv.Itoa(i)), TTL: time.Hour}
		if err := c.Set(ctx, req); err != nil {
			b.Fatalf("预热写入失败：%v", err)
		}
	}
}

func BenchmarkRedisSet(b *testing.B) {
	c := benchCache(b)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := cache.SetRequest{Key: "aei:bench:" + strconv.Itoa(i%4096), Value: []byte("v"), TTL: time.Minute}
		if err := c.Set(ctx, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRedisGetHit(b *testing.B) {
	c := benchCache(b)
	seed(b, c, 4096)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.Get(ctx, cache.GetRequest{Key: "aei:bench:" + strconv.Itoa(i%4096)}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRedisGetMiss(b *testing.B) {
	c := benchCache(b)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.Get(ctx, cache.GetRequest{Key: "aei:bench:miss:" + strconv.Itoa(i)}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRedisIncr(b *testing.B) {
	c := benchCache(b)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.Incr(ctx, cache.IncrRequest{Key: "aei:bench:rl", Window: time.Minute, Limit: 0}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRedisAcquireRelease(b *testing.B) {
	c := benchCache(b)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		lease, err := c.Acquire(ctx, cache.AcquireRequest{Key: "aei:bench:lock", Owner: "bench", TTL: time.Minute})
		if err != nil {
			b.Fatal(err)
		}
		if err := c.Release(ctx, cache.ReleaseRequest{Key: "aei:bench:lock", Token: lease.Token}); err != nil {
			b.Fatal(err)
		}
	}
}

// batchSize 是按批测量的批内操作数。
//
// 为什么按批测量：本机（Windows/amd64）time.Now() 的实际粒度约 1ms，
// 单次操作的耗时远小于一个时钟滴答，逐次采样会得到大量 0 与整毫秒的锯齿分布，
// 分位数完全失真（实测 2000 次连续采样中非零增量为 0 个）。因此这里改为
// 「一次记时、批内跑 batchSize 次、总耗时 / batchSize」得到批均值，再对批均值取分位。
// 这样给出的是**稳态平均延迟的分布**，而非单次尾延迟——单次尾延迟需要在
// 时钟粒度足够的平台上另行测量（Linux 上可用逐次采样版本）。
const batchSize = 64

// BenchmarkRedisLatency 报告读取延迟分布（p50 / p95 / p99，单位微秒）——
// B0-③ 要求的 P99 验证点。阈值本身不作断言（不同机器、不同后端的绝对值不可比），
// 只把分布打进基准输出，供选型复核与回归比对。
//
// 读法提示（重要）：
//  1. 默认后端是进程内 miniredis，它仍监听 127.0.0.1 走 TCP，
//     因此测到的延迟**主要是本机回环往返**，不是服务端耗时；
//  2. 数值是**批均值**的分位（每批 batchSize 次），不是单次操作尾延迟；
//  3. 要测真实 Redis 的端到端延迟，设 AEI_BENCH_REDIS_ADDR 再跑一次。
func BenchmarkRedisLatency(b *testing.B) {
	const keys = 4096
	c := benchCache(b)
	seed(b, c, keys)
	ctx := context.Background()

	// 先跑一批预热，避免首批把连接建立与 JIT/分支预测的成本算进来。
	for i := 0; i < batchSize; i++ {
		if _, err := c.Get(ctx, cache.GetRequest{Key: "aei:bench:" + strconv.Itoa(i%keys)}); err != nil {
			b.Fatal(err)
		}
	}

	batches := b.N / batchSize
	if batches < 1 {
		batches = 1
	}
	means := make([]float64, 0, batches)

	b.ResetTimer()
	for bi := 0; bi < batches; bi++ {
		start := time.Now()
		for k := 0; k < batchSize; k++ {
			idx := (bi*batchSize + k) % keys
			if _, err := c.Get(ctx, cache.GetRequest{Key: "aei:bench:" + strconv.Itoa(idx)}); err != nil {
				b.Fatal(err)
			}
		}
		elapsed := time.Since(start).Nanoseconds()
		means = append(means, float64(elapsed)/float64(batchSize)/1e3) // ns/op → µs/op
	}
	b.StopTimer()

	sort.Float64s(means)
	b.ReportMetric(percentile(means, 50), "p50_us")
	b.ReportMetric(percentile(means, 95), "p95_us")
	b.ReportMetric(percentile(means, 99), "p99_us")
	b.ReportMetric(percentile(means, 100), "max_us")
	b.ReportMetric(float64(len(means)), "batches")
	b.ReportMetric(float64(batchSize), "batch_size")
}

func percentile(sorted []float64, p int) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if p >= 100 {
		return sorted[len(sorted)-1]
	}
	idx := len(sorted) * p / 100
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

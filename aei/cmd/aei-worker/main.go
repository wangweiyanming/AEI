// Command aei-worker 是异步任务进程。
//
// 职责：消费异步队列中的重试类任务（审计补写、决策链 WAL 补写、通知重试等）。
// 骨架阶段只落地进程骨架与健康检查，真正的消费者在各层组件接入后注册。
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aei/aei/internal/platform/health"
)

// Version 由构建注入；裸构建时的缺省版本。
var Version = "1.0.0"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "aei-worker: "+err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	fmt.Printf("aei-worker %s 启动；等待消费者注册（异步重试任务）\n", Version)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			fmt.Println("aei-worker 退出")
			return nil
		case <-ticker.C:
			rep := health.Aggregate("aei-worker",
				health.Check{Name: "queue", Status: health.Healthy, Detail: "无待处理任务（消费者未注册）"})
			fmt.Printf("[%s] health=%s %s\n", time.Now().UTC().Format(time.RFC3339), rep.Status, rep.Reason)
		}
	}
}

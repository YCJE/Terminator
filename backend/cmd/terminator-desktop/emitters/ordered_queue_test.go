package emitters

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// 顺序与完整性：严格按入队顺序交付全部事件（对应旧 EventProcessor.Emit 的 go 派发乱序问题）。
func TestEventQueuePreservesStrictFIFOOrder(t *testing.T) {
	const total = 5000
	var (
		mu  sync.Mutex
		got []string
	)
	q := newEventQueue(func(name string, data any) {
		mu.Lock()
		got = append(got, fmt.Sprintf("%s:%d", name, data.(int)))
		mu.Unlock()
	})

	for i := 0; i < total; i++ {
		q.enqueue("ssh:data", i)
	}

	mu.Lock()
	deadline := time.Now().Add(5 * time.Second)
	for len(got) < total && time.Now().Before(deadline) {
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
	}
	mu.Unlock()

	if len(got) != total {
		t.Fatalf("收到 %d 条事件，期望 %d", len(got), total)
	}
	for i := 0; i < total; i++ {
		want := fmt.Sprintf("ssh:data:%d", i)
		if got[i] != want {
			t.Fatalf("第 %d 条事件 = %s，期望 %s", i, got[i], want)
		}
	}
}

// 非阻塞入队：即使消费端（主线程 InvokeSync）暂时卡住，入队也绝不阻塞，
// 避免主线程触发事件与 worker 等待主线程之间形成 AB-BA 死锁。
func TestEventQueueEnqueueNeverBlocksOnSlowConsumer(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	q := newEventQueue(func(string, any) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
	})
	defer close(release)

	q.enqueue("block", 0)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 未开始消费首条事件")
	}

	done := make(chan struct{})
	go func() {
		for i := 0; i < 20000; i++ {
			q.enqueue("ssh:data", i)
		}
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("消费端阻塞时 enqueue 被卡住，可能引发主线程死锁")
	}
}

// 容错：某条事件发送 panic 不能杀死 worker，后续事件仍须继续派发。
func TestEventQueueSurvivesSenderPanic(t *testing.T) {
	var (
		mu  sync.Mutex
		ids []int
	)
	q := newEventQueue(func(_ string, data any) {
		v := data.(int)
		if v == 0 {
			panic("模拟窗口异常")
		}
		mu.Lock()
		ids = append(ids, v)
		mu.Unlock()
	})

	for i := 0; i < 10; i++ {
		q.enqueue("ev", i)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(ids)
		mu.Unlock()
		if n == 9 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ids) != 9 {
		t.Fatalf("panic 后仅收到 %d 条事件，期望 9 条: %v", len(ids), ids)
	}
	for i, v := range ids {
		if v != i+1 {
			t.Fatalf("ids[%d] = %d，期望 %d", i, v, i+1)
		}
	}
}

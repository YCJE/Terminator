package emitters

import (
	"sync"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// eventQueue 以单消费者 FIFO 顺序串行派发事件。
//
// 背景（已核实 Wails v3 alpha.78 源码）：
// app.Event.Emit 走 EventProcessor.Emit，每次调用都执行 `go dispatchEventToWindows(...)`。
// 一方面每次 Emit 新建 goroutine，前一个 goroutine 尚未调度时后一个可能已经执行完
// `window.DispatchWailsEvent`（ExecJS → InvokeSync），导致终端先收到 ssh:closed 再收到
// 最后的 ssh:data、或后输出的字符先上屏；另一方面当前端执行 JS 变慢或窗口挂起时，
// 每次 Emit 都堆积一个新的阻塞 goroutine（外加一份 payload），造成无界内存膨胀。
//
// 这里用互斥锁 + Cond 维护内存队列并由单个 worker 串行调用 send：
//   - 严格保持入队顺序（data → closed、progress → complete 不会颠倒）；
//   - enqueue 只持有极短的互斥锁，绝不因队列积压阻塞调用方（因此即使主线程调用 Emit
//     也不会与 worker 正在执行的 InvokeSync 形成 AB-BA 死锁）；
//   - 队列积压时只保留数据切片本身，不再为每个事件额外创建 goroutine 与闭包。
//
// 注：后端没有任何 app.Event.On 的 Go 侧监听器，事件统一发往窗口即可。
type eventQueue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	items []queuedEvent
	head  int
	send  func(name string, data any)
}

type queuedEvent struct {
	name string
	data any
}

func newEventQueue(send func(name string, data any)) *eventQueue {
	q := &eventQueue{
		send: send,
	}
	q.cond = sync.NewCond(&q.mu)
	go q.run()
	return q
}

func newWailsEventQueue(app *application.App) *eventQueue {
	return newEventQueue(func(name string, data any) {
		// GetAll 在内部快照窗口列表并立即释放 windowsLock，不持锁跨 InvokeSync，
		// 与 Wails 自带 EventIPCTransport 的窗口投递语义一致。
		for _, w := range app.Window.GetAll() {
			if w == nil {
				continue
			}
			w.DispatchWailsEvent(&application.CustomEvent{
				Name: name,
				Data: data,
			})
		}
	})
}

func (q *eventQueue) enqueue(name string, data any) {
	q.mu.Lock()
	q.items = append(q.items, queuedEvent{name: name, data: data})
	q.cond.Signal()
	q.mu.Unlock()
}

func (q *eventQueue) run() {
	for {
		q.mu.Lock()
		for q.head >= len(q.items) {
			q.cond.Wait()
		}
		item := q.items[q.head]
		// 清掉已消费槽位引用，避免底层数组一直钉住大 payload 无法 GC。
		q.items[q.head] = queuedEvent{}
		q.head++
		if q.head >= 256 && q.head*2 >= len(q.items) {
			rem := len(q.items) - q.head
			copy(q.items, q.items[q.head:])
			for i := q.head; i < len(q.items); i++ {
				q.items[i] = queuedEvent{}
			}
			q.items = q.items[:rem]
			q.head = 0
		}
		q.mu.Unlock()

		q.dispatchSafe(item)
	}
}

func (q *eventQueue) dispatchSafe(item queuedEvent) {
	// 单条事件发送 panic 不能杀掉整个 worker，否则后续所有终端/传输事件会永久静默丢失。
	defer func() { _ = recover() }()
	q.send(item.name, item.data)
}

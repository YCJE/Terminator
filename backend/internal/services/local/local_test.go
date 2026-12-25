package local

import (
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type recordingEmitter struct {
	mu     sync.Mutex
	data   strings.Builder
	closed chan struct{}
}

func (e *recordingEmitter) EmitData(_ string, data []byte) {
	e.mu.Lock()
	e.data.Write(data)
	e.mu.Unlock()
}

func (e *recordingEmitter) EmitClosed(_ string) {
	select {
	case <-e.closed:
	default:
		close(e.closed)
	}
}

func (e *recordingEmitter) output() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.data.String()
}

// shell 主进程退出前的最后一行输出不能因为 cmd.Wait 抢先 teardown 而丢失。
func TestLocalShellExitPreservesTailOutput(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("本用例验证 cmd.exe 连续 echo+exit 的尾包排空")
	}

	emitter := &recordingEmitter{closed: make(chan struct{})}
	svc := NewLocalShellService(emitter)
	defer svc.CloseAll()

	const sid = "local-tail-test"
	if err := svc.Start(sid, "cmd.exe"); err != nil {
		t.Fatalf("启动本地 shell 失败: %v", err)
	}

	// 等 shell 启动后再发送命令，避免命令落在初始化之前被吞
	time.Sleep(400 * time.Millisecond)
	const marker = "__TAIL_MARKER_98765__"
	if err := svc.Input(sid, "echo "+marker+" & exit\r\n"); err != nil {
		t.Fatalf("发送命令失败: %v", err)
	}

	select {
	case <-emitter.closed:
	case <-time.After(5 * time.Second):
		t.Fatalf("本地 shell 未在预期时间内关闭；已收到输出：%q", emitter.output())
	}

	if !strings.Contains(emitter.output(), marker) {
		t.Fatalf("本地 shell 退出丢失了末尾输出标记 %s；实际收到：%q", marker, emitter.output())
	}
}

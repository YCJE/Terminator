package floating

import (
	"sync"
	"testing"
)

func TestMarkWindowClosedOwnershipAndIdempotency(t *testing.T) {
	var (
		mu         sync.Mutex
		disconnect []string
		localClose []string
	)
	s := &Service{
		sshDisconnect: func(id string) {
			mu.Lock()
			disconnect = append(disconnect, id)
			mu.Unlock()
		},
		localClose: func(id string) {
			mu.Lock()
			localClose = append(localClose, id)
			mu.Unlock()
		},
		windows: make(map[string]*windowRecord),
	}

	// 1. 未登记过（owned=false，如重复会话被拒绝而关闭的窗口）不得断开共享会话
	unowned := &windowRecord{payload: Payload{SessionID: "shared", Kind: "ssh"}}
	s.markWindowClosed("tok-unowned", unowned)
	if len(disconnect) != 0 {
		t.Fatalf("未拥有的窗口关闭不应断开共享会话，实际断开 %v", disconnect)
	}
	if !unowned.closed {
		t.Fatal("关闭回调应记录 closed=true")
	}

	// 2. 正常登记（owned=true）的窗口关闭一次即断开一次，重复回调不重复断开、并从 map 移除
	rec := &windowRecord{payload: Payload{SessionID: "s1", Kind: "ssh"}}
	rec.owned = true
	s.windows["tok1"] = rec
	s.markWindowClosed("tok1", rec)
	s.markWindowClosed("tok1", rec)
	if len(disconnect) != 1 || disconnect[0] != "s1" {
		t.Fatalf("已拥有的窗口应恰好断开一次，实际 %v", disconnect)
	}
	if _, ok := s.windows["tok1"]; ok {
		t.Fatal("窗口关闭后 s.windows 记录应被移除，避免残留配置并永久占用会话")
	}

	// 3. keepAlive=true（已 DockBack 交还主窗口）不断开连接，但记录仍须清理
	dockRec := &windowRecord{payload: Payload{SessionID: "s2", Kind: "ssh"}, keepAlive: true, owned: true}
	s.windows["tok2"] = dockRec
	s.markWindowClosed("tok2", dockRec)
	if len(disconnect) != 1 {
		t.Fatalf("keepAlive 窗口不应断开 SSH 会话，实际断开 %v", disconnect)
	}
	if _, ok := s.windows["tok2"]; ok {
		t.Fatal("keepAlive 窗口关闭后同样应从 map 移除")
	}

	// 4. 本地终端会话走 localClose
	lrec := &windowRecord{payload: Payload{SessionID: "loc1", Kind: "local"}, owned: true}
	s.windows["tok3"] = lrec
	s.markWindowClosed("tok3", lrec)
	if len(localClose) != 1 || localClose[0] != "loc1" {
		t.Fatalf("本地浮动窗口关闭应调用 localClose，实际 %v", localClose)
	}
}

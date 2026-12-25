package blob

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"terminator-desktop/backend/internal/dbgen"
	"terminator-desktop/backend/internal/migration"
	"terminator-desktop/backend/internal/vault"
)

// 历史客户端写入的条目没有 type 字段，必须按内容特征推断类型，
// 否则仍能解密的主机会在所有列表中消失。
func TestInferLegacyType(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want ItemType
	}{
		{
			name: "旧客户端的真实 host 载荷",
			raw:  `{"port":22,"username":"root","host":"127.0.0.1","name":"test-host","id":"1e3a4d78"}`,
			want: TypeHost,
		},
		{"密钥", `{"name":"k","privateKey":"-----BEGIN OPENSSH PRIVATE KEY-----"}`, TypeKey},
		{"片段", `{"name":"s","command":"tail -f app.log"}`, TypeSnippet},
		{"无法识别", `{"name":"unknown"}`, ""},
		{"非法 JSON", `{`, ""},
	}
	for _, tc := range cases {
		if got := inferLegacyType([]byte(tc.raw)); got != tc.want {
			t.Errorf("%s: inferLegacyType() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// saveItem / deleteItem 必须持有共享数据写入门闩的读锁：擦除数据/备份导入持写锁期间，
// 并发条目保存必须等待，不得在清库事务提交后又插入旧密文。
func TestSaveAndDeleteRespectSharedDataGate(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := migration.RunMigrations(db); err != nil {
		t.Fatalf("迁移失败: %v", err)
	}

	v := vault.New()
	v.Unlock(make([]byte, 32), make([]byte, 32))

	gate := &sync.RWMutex{}
	q := dbgen.New(db)
	svc := NewHostService(q, v)
	svc.SetDataGate(gate)

	gate.Lock()
	saveDone := make(chan error, 1)
	go func() {
		_, err := svc.Save(ctx, Host{Name: "h1", Host: "127.0.0.1", Port: 22, Username: "root"})
		saveDone <- err
	}()

	select {
	case <-saveDone:
		gate.Unlock()
		t.Fatal("持有 dataGate 写锁期间 Save 不应完成")
	case <-time.After(120 * time.Millisecond):
		// 预期阻塞等待门闩
	}
	gate.Unlock()

	select {
	case err := <-saveDone:
		if err != nil {
			t.Fatalf("释放门闩后 Save 应成功: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("释放门闩后 Save 仍未完成")
	}

	// Delete 同样受 dataGate 约束
	gate.Lock()
	delDone := make(chan error, 1)
	go func() { delDone <- svc.Delete(ctx, "nonexistent-or-first") }()
	select {
	case <-delDone:
		gate.Unlock()
		t.Fatal("持有 dataGate 写锁期间 Delete 不应完成")
	case <-time.After(120 * time.Millisecond):
	}
	gate.Unlock()
	select {
	case <-delDone:
	case <-time.After(3 * time.Second):
		t.Fatal("释放门闩后 Delete 仍未完成")
	}
}

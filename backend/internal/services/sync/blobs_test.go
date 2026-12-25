package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"terminator-desktop/backend/internal/api"
	"terminator-desktop/backend/internal/dbgen"
	"terminator-desktop/backend/internal/migration"
	"terminator-desktop/backend/internal/timeutil"
	"terminator-desktop/backend/internal/vault"
)

// newTestDB 创建带完整迁移的内存数据库。
// 内存数据库按连接隔离，限制为单连接以保证迁移建表与后续查询命中同一个库。
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("打开内存数据库失败: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	if err := migration.RunMigrations(db); err != nil {
		t.Fatalf("执行迁移失败: %v", err)
	}
	return db
}

func newTestQueries(t *testing.T) *dbgen.Queries {
	return dbgen.New(newTestDB(t))
}

func getBlob(t *testing.T, q *dbgen.Queries, id string) dbgen.EncryptedBlob {
	t.Helper()
	blobs, err := q.GetActiveBlobs(context.Background())
	if err != nil {
		t.Fatalf("查询 blob 失败: %v", err)
	}
	for _, b := range blobs {
		if b.ID == id {
			return b
		}
	}
	t.Fatalf("未找到 blob %q", id)
	return dbgen.EncryptedBlob{}
}

// UpsertBlobIfNewer 必须仅在服务端副本严格更新时才覆盖本地。
// 若旧副本能覆盖本地新编辑，该编辑会因时间戳回退到同步游标之前而永久丢失。
func TestUpsertBlobIfNewerKeepsLocalWhenRemoteOlder(t *testing.T) {
	ctx := context.Background()
	q := newTestQueries(t)

	const id = "blob-1"
	if err := q.UpsertBlob(ctx, dbgen.UpsertBlobParams{
		ID:        id,
		Blob:      "local-new",
		UpdatedAt: "2026-07-05T09:17:38.000000000Z",
	}); err != nil {
		t.Fatalf("写入本地新副本失败: %v", err)
	}

	// 来自另一台设备的旧副本：不得覆盖本地
	if err := q.UpsertBlobIfNewer(ctx, dbgen.UpsertBlobIfNewerParams{
		ID:        id,
		Blob:      "remote-old",
		UpdatedAt: "2026-07-05T09:17:37.000000000Z",
	}); err != nil {
		t.Fatalf("条件 upsert 失败: %v", err)
	}
	if got := getBlob(t, q, id); got.Blob != "local-new" {
		t.Errorf("旧副本覆盖了本地新副本: blob=%q", got.Blob)
	}
}

// 时间戳相同时保留本地，避免多端在同一时刻写入导致互相覆盖。
func TestUpsertBlobIfNewerKeepsLocalWhenEqual(t *testing.T) {
	ctx := context.Background()
	q := newTestQueries(t)

	const id = "blob-eq"
	const ts = "2026-07-05T09:17:38.000000000Z"
	if err := q.UpsertBlob(ctx, dbgen.UpsertBlobParams{ID: id, Blob: "local", UpdatedAt: ts}); err != nil {
		t.Fatalf("写入本地副本失败: %v", err)
	}
	if err := q.UpsertBlobIfNewer(ctx, dbgen.UpsertBlobIfNewerParams{ID: id, Blob: "remote", UpdatedAt: ts}); err != nil {
		t.Fatalf("条件 upsert 失败: %v", err)
	}
	if got := getBlob(t, q, id); got.Blob != "local" {
		t.Errorf("同时间戳时本地副本被覆盖: blob=%q", got.Blob)
	}
}

// 服务端副本更新时必须覆盖本地，否则永远拿不到其他设备的改动。
func TestUpsertBlobIfNewerOverwritesWhenRemoteNewer(t *testing.T) {
	ctx := context.Background()
	q := newTestQueries(t)

	const id = "blob-2"
	if err := q.UpsertBlob(ctx, dbgen.UpsertBlobParams{
		ID:        id,
		Blob:      "local-old",
		UpdatedAt: "2026-07-05T09:17:37.000000000Z",
	}); err != nil {
		t.Fatalf("写入本地副本失败: %v", err)
	}
	if err := q.UpsertBlobIfNewer(ctx, dbgen.UpsertBlobIfNewerParams{
		ID:        id,
		Blob:      "remote-new",
		UpdatedAt: "2026-07-05T09:17:39.000000000Z",
	}); err != nil {
		t.Fatalf("条件 upsert 失败: %v", err)
	}
	if got := getBlob(t, q, id); got.Blob != "remote-new" {
		t.Errorf("更新的服务端副本未覆盖本地: blob=%q", got.Blob)
	}
}

// 无冲突时应正常插入新行，不受 DO UPDATE 的 WHERE 子句影响。
func TestUpsertBlobIfNewerInsertsNewRow(t *testing.T) {
	ctx := context.Background()
	q := newTestQueries(t)

	if err := q.UpsertBlobIfNewer(ctx, dbgen.UpsertBlobIfNewerParams{
		ID:        "blob-new",
		Blob:      "fresh",
		UpdatedAt: "2026-07-05T09:17:37.000000000Z",
	}); err != nil {
		t.Fatalf("条件 upsert 插入失败: %v", err)
	}
	if got := getBlob(t, q, "blob-new"); got.Blob != "fresh" {
		t.Errorf("新记录未插入: blob=%q", got.Blob)
	}
}

// 定长时间戳的字典序必须与时间序一致，这是 GetBlobsSince 文本比较的前提。
func TestGetBlobsSinceUsesLexicographicBound(t *testing.T) {
	ctx := context.Background()
	q := newTestQueries(t)

	rows := []struct {
		id string
		ts string
	}{
		{"b-early", "2026-07-05T09:17:37.000000000Z"},
		{"b-bound", "2026-07-05T09:17:38.000000000Z"},
		{"b-late", "2026-07-05T09:17:39.000000000Z"},
	}
	for _, r := range rows {
		if err := q.UpsertBlob(ctx, dbgen.UpsertBlobParams{ID: r.id, Blob: r.id, UpdatedAt: r.ts}); err != nil {
			t.Fatalf("写入 %s 失败: %v", r.id, err)
		}
	}

	got, err := q.GetBlobsSince(ctx, "2026-07-05T09:17:38.000000000Z")
	if err != nil {
		t.Fatalf("GetBlobsSince 失败: %v", err)
	}
	if len(got) != 1 || got[0].ID != "b-late" {
		t.Errorf("增量查询边界错误: %+v", got)
	}
}

// 冲突解决写回的时间戳必须严格晚于双方快照：否则服务端按「较新者生效」
// 合并时仍会保留较新的旧副本，用户的选择在下一轮同步被覆盖回去。
func TestConflictResolutionTimeStrictlyNewer(t *testing.T) {
	future := timeutil.Format(time.Now().Add(time.Hour))
	got := conflictResolutionTime("", future)
	gotTime, err := timeutil.Parse(got)
	if err != nil {
		t.Fatalf("解析结果时间戳失败: %v", err)
	}
	remote, err := timeutil.Parse(future)
	if err != nil {
		t.Fatalf("解析远端时间戳失败: %v", err)
	}
	if !gotTime.After(remote) {
		t.Errorf("写回时间 %s 未严格晚于远端 %s", got, future)
	}

	// 两端都是过去时间时，结果至少晚于较新的那一端
	past := timeutil.Format(time.Now().Add(-time.Hour))
	got = conflictResolutionTime(past, past)
	gotTime, err = timeutil.Parse(got)
	if err != nil {
		t.Fatalf("解析结果时间戳失败: %v", err)
	}
	pastTime, err := timeutil.Parse(past)
	if err != nil {
		t.Fatalf("解析过去时间戳失败: %v", err)
	}
	if !gotTime.After(pastTime) {
		t.Errorf("写回时间 %s 未严格晚于快照 %s", got, past)
	}

	// 非法时间戳不应让结果失控：回退到当前时间
	got = conflictResolutionTime("not-a-time", "")
	gotTime, err = timeutil.Parse(got)
	if err != nil {
		t.Fatalf("解析回退时间戳失败: %v", err)
	}
	if time.Since(gotTime) > time.Minute {
		t.Errorf("非法输入时未回退到当前时间: %s", got)
	}
}

type noopSyncEmitter struct{}

func (noopSyncEmitter) EmitStatus(SyncStatus)   {}
func (noopSyncEmitter) EmitUpdatesAvailable()   {}
func (noopSyncEmitter) EmitSyncError(err error) {}

// 服务器时钟大幅领先本地时，进程重启后的首轮同步必须把重启前尚未推送的本地修改推上去
// （旧逻辑按服务器游标回退 2 秒取下界，会永久漏掉这些本地修改）。
func TestFirstSyncAfterRestartPushesLocalChangesOlderThanServerCursor(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	q := dbgen.New(db)

	pushedIDsCh := make(chan []string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/login":
			_ = json.NewEncoder(w).Encode(api.AuthResponse{AccessToken: "access-tok"})
		case "/sync":
			var req api.SyncRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			ids := make([]string, 0, len(req.Blobs))
			for _, b := range req.Blobs {
				ids = append(ids, b.ID)
			}
			pushedIDsCh <- ids
			_ = json.NewEncoder(w).Encode(api.SyncResponse{
				Blobs:    []api.EncryptedBlob{},
				SyncTime: api.Timestamp(time.Now().UTC()),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// 服务端游标比本地当前时间晚 10 分钟（服务器时钟快）
	serverCursor := timeutil.Format(time.Now().Add(10 * time.Minute))
	if err := q.CreateUser(ctx, dbgen.CreateUserParams{
		ID:                 "u1",
		Username:           "alice",
		KeySalt:            "salt",
		AuthSalt:           sql.NullString{String: "auth-salt", Valid: true},
		EncryptedMasterKey: "emk",
		ServerUrl:          sql.NullString{String: srv.URL, Valid: true},
		LastSyncTime:       sql.NullString{String: serverCursor, Valid: true},
	}); err != nil {
		t.Fatalf("创建用户失败: %v", err)
	}

	// 本地条目是 1 分钟前修改的：早于服务器游标，也早于本地 now-2s
	localUpdatedAt := timeutil.Format(time.Now().Add(-time.Minute))
	if err := q.UpsertBlob(ctx, dbgen.UpsertBlobParams{
		ID: "local-unsynced-blob", Blob: "cipher-text", UpdatedAt: localUpdatedAt, IsDeleted: false,
	}); err != nil {
		t.Fatalf("写入本地条目失败: %v", err)
	}

	v := vault.New()
	v.Unlock(make([]byte, 32), make([]byte, 32))
	svc := NewSyncService(q, db, api.NewClient(), v, noopSyncEmitter{}, nil, nil)

	if err := svc.Sync(ctx); err != nil {
		t.Fatalf("首轮同步失败: %v", err)
	}

	select {
	case ids := <-pushedIDsCh:
		found := false
		for _, id := range ids {
			if id == "local-unsynced-blob" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("首轮同步漏推了早于服务器游标的本地修改，上传 IDs = %v", ids)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("服务端未收到 /sync 请求")
	}
}

// 若在 HTTP 登录请求在途期间保险库被锁定（例如用户点了锁屏），Authenticate 返回后绝不能把新 Token 写回内存。
func TestSyncAuthenticateDoesNotSetTokenIfVaultLockedInFlight(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	q := dbgen.New(db)

	v := vault.New()
	v.Unlock(make([]byte, 32), make([]byte, 32))
	client := api.NewClient()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 模拟响应返回途中用户锁屏：vault 已锁定
		v.Lock()
		_ = json.NewEncoder(w).Encode(api.AuthResponse{AccessToken: "should-not-be-kept"})
	}))
	defer srv.Close()

	if err := q.CreateUser(ctx, dbgen.CreateUserParams{
		ID:                 "u1",
		Username:           "alice",
		KeySalt:            "salt",
		AuthSalt:           sql.NullString{String: "auth-salt", Valid: true},
		EncryptedMasterKey: "emk",
		ServerUrl:          sql.NullString{String: srv.URL, Valid: true},
	}); err != nil {
		t.Fatal(err)
	}

	svc := NewSyncService(q, db, client, v, noopSyncEmitter{}, nil, nil)
	err := svc.Authenticate(ctx)
	if err != ErrUnauthenticated {
		t.Fatalf("锁库后应返回 ErrUnauthenticated，实际 %v", err)
	}
	// 通过一次受保护请求验证内存 token 未残留：若 SetToken 执行过，则服务端会收到 Bearer；
	// 这里直接复用登录测试校验逻辑——发一次请求看是否带 Authorization 头。
	var gotAuth string
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(api.AuthResponse{AccessToken: "x"})
	}))
	defer srv2.Close()
	_, _ = client.Login(ctx, srv2.URL, &api.LoginRequest{Username: "a", LoginKey: "b"})
	if gotAuth != "" {
		t.Fatalf("锁库后内存中不应残留 AccessToken，实际后续请求携带 %q", gotAuth)
	}
}

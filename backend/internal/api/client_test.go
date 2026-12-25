package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient() *Client {
	c := NewClient()
	c.retryBackoff = time.Millisecond // 测试中不真实等待
	return c
}

func TestRetryOnServerErrorThenSuccess(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(AuthResponse{AccessToken: "tok"})
	}))
	defer srv.Close()

	res, err := newTestClient().Login(context.Background(), srv.URL, &LoginRequest{Username: "u", LoginKey: "k"})
	if err != nil {
		t.Fatalf("期望重试后成功，实际错误: %v", err)
	}
	if res.AccessToken != "tok" {
		t.Fatalf("AccessToken = %q, want tok", res.AccessToken)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("调用次数 = %d, want 3", got)
	}
}

func TestRetryExhaustsAndReturnsError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	_, err := newTestClient().Sync(context.Background(), srv.URL, &SyncRequest{})
	if err == nil {
		t.Fatal("期望最终失败")
	}
	if got := atomic.LoadInt32(&calls); got != maxAttempts {
		t.Fatalf("调用次数 = %d, want %d", got, maxAttempts)
	}
}

func TestNoRetryOnClientError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(ErrorResponse{
			Errors: []ErrorDetail{{Code: "unauthorized", Message: "bad key"}},
		})
	}))
	defer srv.Close()

	_, err := newTestClient().Login(context.Background(), srv.URL, &LoginRequest{Username: "u", LoginKey: "k"})
	if err == nil {
		t.Fatal("期望返回 401 错误")
	}

	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("期望 APIError 401，实际 %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("401 不应重试，调用次数 = %d, want 1", got)
	}
}

// Register 非幂等，必须只请求一次，避免响应丢失时重复创建账号
func TestRegisterDoesNotRetry(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, _ = newTestClient().Register(context.Background(), srv.URL, &RegisterRequest{Username: "u"})
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("Register 不应重试，调用次数 = %d, want 1", got)
	}
}

// 重试期间上下文取消应立即返回，而不是继续等待退避
func TestRetryStopsOnContextCancel(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	c := NewClient()
	c.retryBackoff = 50 * time.Millisecond

	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	_, err := c.Sync(ctx, srv.URL, &SyncRequest{})
	if err == nil {
		t.Fatal("期望上下文取消后返回错误")
	}
	if got := atomic.LoadInt32(&calls); got > 2 {
		t.Fatalf("取消后不应继续重试，调用次数 = %d", got)
	}
}

// 同一逻辑请求的重试必须沿用首次固定的 token：中途全局 token 被切换服务器更新时，
// 发往旧服务器的重试不能携带新服务器的 Bearer 凭据（跨服务器泄漏）。
func TestRetryUsesFixedTokenAcrossAttempts(t *testing.T) {
	c := newTestClient()
	c.SetToken("token-for-server-a")

	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auths = append(auths, r.Header.Get("Authorization"))
		if len(auths) == 1 {
			// 首次请求失败后，另一 goroutine 把全局 token 换成了服务器 B 的凭据
			c.SetToken("token-for-server-b")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(SyncResponse{Blobs: []EncryptedBlob{}, SyncTime: Timestamp(time.Now().UTC())})
	}))
	defer srv.Close()

	if _, err := c.Sync(context.Background(), srv.URL, &SyncRequest{}); err != nil {
		t.Fatalf("重试后应成功，实际 %v", err)
	}
	if len(auths) != 2 {
		t.Fatalf("预期请求 2 次，实际 %d 次", len(auths))
	}
	for i, h := range auths {
		if h != "Bearer token-for-server-a" {
			t.Fatalf("第 %d 次尝试 Authorization = %q，期望固定使用 token-for-server-a", i+1, h)
		}
	}
}

// 单条脏时间戳不应让整个同步响应解码失败而阻塞整轮同步：坏条目落为零时间，
// 由上层跳过零时间条目；合法条目照常解析。
func TestTimestampUnmarshalToleratesDirtyValue(t *testing.T) {
	raw := `{
		"blobs": [
			{"id":"bad","updatedAt":"not-a-timestamp","isDeleted":false,"blob":"x"},
			{"id":"ok","updatedAt":"2026-12-25T01:02:03.000000000Z","isDeleted":false,"blob":"y"}
		],
		"syncTime":"2026-12-25T01:03:04Z"
	}`
	var res SyncResponse
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("单条脏时间戳不应导致整个响应解码失败: %v", err)
	}
	if len(res.Blobs) != 2 {
		t.Fatalf("预期 2 条 blob，实际 %d", len(res.Blobs))
	}
	if !time.Time(res.Blobs[0].UpdatedAt).IsZero() {
		t.Fatalf("脏时间戳应归零，实际 %v", res.Blobs[0].UpdatedAt)
	}
	if time.Time(res.Blobs[1].UpdatedAt).IsZero() {
		t.Fatal("合法时间戳不应被置零")
	}
	if time.Time(res.SyncTime).IsZero() {
		t.Fatal("合法 syncTime 不应被置零")
	}
}

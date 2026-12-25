package webdav

import (
	"context"
	"strings"
	"testing"
)

func TestRedactURLHidesPassword(t *testing.T) {
	raw := "https://alice:supersecret123@nas.example.com:5006/dav/file.bin"
	got := RedactURL(raw)
	if strings.Contains(got, "supersecret123") {
		t.Fatalf("RedactURL 泄漏了密码: %s", got)
	}
	if !strings.Contains(got, "alice:") || !strings.Contains(got, "nas.example.com:5006") {
		t.Fatalf("RedactURL 保留了非敏感部分以便定位问题，实际 %s", got)
	}

	// 无法解析的 URL（密码含未转义空格等）也要脱敏
	bad := "https://bob:pa ss word@host/dav"
	if out := RedactURL(bad); strings.Contains(out, "pa ss word") {
		t.Fatalf("非标准 URL 脱敏失败: %s", out)
	}
}

func TestPreconditionFailedErrorDoesNotLeakPassword(t *testing.T) {
	err := &PreconditionFailedError{URL: "https://u:pw_secret@example.com/dav/sync"}
	if strings.Contains(err.Error(), "pw_secret") {
		t.Fatalf("PreconditionFailedError 泄漏密码: %s", err.Error())
	}
}

func TestWebDAVRequestErrorsRedactEmbeddedCredentials(t *testing.T) {
	ctx := context.Background()
	// 连接本机不可达端口触发网络层错误；URL 内嵌明文凭据
	raw := "http://user1:topsecret_pwd@127.0.0.1:1/dav/sync.json"

	_, _, _, err := GetFile(ctx, raw, "", "")
	if err == nil || strings.Contains(err.Error(), "topsecret_pwd") {
		t.Fatalf("GetFile 错误应存在且不含明文密码，实际 err=%v", err)
	}

	err = DeleteFile(ctx, raw, "", "")
	if err == nil || strings.Contains(err.Error(), "topsecret_pwd") {
		t.Fatalf("DeleteFile 错误不应包含明文密码，实际 err=%v", err)
	}

	err = TestConnection(ctx, raw, "", "")
	if err == nil || strings.Contains(err.Error(), "topsecret_pwd") {
		t.Fatalf("TestConnection 错误不应包含明文密码，实际 err=%v", err)
	}
}

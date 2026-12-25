package webdav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// httpTimeout WebDAV 请求的超时时间
const httpTimeout = 30 * time.Second

// maxResponseBody 单次 WebDAV 读写的数据上限（64MB），防止恶意服务器返回超大响应导致 OOM。
//
// GET 与 PUT 必须使用同一上限：旧实现只限制 GET，超过 10MB 的同步数据可以
// 成功写入远端，但之后每一轮都读不回来，同步永久失败且用户无法自愈。
// 上传前同样按该上限校验，至少能在写入时给出明确错误而不是留下不可读的文件。
const maxResponseBody = 64 * 1024 * 1024

// RedactURL 返回隐藏 userinfo 密码后的 URL 字符串。
// 用户常把 https://user:pass@host/... 直接填进 WebDAV 地址：错误文本一旦原样包含
// 该 URL，明文密码就会被写进 terminator.log 并推送到前端日志查看器。
func RedactURL(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return u.Redacted()
	}
	if i := strings.Index(raw, "://"); i >= 0 {
		rest := raw[i+3:]
		if at := strings.LastIndex(rest, "@"); at >= 0 {
			return raw[:i+3] + "***@" + rest[at+1:]
		}
	}
	return raw
}

// redactErr 对错误文本中出现的原始 URL 做脱敏替换（url.Parse 错误会原样回显 URL）。
func redactErr(err error, rawURL string) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if rawURL != "" {
		msg = strings.ReplaceAll(msg, rawURL, RedactURL(rawURL))
	}
	return errors.New(msg)
}

// newClient 创建一个带超时设置的 HTTP 客户端
func newClient() *http.Client {
	return &http.Client{
		Timeout: httpTimeout,
	}
}

// setBasicAuth 设置 Basic 认证头
func setBasicAuth(req *http.Request, username, password string) {
	if username != "" || password != "" {
		req.SetBasicAuth(username, password)
	}
}

// GetFile 通过 GET 请求下载文件，返回文件内容、ETag 与 Last-Modified。
//
// ETag 可能为空（部分 WebDAV 服务端不返回），此时调用方可用 Last-Modified
// 做条件请求，避免在无法做并发保护的情况下无条件覆盖远端文件。
func GetFile(ctx context.Context, url, username, password string) (data []byte, etag string, lastModified string, err error) {
	client := newClient()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, "", "", fmt.Errorf("创建 GET 请求失败: %w", redactErr(err, url))
	}
	setBasicAuth(req, username, password)

	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", fmt.Errorf("WebDAV GET 请求失败: %w", redactErr(err, url))
	}
	defer func() { _ = resp.Body.Close() }()

	// 404 表示远端文件还不存在，属于正常情况，用空 etag 表示
	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, "", "", nil
	}

	if resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, "", "", fmt.Errorf("WebDAV GET 返回错误状态码: %d", resp.StatusCode)
	}

	// 限制读取上限，并区分"文件恰好等于上限"与"被截断"。多读 1 字节：若仍有
	// 数据说明超出上限，此时必须报错而非静默返回截断内容——截断后的密文必然
	// 解密/解析失败，会导致每一轮同步都失败、本地改动永远无法上传。
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody+1))
	if err != nil {
		return nil, "", "", fmt.Errorf("读取 WebDAV 响应体失败: %w", err)
	}
	if len(body) > maxResponseBody {
		return nil, "", "", fmt.Errorf("WebDAV 远端文件超过大小上限 %d 字节，请检查远端同步文件是否异常", maxResponseBody)
	}

	return body, resp.Header.Get("ETag"), resp.Header.Get("Last-Modified"), nil
}

// PutFile 通过 PUT 上传文件，支持 If-Match 乐观锁。
// ifMatchETag 非空时带上 If-Match（服务端 ETag 不匹配会返回 412）；
// 当 ETag 为空但 ifUnmodifiedSince 非空时，退化为 If-Unmodified-Since 条件请求，
// 避免在服务端不提供 ETag 时无条件覆盖远端、造成多端并发写互相丢失。
// 两者均为空表示新建文件（不带条件头）。
// 返回上传成功后的新 ETag。
func PutFile(ctx context.Context, url, username, password string, data []byte, ifMatchETag, ifUnmodifiedSince string) (newETag string, err error) {
	// 超过 GET 上限的数据写上去也读不回来：提前拒绝，避免远端留下一个
	// 每轮同步都会失败的"毒化"文件。
	if len(data) > maxResponseBody {
		return "", fmt.Errorf("同步数据超过 WebDAV 单文件上限 %d 字节，请减少条目或改用服务器同步", maxResponseBody)
	}

	client := newClient()
	// PUT 不能跟随重定向：Go 的 http.Client 遇到 301/302/303 会把方法改成 GET
	// 并丢弃请求体，目标服务器最终返回 200，调用方会把"根本没上传"当成成功。
	// 禁止重定向后，3xx 会作为错误状态返回，用户可以修正 URL（例如改用 https）。
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("创建 PUT 请求失败: %w", redactErr(err, url))
	}
	setBasicAuth(req, username, password)

	req.Header.Set("Content-Type", "application/octet-stream")
	if ifMatchETag != "" {
		req.Header.Set("If-Match", ifMatchETag)
	} else if ifUnmodifiedSince != "" {
		req.Header.Set("If-Unmodified-Since", ifUnmodifiedSince)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("WebDAV PUT 请求失败: %w", redactErr(err, url))
	}
	defer func() { _ = resp.Body.Close() }()
	// 读取并丢弃响应体，确保连接可复用
	_, _ = io.Copy(io.Discard, resp.Body)

	// 412 表示 ETag 不匹配，发生了冲突
	if resp.StatusCode == http.StatusPreconditionFailed {
		return "", &PreconditionFailedError{URL: url}
	}

	// 只接受 2xx：3xx（含被改为 GET 的跳转）与 1xx 都不代表文件已写入
	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
	default:
		return "", fmt.Errorf("WebDAV PUT 返回非成功状态码: %d", resp.StatusCode)
	}

	newETag = resp.Header.Get("ETag")
	return newETag, nil
}

// DeleteFile 通过 DELETE 删除远端文件
func DeleteFile(ctx context.Context, url, username, password string) error {
	client := newClient()

	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return fmt.Errorf("创建 DELETE 请求失败: %w", redactErr(err, url))
	}
	setBasicAuth(req, username, password)

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("WebDAV DELETE 请求失败: %w", redactErr(err, url))
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	// 404 视为删除成功（文件本来就不存在）
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}

	if resp.StatusCode >= 400 {
		return fmt.Errorf("WebDAV DELETE 返回错误状态码: %d", resp.StatusCode)
	}

	return nil
}

// TestConnection 通过 PROPFIND 请求测试 WebDAV 连接是否可用
func TestConnection(ctx context.Context, url, username, password string) error {
	client := newClient()

	// 最小的 PROPFIND 请求体，仅请求 resourcetype 属性
	propfindBody := `<?xml version="1.0" encoding="utf-8"?>
<D:propfind xmlns:D="DAV:">
  <D:prop>
    <D:resourcetype/>
  </D:prop>
</D:propfind>`

	req, err := http.NewRequestWithContext(ctx, "PROPFIND", url, bytes.NewReader([]byte(propfindBody)))
	if err != nil {
		return fmt.Errorf("创建 PROPFIND 请求失败: %w", redactErr(err, url))
	}
	setBasicAuth(req, username, password)

	req.Header.Set("Content-Type", "application/xml; charset=utf-8")
	req.Header.Set("Depth", "0")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("WebDAV PROPFIND 请求失败: %w", redactErr(err, url))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("WebDAV 连接测试失败，状态码: %d", resp.StatusCode)
	}

	// 207 Multi-Status 是 PROPFIND 的标准成功响应
	if resp.StatusCode == http.StatusMultiStatus {
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBody))
		if err != nil {
			return fmt.Errorf("读取 PROPFIND 响应体失败: %w", err)
		}
		// 解析 PROPFIND 响应以验证返回的是合法的 WebDAV multistatus
		var ms multistatus
		if err := xml.Unmarshal(body, &ms); err != nil {
			return fmt.Errorf("解析 PROPFIND 响应失败: %w", err)
		}
		return nil
	}

	// 部分 WebDAV 服务器可能返回 200，也视为连接成功
	return nil
}

// PreconditionFailedError 表示 PUT 时 If-Match 条件不满足（远端已被其他端修改）
type PreconditionFailedError struct {
	URL string
}

func (e *PreconditionFailedError) Error() string {
	return fmt.Sprintf("WebDAV 预条件失败（远端文件已变更）: %s", RedactURL(e.URL))
}

// --- PROPFIND 响应解析相关结构体 ---

// multistatus 对应 WebDAV PROPFIND 的多状态响应根节点
type multistatus struct {
	XMLName   xml.Name       `xml:"multistatus"`
	Responses []propResponse `xml:"response"`
}

// propResponse 对应单个资源的响应
type propResponse struct {
	Href     string     `xml:"href"`
	Propstat []propstat `xml:"propstat"`
}

// propstat 包含属性和状态
type propstat struct {
	Prop   prop   `xml:"prop"`
	Status string `xml:"status"`
}

// prop 包含请求的属性，这里只关心 resourcetype
type prop struct {
	ResourceType resourceType `xml:"resourcetype"`
}

// resourceType 标识资源类型（集合/文件）
type resourceType struct {
	Collection *xml.Name `xml:"collection"`
}

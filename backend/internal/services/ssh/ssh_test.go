package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// newTestSshService 构造仅含转发相关字段的服务实例，避免测试触碰真实会话。
// 必须为所有转发路径会用到的 map 初始化：forwardConns 在建立隧道连接时写入，
// 遗漏会让 Accept goroutine 内的 nil map 赋值 panic 并带崩整个测试二进制。
func newTestSshService() *SshService {
	return &SshService{
		forwards:        make(map[string]net.Listener),
		sessionForwards: make(map[string][]string),
		forwardConns:    make(map[string]map[net.Conn]struct{}),
		sessions:        make(map[string]*activeSession),
		connecting:      make(map[string]map[uint64]struct{}),
		cancelled:       make(map[uint64]struct{}),
		probes:          make(map[*ssh.Client]*connProbe),
		latencyProbes:   make(map[*ssh.Client]*latencyProbe),
	}
}

// newTestKey 生成一对 ed25519 密钥，返回公钥与 OpenSSH 格式的私钥文本。
func newTestKey(t *testing.T) (ssh.PublicKey, string) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试密钥失败: %v", err)
	}

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("构造签名者失败: %v", err)
	}

	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatalf("序列化私钥失败: %v", err)
	}

	return signer.PublicKey(), string(pem.EncodeToMemory(block))
}

// 连接池键必须包含跳板链的每一级与代理信息，
// 否则不同链路会错误复用同一连接（串线到错误的主机）。
func TestConnKey(t *testing.T) {
	cases := []struct {
		name string
		cfg  *SSHConnectionConfig
		want string
	}{
		{
			name: "直连",
			cfg:  &SSHConnectionConfig{Host: "10.0.0.1", Port: 22, Username: "root"},
			want: "10.0.0.1:22:root",
		},
		{
			name: "单级跳板",
			cfg: &SSHConnectionConfig{
				Host: "10.0.0.1", Port: 22, Username: "root",
				JumpHost: &JumpHostConfig{Host: "jump1", Port: 22, Username: "ops"},
			},
			want: "10.0.0.1:22:root->jump1:22:ops",
		},
		{
			name: "多级跳板链",
			cfg: &SSHConnectionConfig{
				Host: "target", Port: 22, Username: "u",
				JumpHost: &JumpHostConfig{
					Host: "jump1", Port: 22, Username: "a",
					JumpHost: &JumpHostConfig{Host: "jump2", Port: 2222, Username: "b"},
				},
			},
			want: "target:22:u->jump1:22:a->jump2:2222:b",
		},
		{
			name: "经代理",
			cfg: &SSHConnectionConfig{
				Host: "h", Port: 22, Username: "u",
				ProxyType: "socks5", ProxyHost: "127.0.0.1", ProxyPort: 1080,
			},
			want: "h:22:u@proxy:socks5:127.0.0.1:1080",
		},
	}

	for _, c := range cases {
		if got := connKey(c.cfg); got != c.want {
			t.Errorf("%s: connKey() = %q, want %q", c.name, got, c.want)
		}
	}
}

// 不同跳板链必须得到不同的池键，否则会复用错误链路的连接。
func TestConnKeyDistinguishesJumpChains(t *testing.T) {
	base := &SSHConnectionConfig{Host: "t", Port: 22, Username: "u"}
	withJumpA := &SSHConnectionConfig{
		Host: "t", Port: 22, Username: "u",
		JumpHost: &JumpHostConfig{Host: "jump-a", Port: 22, Username: "u"},
	}
	withJumpB := &SSHConnectionConfig{
		Host: "t", Port: 22, Username: "u",
		JumpHost: &JumpHostConfig{Host: "jump-b", Port: 22, Username: "u"},
	}

	keys := map[string]bool{
		connKey(base):      true,
		connKey(withJumpA): true,
		connKey(withJumpB): true,
	}
	if len(keys) != 3 {
		t.Errorf("直连与不同跳板链应生成互不相同的池键，实际只有 %d 个", len(keys))
	}
}

// 认证凭据、代理凭据与 Agent 转发配置必须参与池键：
// 池中复用的是已完成认证的连接，凭据不同却共用同一条连接会让
// 后一次连接静默沿用前一次的认证结果。
func TestConnKeyDistinguishesCredentials(t *testing.T) {
	base := &SSHConnectionConfig{Host: "t", Port: 22, Username: "u"}

	cases := map[string]*SSHConnectionConfig{
		"base":      base,
		"passwordA": {Host: "t", Port: 22, Username: "u", Password: "pa"},
		"passwordB": {Host: "t", Port: 22, Username: "u", Password: "pb"},
		"keyA":      {Host: "t", Port: 22, Username: "u", PrivateKey: "key-a"},
		"keyB":      {Host: "t", Port: 22, Username: "u", PrivateKey: "key-b"},
		"proxyUserA": {
			Host: "t", Port: 22, Username: "u",
			ProxyType: "socks5", ProxyHost: "127.0.0.1", ProxyPort: 1080, ProxyUsername: "a",
		},
		"proxyUserB": {
			Host: "t", Port: 22, Username: "u",
			ProxyType: "socks5", ProxyHost: "127.0.0.1", ProxyPort: 1080, ProxyUsername: "b",
		},
		"agentOn": {Host: "t", Port: 22, Username: "u", AgentForwarding: true},
		"jumpPassA": {
			Host: "t", Port: 22, Username: "u",
			JumpHost: &JumpHostConfig{Host: "j", Port: 22, Username: "u", Password: "ja"},
		},
		"jumpPassB": {
			Host: "t", Port: 22, Username: "u",
			JumpHost: &JumpHostConfig{Host: "j", Port: 22, Username: "u", Password: "jb"},
		},
	}

	seen := make(map[string]string, len(cases))
	for name, cfg := range cases {
		key := connKey(cfg)
		if prev, ok := seen[key]; ok {
			t.Errorf("%s 与 %s 不应共用连接池键 %q", name, prev, key)
		}
		seen[key] = name
	}

	// 相同凭据必须得到相同键，否则每次连接都会新建并丢弃连接
	if connKey(cases["passwordA"]) != connKey(&SSHConnectionConfig{
		Host: "t", Port: 22, Username: "u", Password: "pa",
	}) {
		t.Error("相同凭据应生成相同池键")
	}
	// 无凭据时保持仅按路由组键的旧格式
	if connKey(base) != "t:22:u" {
		t.Errorf("无凭据时池键应保持路由格式，实际 %q", connKey(base))
	}
}

func TestDefaultKnownHostsPath(t *testing.T) {
	got := defaultKnownHostsPath()
	if got == "" {
		t.Fatal("默认 known_hosts 路径不应为空")
	}
	if filepath.Base(got) != "known_hosts" {
		t.Errorf("默认路径应以 known_hosts 结尾，实际 %q", got)
	}
}

// known_hosts 为空文件或不存在时都应视为「尚无记录」，不报错。
func TestLoadKnownHostsMissingFile(t *testing.T) {
	svc := &SshService{knownHostsPath: filepath.Join(t.TempDir(), "known_hosts")}

	known, err := svc.loadKnownHosts()
	if err != nil {
		t.Fatalf("文件不存在时不应报错: %v", err)
	}
	if len(known) != 0 {
		t.Errorf("文件不存在时应返回空记录，实际 %d 条", len(known))
	}
}

// 注释、空行与格式不合法的行必须被跳过，不能污染记录。
func TestLoadKnownHostsSkipsInvalidLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	content := "# 注释行\n\n   \nhost-a:22 ssh-ed25519 AAAA\n缺少字段的行\nhost-b:22 ssh-rsa BBBB 附加字段\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("写入测试文件失败: %v", err)
	}

	svc := &SshService{knownHostsPath: path}
	known, err := svc.loadKnownHosts()
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}

	if len(known) != 2 {
		t.Fatalf("应解析出 2 条记录，实际 %d 条: %v", len(known), known)
	}
	if _, ok := known["host-a:22"]; !ok {
		t.Error("缺少 host-a:22 记录")
	}
	if _, ok := known["host-b:22"]; !ok {
		t.Error("缺少 host-b:22 记录")
	}
}

// 保存后重新读取必须得到完全一致的记录（含原子写入路径）。
func TestKnownHostsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	svc := &SshService{knownHostsPath: path}

	known := map[string]string{
		"b.example:22": "b.example:22 ssh-ed25519 BBBB",
		"a.example:22": "a.example:22 ssh-ed25519 AAAA",
	}
	if err := svc.saveKnownHosts(known); err != nil {
		t.Fatalf("保存失败: %v", err)
	}

	got, err := svc.loadKnownHosts()
	if err != nil {
		t.Fatalf("重新读取失败: %v", err)
	}
	if len(got) != len(known) {
		t.Fatalf("记录数不一致: got %d, want %d", len(got), len(known))
	}
	for addr, entry := range known {
		if got[addr] != entry {
			t.Errorf("%s: got %q, want %q", addr, got[addr], entry)
		}
	}

	// 临时文件不应残留
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("原子写入后不应残留 .tmp 文件")
	}
}

// TOFU：首次连接记录并放行，同一密钥再次放行，密钥变化必须拒绝。
func TestHostKeyCallbackTOFU(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	svc := &SshService{knownHostsPath: path}
	cb := svc.makeHostKeyCallback("example.com", 22)

	pub1, _ := newTestKey(t)
	remote := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 22}

	if err := cb("example.com:22", remote, pub1); err != nil {
		t.Fatalf("首次连接应被接受: %v", err)
	}

	known, err := svc.loadKnownHosts()
	if err != nil {
		t.Fatalf("读取 known_hosts 失败: %v", err)
	}
	if _, ok := known["example.com:22"]; !ok {
		t.Fatal("首次连接后应把主机密钥写入 known_hosts")
	}

	if err := cb("example.com:22", remote, pub1); err != nil {
		t.Fatalf("相同主机密钥应被接受: %v", err)
	}

	pub2, _ := newTestKey(t)
	err = cb("example.com:22", remote, pub2)
	if err == nil {
		t.Fatal("主机密钥变化时必须拒绝连接")
	}
	if !strings.Contains(err.Error(), "has changed") {
		t.Errorf("错误信息应说明主机密钥已变化，实际 %q", err.Error())
	}
}

// 无法持久化主机密钥时必须拒绝连接（fail-closed），
// 否则每次连接都退化为「不校验」，失去防中间人能力。
func TestHostKeyCallbackFailsClosedWhenPersistFails(t *testing.T) {
	// 用普通文件充当父目录，使 MkdirAll 必然失败
	parent := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(parent, []byte("x"), 0600); err != nil {
		t.Fatalf("准备测试文件失败: %v", err)
	}

	svc := &SshService{knownHostsPath: filepath.Join(parent, "known_hosts")}
	cb := svc.makeHostKeyCallback("example.com", 22)

	pub, _ := newTestKey(t)
	err := cb("example.com:22", &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 22}, pub)
	if err == nil {
		t.Fatal("无法写入 known_hosts 时必须拒绝连接")
	}
	if !strings.Contains(err.Error(), "failed to persist host key") {
		t.Errorf("错误信息应说明持久化失败，实际 %q", err.Error())
	}
}

// 认证方式组装：密钥与口令可同时作为候选，非法密钥不阻断口令认证。
func TestBuildAuthMethods(t *testing.T) {
	_, validKeyPEM := newTestKey(t)

	if got, err := buildAuthMethods("", "", "", ""); err != nil || len(got) != 0 {
		t.Errorf("无密钥无口令时应返回空列表，实际 %d 项, err=%v", len(got), err)
	}
	if got, err := buildAuthMethods("not-a-valid-key", "", "secret", ""); err != nil || len(got) != 1 {
		t.Errorf("非法密钥应只保留口令认证，实际 %d 项, err=%v", len(got), err)
	}
	if got, err := buildAuthMethods(validKeyPEM, "", "", ""); err != nil || len(got) != 1 {
		t.Errorf("仅有密钥时应返回 1 项，实际 %d 项, err=%v", len(got), err)
	}
	if got, err := buildAuthMethods(validKeyPEM, "", "secret", ""); err != nil || len(got) != 2 {
		t.Errorf("密钥与口令应同时作为候选，实际 %d 项, err=%v", len(got), err)
	}
}

// LocalHost 为空时必须绑定回环地址，
// 否则 net.Listen 会监听 0.0.0.0 把转发端口暴露到局域网。
func TestStartLocalForwardBindsLoopbackByDefault(t *testing.T) {
	svc := newTestSshService()
	spec := &PortForwardSpec{
		ID: "f1", SessionID: "s1", Type: "local",
		LocalHost: "   ", LocalPort: 0,
		RemoteHost: "127.0.0.1", RemotePort: 8080,
	}

	if err := svc.startLocalForward(spec, nil, nil); err != nil {
		t.Fatalf("建立本地转发失败: %v", err)
	}

	listener, ok := svc.forwards["f1"]
	if !ok {
		t.Fatal("转发未登记到 forwards")
	}
	defer func() { _ = listener.Close() }()

	if addr := listener.Addr().String(); !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Errorf("LocalHost 为空时应绑定回环地址，实际 %s", addr)
	}
}

// 重复的转发 ID 必须报错，且不得关闭已有监听器、不得污染反向索引。
func TestStartLocalForwardDuplicateIDKeepsExisting(t *testing.T) {
	svc := newTestSshService()

	existing, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("创建已有监听器失败: %v", err)
	}
	defer func() { _ = existing.Close() }()

	svc.forwards["dup"] = existing
	svc.sessionForwards["s1"] = []string{"dup"}

	spec := &PortForwardSpec{
		ID: "dup", SessionID: "s1", Type: "local",
		LocalHost: "127.0.0.1", LocalPort: 0,
		RemoteHost: "127.0.0.1", RemotePort: 8080,
	}
	if err := svc.startLocalForward(spec, nil, nil); err == nil {
		t.Fatal("重复的转发 ID 应返回错误")
	}

	if got, ok := svc.forwards["dup"]; !ok || got != existing {
		t.Fatal("重复 ID 不应覆盖已有转发")
	}
	if ids := svc.sessionForwards["s1"]; len(ids) != 1 || ids[0] != "dup" {
		t.Errorf("反向索引不应被污染，实际 %v", ids)
	}

	// 已有监听器必须仍然可用
	conn, err := net.Dial("tcp", existing.Addr().String())
	if err != nil {
		t.Fatalf("已有转发监听器被错误关闭: %v", err)
	}
	_ = conn.Close()
}

// 移除与批量清理转发时必须同步维护反向索引，避免会话断开后残留死条目。
func TestForwardReverseIndexMaintenance(t *testing.T) {
	svc := newTestSshService()

	l1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("创建监听器失败: %v", err)
	}
	l2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("创建监听器失败: %v", err)
	}
	defer func() { _ = l2.Close() }()

	svc.forwards["f1"] = l1
	svc.forwards["f2"] = l2
	svc.sessionForwards["s1"] = []string{"f1", "f2"}

	if err := svc.RemovePortForward("f1"); err != nil {
		t.Fatalf("移除转发失败: %v", err)
	}
	if _, ok := svc.forwards["f1"]; ok {
		t.Error("f1 应已从 forwards 移除")
	}
	if ids := svc.sessionForwards["s1"]; len(ids) != 1 || ids[0] != "f2" {
		t.Errorf("反向索引应只剩 f2，实际 %v", ids)
	}

	svc.cleanupForwards("s1")
	if len(svc.forwards) != 0 {
		t.Errorf("cleanupForwards 应清空该会话的全部转发，实际 %v", svc.forwards)
	}
	if _, ok := svc.sessionForwards["s1"]; ok {
		t.Error("cleanupForwards 应删除该会话的反向索引")
	}
}

// 会话日志文件名必须剔除路径分隔符：会话 ID 来自前端，
// 带 `..\` 的 ID 会让日志写入逃出日志目录、覆盖任意可写文件。
func TestSessionLogFilename(t *testing.T) {
	cases := []struct {
		id   string
		want string
	}{
		{id: "7f3d2c1a-0000-4000-8000-000000000000", want: "7f3d2c1a-0000-4000-8000-000000000000.log"},
		{id: `..\..\evil`, want: ".._.._evil.log"},
		{id: "../../etc/passwd", want: ".._.._etc_passwd.log"},
		{id: "", want: ""},
	}

	for _, c := range cases {
		got := sessionLogFilename(c.id)
		if got != c.want {
			t.Errorf("sessionLogFilename(%q) = %q，期望 %q", c.id, got, c.want)
		}
		if strings.ContainsAny(got, `/\`) {
			t.Errorf("sessionLogFilename(%q) = %q，结果不能包含路径分隔符", c.id, got)
		}
	}
}

// Disconnect 必须取消掉调用时全部在途的连接尝试（同一会话可能有多次并发尝试），
// 但不得影响断开之后才开始的新尝试，否则用户重连会立刻被误判为"已取消"。
func TestDisconnectCancelsAllInFlightAttempts(t *testing.T) {
	svc := newTestSshService()
	svc.connecting["s1"] = map[uint64]struct{}{3: {}, 7: {}}

	svc.Disconnect("s1")

	for _, gen := range []uint64{3, 7} {
		if _, ok := svc.cancelled[gen]; !ok {
			t.Errorf("在途尝试 %d 未被标记取消", gen)
		}
	}

	// 断开后新发起的尝试不应被上一轮的取消标记误伤
	svc.connecting["s1"][9] = struct{}{}
	if _, ok := svc.cancelled[9]; ok {
		t.Error("断开之后才开始的新尝试不应被取消")
	}
}

type noopSSHEmitter struct{}

func (noopSSHEmitter) EmitData(string, []byte) {}
func (noopSSHEmitter) EmitClosed(string)       {}

// dropWritesConn 模拟对端 TCP 黑洞：所有服务端写出的 SSH 报文被静默丢弃（返回写成功），
// 因此客户端既收不到命令响应，也收不到对 CHANNEL_CLOSE 的自动回包。
type dropWritesConn struct {
	net.Conn
	drop *atomic.Bool
}

func (d *dropWritesConn) Write(p []byte) (int, error) {
	if d.drop.Load() {
		return len(p), nil
	}
	return d.Conn.Write(p)
}

// startLocalTestSSHServer 在回环地址起一个最小 SSH 服务端并返回已认证的客户端。
func startLocalTestSSHServer(t *testing.T, wrap func(net.Conn) net.Conn, onSession func(ch ssh.Channel, reqs <-chan *ssh.Request)) *ssh.Client {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听失败: %v", err)
	}

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成主机密钥失败: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("构造主机签名器失败: %v", err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)

	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		serverConns []net.Conn
	)
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range serverConns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			var tcp net.Conn = raw
			if wrap != nil {
				tcp = wrap(raw)
			}
			mu.Lock()
			serverConns = append(serverConns, tcp)
			mu.Unlock()

			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				srv, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					_ = conn.Close()
					return
				}
				defer srv.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := nc.Accept()
					if err != nil {
						continue
					}
					if onSession != nil {
						wg.Add(1)
						go func(ch ssh.Channel, chReqs <-chan *ssh.Request) {
							defer wg.Done()
							onSession(ch, chReqs)
						}(ch, chReqs)
					}
				}
			}(tcp)
		}
	}()

	client, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
		User:            "tester",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         3 * time.Second,
	})
	if err != nil {
		t.Fatalf("SSH 客户端连接失败: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// 黑洞连接：session.Close() 只发 CHANNEL_CLOSE 不会本地关闭通道，ExecCommandLimited 必须在超时后
// 经宽限期主动关闭底层 TCP 返回，而不是永久挂起。
func TestExecCommandLimitedBlackholeReturnsAndClosesTCP(t *testing.T) {
	var dropFlag atomic.Bool

	client := startLocalTestSSHServer(t, func(c net.Conn) net.Conn {
		return &dropWritesConn{Conn: c, drop: &dropFlag}
	}, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		defer ch.Close()
		for req := range reqs {
			if req.Type == "exec" {
				_ = req.Reply(true, nil)
			}
		}
	})
	dropFlag.Store(true)

	origGrace := execSessionCloseGrace
	execSessionCloseGrace = 200 * time.Millisecond
	defer func() { execSessionCloseGrace = origGrace }()

	svc := NewSshService(noopSSHEmitter{}, "")
	cfg := &SSHConnectionConfig{ID: "s1", Host: "127.0.0.1", Port: 2222, Username: "tester"}
	svc.sessions["s1"] = &activeSession{client: client, connConfig: cfg}
	svc.connPoolMu.Lock()
	svc.connPool[connKey(cfg)] = &pooledConn{client: client, refCount: 1}
	svc.connPoolMu.Unlock()

	type result struct {
		err error
	}
	resCh := make(chan result, 1)
	start := time.Now()
	go func() {
		_, err := svc.ExecCommandLimited("s1", "sleep 999", 150*time.Millisecond, 1024)
		resCh <- result{err: err}
	}()

	select {
	case r := <-resCh:
		elapsed := time.Since(start)
		if r.err == nil {
			t.Fatal("黑洞超时必须返回非空错误")
		}
		if elapsed > 3*time.Second {
			t.Fatalf("黑洞超时返回过慢：%s", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("黑洞连接下 ExecCommandLimited 未能按超时返回（仍被 session.Run 卡死）")
	}

	// 底层共享 TCP 已被关闭，坏连接也已从连接池摘除
	probe, err := client.NewSession()
	if err == nil {
		_ = probe.Close()
		t.Fatal("黑洞判定后底层 client TCP 应当已被关闭")
	}
	svc.connPoolMu.Lock()
	_, stillPooled := svc.connPool[connKey(cfg)]
	svc.connPoolMu.Unlock()
	if stillPooled {
		t.Fatal("黑洞坏连接不应继续留在连接池中供新会话复用")
	}
}

// 正常慢命令超时：session.Close 后 sshd 正常关闭通道时，不应把同一池化 client 的健康连接一起关掉。
func TestExecCommandLimitedSlowCommandKeepsSharedClientAlive(t *testing.T) {
	var calls atomic.Int32
	client := startLocalTestSSHServer(t, nil, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		defer ch.Close()
		for req := range reqs {
			if req.Type != "exec" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			if calls.Add(1) == 1 {
				// 第一条命令长时间不退出（客户端超时后会发 CHANNEL_CLOSE）
				continue
			}
			_, _ = ch.Write([]byte("ok"))
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: 0}))
			return
		}
	})

	origGrace := execSessionCloseGrace
	execSessionCloseGrace = 2 * time.Second
	defer func() { execSessionCloseGrace = origGrace }()

	svc := NewSshService(noopSSHEmitter{}, "")
	svc.sessions["s1"] = &activeSession{client: client, connConfig: &SSHConnectionConfig{ID: "s1", Host: "127.0.0.1", Port: 22, Username: "u"}}

	_, err := svc.ExecCommandLimited("s1", "sleep 5", 100*time.Millisecond, 1024)
	if err == nil {
		t.Fatal("慢命令超时预期返回错误")
	}

	// 第二次短命令在同一 client 上应正常成功
	out, err := svc.ExecCommandLimited("s1", "true", 2*time.Second, 1024)
	if err != nil || out != "ok" {
		t.Fatalf("共享连接在单次命令超时后应继续可用，实际 out=%q err=%v", out, err)
	}
}

// SFTP 子系统被拒绝时必须关闭底层 SSH channel，不能在共享连接上遗留半开通道。
func TestNewSFTPClientOnSessionFailureClosesChannel(t *testing.T) {
	chanClosed := make(chan struct{}, 1)
	client := startLocalTestSSHServer(t, nil, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		defer close(chanClosed)
		defer ch.Close()
		for req := range reqs {
			if req.Type == "subsystem" {
				_ = req.Reply(false, nil)
			}
		}
	})

	_, err := newSFTPClientOnSession(client)
	if err == nil {
		t.Fatal("服务端拒绝 sftp 子系统时预期返回错误")
	}

	select {
	case <-chanClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("SFTP 创建失败后服务端 SSH channel 未收到关闭（通道泄漏）")
	}
}

// 模拟最小 SFTP VERSION 握手，验证返回的 client.Close() 会同时关闭底层 SSH session 通道。
func TestNewSFTPClientOnSessionCloseClosesSession(t *testing.T) {
	chanClosed := make(chan struct{}, 1)
	client := startLocalTestSSHServer(t, nil, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		defer close(chanClosed)
		defer ch.Close()

		go func() {
			for {
				var hdr [4]byte
				if _, err := io.ReadFull(ch, hdr[:]); err != nil {
					return
				}
				n := binary.BigEndian.Uint32(hdr[:])
				if n == 0 || n > 1<<20 {
					return
				}
				buf := make([]byte, n)
				if _, err := io.ReadFull(ch, buf); err != nil {
					return
				}
				if len(buf) >= 1 && buf[0] == 1 { // SSH_FXP_INIT -> SSH_FXP_VERSION(3)
					_, _ = ch.Write([]byte{0, 0, 0, 5, 2, 0, 0, 0, 3})
				}
			}
		}()

		for req := range reqs {
			if req.Type == "subsystem" {
				_ = req.Reply(true, nil)
			}
		}
	})

	c, err := newSFTPClientOnSession(client)
	if err != nil {
		t.Fatalf("创建 SFTP 客户端失败: %v", err)
	}

	done := make(chan struct{})
	go func() { _ = c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("sftp.Client.Close 未能返回")
	}

	select {
	case <-chanClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("关闭 sftp.Client 后底层 SSH session 通道仍残留未关闭")
	}
}

// DisconnectAll 必须把尚在连接中的尝试标记取消，避免擦除/锁库后注册成孤儿连接。
func TestDisconnectAllCancelsConnectingAttempts(t *testing.T) {
	svc := NewSshService(noopSSHEmitter{}, "")
	svc.connecting["a"] = map[uint64]struct{}{10: {}, 11: {}}
	svc.connecting["b"] = map[uint64]struct{}{12: {}}

	svc.DisconnectAll()

	for _, gen := range []uint64{10, 11, 12} {
		if _, ok := svc.cancelled[gen]; !ok {
			t.Fatalf("在途连接序号 %d 未被 DisconnectAll 标记取消", gen)
		}
	}
	if _, ok := svc.cancelled[13]; ok {
		t.Fatal("不在 connecting 中的序号不应被标记")
	}
}

// 端口转发生命周期校验按会话实例而非 *ssh.Client 指针，防止重连复用池化 client 时旧转发逃逸。
func TestForwardSessionCurrentChecksInstanceNotJustClient(t *testing.T) {
	sharedClient := &ssh.Client{}
	oldActive := &activeSession{client: sharedClient}
	newActive := &activeSession{client: sharedClient}

	svc := newTestSshService()
	svc.sessions["s1"] = newActive

	if svc.forwardSessionCurrent("s1", oldActive) {
		t.Fatal("同 client 指针但旧会话实例已被替换时，旧 AddPortForward 不应被视为当前会话")
	}
	if !svc.forwardSessionCurrent("s1", newActive) {
		t.Fatal("当前会话实例应通过校验")
	}

	l1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l1.Close()
	l2, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()

	svc.forwards["f1"] = l1
	svc.sessionForwards["s1"] = []string{"f1"}
	// 传入不属于自己的 listener：只关自己的 l2，不删除 f1 -> l1 的映射
	svc.removeOwnedPortForward("f1", l2, "s1")
	if svc.forwards["f1"] != l1 {
		t.Fatal("removeOwnedPortForward 不应移除属于他人的 listener")
	}
	svc.removeOwnedPortForward("f1", l1, "s1")
	if _, ok := svc.forwards["f1"]; ok {
		t.Fatal("所有者移除自己的转发应成功")
	}
}

type fakeCloserCounter struct{ closed atomic.Int32 }

func (c *fakeCloserCounter) Close() error {
	c.closed.Add(1)
	return nil
}

// B9：HandleChannelOpen 在 client 生命周期内不可注销；会话引用归零时不得关闭共享 agent 连接
// 或删除 agentForwards 表项（否则后续会话要么重复注册报 already have handler，要么用到已关闭的 agent 连接）。
func TestAgentForwardLeaseCloseKeepsRegistrationForClientLifetime(t *testing.T) {
	svc := NewSshService(noopSSHEmitter{}, "")
	client := &ssh.Client{}
	cc := &fakeCloserCounter{}
	st := &agentForwardState{closer: cc, refs: 2}
	svc.agentForwards[client] = st

	l1 := &agentForwardLease{svc: svc, client: client, state: st}
	_ = l1.Close()
	_ = l1.Close() // once 保证重复 Close 幂等
	if st.refs != 1 {
		t.Fatalf("重复 Close 同一 lease 不应重复递减，refs=%d", st.refs)
	}

	l2 := &agentForwardLease{svc: svc, client: client, state: st}
	_ = l2.Close()
	if st.refs != 0 {
		t.Fatalf("两个 lease 均关闭后 refs 应为 0，实际 %d", st.refs)
	}
	if _, ok := svc.agentForwards[client]; !ok {
		t.Fatal("agentForwards 在 client 存活期间不应因 refs 归零被删除")
	}
	if cc.closed.Load() != 0 {
		t.Fatal("引用归零不得关闭共享 agent 连接（client 后续会话仍需复用）")
	}
}

type closedCountingEmitter struct {
	closedCount atomic.Int32
}

func (e *closedCountingEmitter) EmitData(string, []byte) {}
func (e *closedCountingEmitter) EmitClosed(string) {
	e.closedCount.Add(1)
}

// B4：旧连接尝试被取消后晚到注册点，不能误删已有转发、不能向前端发送误导性的 EmitClosed。
func TestCancelledConnectDoesNotDetachForwardsOrEmitClosed(t *testing.T) {
	shellReached := make(chan struct{}, 1)
	releaseShell := make(chan struct{})

	rawClient := startLocalTestSSHServer(t, nil, func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		defer ch.Close()
		for req := range reqs {
			switch req.Type {
			case "pty-req":
				_ = req.Reply(true, nil)
			case "shell":
				select {
				case shellReached <- struct{}{}:
				default:
				}
				<-releaseShell
				_ = req.Reply(true, nil)
			default:
				_ = req.Reply(false, nil)
			}
		}
	})
	_ = rawClient.Close() // 用我们自己的 SshService 去拨号，复用它的监听地址

	// 上面 startLocalTestSSHServer 的 client 已关，但监听与 server 回调仍可用于新连接（cleanup 时才关 listener）
	port := rawClient.RemoteAddr().(*net.TCPAddr).Port

	emitter := &closedCountingEmitter{}
	svc := NewSshService(emitter, "")
	svc.knownHostsPath = filepath.Join(t.TempDir(), "known_hosts")

	// 预先存在一个与旧会话无关的端口转发记录
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	svc.forwards["fwd-existing"] = l
	svc.sessionForwards["s1"] = []string{"fwd-existing"}

	cfg := &SSHConnectionConfig{
		ID: "s1", Host: "127.0.0.1", Port: port, Username: "tester",
		ConnectTimeout: 5,
	}

	connectErr := make(chan error, 1)
	go func() { connectErr <- svc.Connect(cfg) }()

	select {
	case <-shellReached:
	case <-time.After(5 * time.Second):
		t.Fatal("Connect 未在预期时间内到达 shell 阶段")
	}

	// shell 请求尚未返回：此时用户关闭标签 -> Disconnect 标记本次在途尝试为 cancelled
	svc.Disconnect("s1")
	close(releaseShell)

	select {
	case err := <-connectErr:
		if err == nil {
			t.Fatal("被取消的旧尝试应返回错误而不是成功注册")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect 未及时返回")
	}

	svc.mu.RLock()
	_, registered := svc.sessions["s1"]
	svc.mu.RUnlock()
	if registered {
		t.Fatal("被取消的会话不应注册进 s.sessions")
	}

	svc.forwardsMu.Lock()
	_, forwardAlive := svc.forwards["fwd-existing"]
	svc.forwardsMu.Unlock()
	if !forwardAlive {
		t.Fatal("被取消的旧尝试不应误删现有的端口转发监听器")
	}
	if got := emitter.closedCount.Load(); got != 0 {
		t.Fatalf("被取消的旧尝试不应发射 EmitClosed（避免误标新会话断开），实际发射 %d 次", got)
	}
}

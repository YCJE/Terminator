// Package local 提供本地 shell 终端会话。
//
// 与 SSH 会话共用同一套前端数据事件（ssh:data / ssh:closed），
// 只是数据来源换成本机伪终端（Unix PTY / Windows ConPTY）。
// 会话 ID 由前端生成，与 SSH 会话的 ID 空间保持一致。
package local

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/aymanbagabas/go-pty"
)

// Emitter 复用 SSH 的数据事件通道，前端无需区分数据来源。
type Emitter interface {
	EmitData(sessionID string, data []byte)
	EmitClosed(sessionID string)
}

type session struct {
	pty       pty.Pty
	cmd       *pty.Cmd
	closeOnce sync.Once
}

type LocalShellService struct {
	emitter  Emitter
	mu       sync.Mutex
	sessions map[string]*session
}

func NewLocalShellService(emitter Emitter) *LocalShellService {
	return &LocalShellService{
		emitter:  emitter,
		sessions: make(map[string]*session),
	}
}

// DefaultShell 返回当前平台的默认 shell 路径，供前端展示标题使用。
func (s *LocalShellService) DefaultShell() string {
	return detectShell()
}

// Start 启动一个本地 shell 会话。sessionID 为空时返回错误；
// 同一个 ID 上已有会话时先关闭旧会话，避免重连后残留两个 shell。
func (s *LocalShellService) Start(sessionID string, shell string) error {
	if strings.TrimSpace(sessionID) == "" {
		return errors.New("本地终端会话 ID 不能为空")
	}
	// shell 来自前端绑定调用：若接受任意路径，渲染进程被注入后可借 Start 启动
	// 任意本地程序。resolveShell 只返回受信任的系统 shell 绝对路径，
	// 其余输入一律回退平台默认值。
	shell = resolveShell(shell)

	p, err := pty.New()
	if err != nil {
		return fmt.Errorf("创建本地终端失败: %w", err)
	}

	cmd := p.Command(shell)
	cmd.Env = shellEnv()
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	// PowerShell 默认会打印版权横幅，加 -NoLogo 让首屏更干净；
	// 其他 shell 保持默认参数，避免影响用户的交互习惯。
	if isPowerShell(shell) {
		cmd.Args = []string{shell, "-NoLogo"}
	}

	if err := cmd.Start(); err != nil {
		_ = p.Close()
		return fmt.Errorf("启动本地终端失败: %w", err)
	}

	current := &session{pty: p, cmd: cmd}

	s.mu.Lock()
	previous := s.sessions[sessionID]
	s.sessions[sessionID] = current
	s.mu.Unlock()
	if previous != nil {
		s.teardown(sessionID, previous)
	}

	go s.readLoop(sessionID, current)
	go func() {
		// shell 退出（例如输入 exit）后，ConPTY/PTY 主控端缓冲区里通常还有退出前
		// 的最后一段输出尚未被 readLoop 读走。cmd.Wait 一返回就 teardown 关闭 PTY，
		// 会与 readLoop 竞争丢掉末尾输出（表现为最后一行报错/结果凭空消失）。
		// 因此先给 readLoop 一个宽限期读完剩余数据：正常情况 PTY 读到 EOF 后
		// readLoop 会立即触发 teardown（closeOnce 保证只清理与通知一次）；
		// 若有孙进程占用 PTY 从端导致不 EOF，宽限期到后兜底强制回收。
		_ = cmd.Wait()
		timer := time.NewTimer(exitDrainGrace)
		defer timer.Stop()
		<-timer.C
		s.teardown(sessionID, current)
	}()

	return nil
}

// exitDrainGrace 是 shell 主进程退出后等待 PTY 剩余输出排空的最长时间。
const exitDrainGrace = time.Second

// Input 把键盘输入写入本地 shell。
func (s *LocalShellService) Input(sessionID string, data string) error {
	current := s.lookup(sessionID)
	if current == nil {
		return errors.New("本地终端会话不存在或已关闭")
	}
	_, err := current.pty.Write([]byte(data))
	return err
}

// Resize 调整伪终端窗口大小（列在前、行在后）。
func (s *LocalShellService) Resize(sessionID string, rows, cols int) error {
	if rows <= 0 || cols <= 0 {
		return nil
	}
	current := s.lookup(sessionID)
	if current == nil {
		return errors.New("本地终端会话不存在或已关闭")
	}
	return current.pty.Resize(cols, rows)
}

// Close 主动关闭本地会话（切换标签、重连清理时调用）。
// 不发送 closed 事件：调用方通常已经在销毁终端，避免误把新会话标记为断开。
func (s *LocalShellService) Close(sessionID string) {
	s.mu.Lock()
	current := s.sessions[sessionID]
	if current != nil {
		delete(s.sessions, sessionID)
	}
	s.mu.Unlock()
	if current != nil {
		s.teardown(sessionID, current)
	}
}

// CloseAll 关闭所有本地会话（应用退出、擦除数据时调用）。
func (s *LocalShellService) CloseAll() {
	s.mu.Lock()
	ids := make([]string, 0, len(s.sessions))
	for id := range s.sessions {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	for _, id := range ids {
		s.Close(id)
	}
}

func (s *LocalShellService) lookup(sessionID string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[sessionID]
}

// isCurrent 判断 current 是否仍是该 ID 对应的会话。
//
// 同一 ID 重启时旧会话的 readLoop 可能还有未读完的数据，若直接 Emit 会把
// 旧 shell 的残留输出混进新终端（例如上一条命令的回显/报错），必须丢弃。
func (s *LocalShellService) isCurrent(sessionID string, current *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[sessionID] == current
}

func (s *LocalShellService) readLoop(sessionID string, current *session) {
	buffer := make([]byte, 32*1024)
	for {
		n, err := current.pty.Read(buffer)
		if n > 0 && s.isCurrent(sessionID, current) {
			// emitter 内部会立即完成 base64 编码，复用缓冲区是安全的
			s.emitter.EmitData(sessionID, buffer[:n])
		}
		if err != nil {
			break
		}
	}
	s.teardown(sessionID, current)
}

// teardown 关闭 PTY 与子进程，并在该会话仍是当前会话时通知前端。
func (s *LocalShellService) teardown(sessionID string, current *session) {
	current.closeOnce.Do(func() {
		_ = current.pty.Close()
		if current.cmd.Process != nil {
			_ = current.cmd.Process.Kill()
		}

		s.mu.Lock()
		isCurrent := s.sessions[sessionID] == current
		if isCurrent {
			delete(s.sessions, sessionID)
		}
		s.mu.Unlock()

		if isCurrent {
			s.emitter.EmitClosed(sessionID)
		}
	})
}

// allowedShellNames 是允许启动的系统 shell 文件名（小写）。
var allowedShellNames = map[string]struct{}{
	"pwsh.exe": {}, "pwsh": {}, "powershell.exe": {}, "powershell": {},
	"cmd.exe": {}, "cmd": {}, "bash.exe": {}, "bash": {}, "zsh.exe": {},
	"zsh": {}, "sh.exe": {}, "sh": {}, "fish.exe": {}, "fish": {},
	"dash": {},
}

// resolveShell 把前端传入的 shell 配置解析成受信任的系统 shell 绝对路径。
//
// 仅按文件名做白名单并不充分：任何目录下的 cmd.exe / bash 都会通过，
// 渲染进程被注入后可以借此启动任意本地程序；裸文件名还依赖 PATH（Windows
// 会优先命中当前工作目录）。因此这里要求最终路径位于系统 shell 的标准目录，
// 裸名也在这些目录中显式查找，而不是交给 exec.LookPath。
// 无法确认受信任时回退平台默认 shell。
func resolveShell(shell string) string {
	shell = strings.TrimSpace(shell)
	if shell == "" {
		return detectShell()
	}
	base := strings.ToLower(filepath.Base(shell))
	if _, ok := allowedShellNames[base]; !ok {
		return detectShell()
	}
	// 裸文件名：只在受信任目录中查找，避免 PATH / 当前目录劫持
	if !strings.ContainsAny(shell, `/\`) {
		if p := findShellInTrustedDirs(base); p != "" {
			return p
		}
		return detectShell()
	}
	// 带路径的输入同样要解析软链接后确认最终位置（/bin/sh -> /usr/bin/dash 等）
	if p := resolveTrustedShell(shell); p != "" {
		return p
	}
	return detectShell()
}

// findShellInTrustedDirs 在系统 shell 的标准安装目录中查找可执行文件。
func findShellInTrustedDirs(base string) string {
	for _, dir := range trustedShellDirs() {
		candidate := filepath.Join(dir, base)
		if isExecutableFile(candidate) {
			return candidate
		}
	}
	return ""
}

// isTrustedShellPath 判断绝对路径是否位于系统 shell 的标准目录下。
func isTrustedShellPath(abs string) bool {
	if !isExecutableFile(abs) {
		return false
	}
	for _, dir := range trustedShellDirs() {
		rel, err := filepath.Rel(dir, abs)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		return true
	}
	return false
}

// trustedShellDirs 返回当前平台存放系统 shell 的目录。
// Windows 额外包含 PowerShell 7 的安装目录与 WindowsApps（Store 版 pwsh）。
func trustedShellDirs() []string {
	if runtime.GOOS == "windows" {
		var dirs []string
		if root := os.Getenv("SystemRoot"); root != "" {
			dirs = append(dirs,
				filepath.Join(root, "System32"),
				filepath.Join(root, "System32", "WindowsPowerShell", "v1.0"),
				filepath.Join(root, "SysWOW64"),
			)
		}
		for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
			if dir := os.Getenv(env); dir != "" {
				dirs = append(dirs, filepath.Join(dir, "PowerShell"))
			}
		}
		if dir := os.Getenv("LOCALAPPDATA"); dir != "" {
			dirs = append(dirs, filepath.Join(dir, "Microsoft", "WindowsApps"))
		}
		if len(dirs) == 0 {
			dirs = append(dirs, `C:\Windows\System32`)
		}
		return dirs
	}
	return []string{
		"/bin", "/usr/bin", "/usr/local/bin", "/usr/local/sbin",
		"/sbin", "/usr/sbin", "/opt/homebrew/bin", "/opt/local/bin",
		"/snap/bin", "/nix/store",
	}
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
		return false
	}
	return true
}

// detectShell 在没有可用配置时探测平台默认 shell。
//
// 环境变量（COMSPEC / SHELL）与 PATH 都可能被篡改：它们属于进程外部输入，
// 指向任意可执行文件时，本地终端会在用户毫无察觉的情况下启动该程序。
// 因此这里只接受位于受信任系统目录中的结果，其余一律回退到固定系统路径。
func detectShell() string {
	if runtime.GOOS == "windows" {
		for _, name := range []string{"pwsh.exe", "powershell.exe"} {
			path, err := exec.LookPath(name)
			if err != nil {
				continue
			}
			if trusted := resolveTrustedShell(path); trusted != "" {
				return trusted
			}
		}
		if trusted := resolveTrustedShell(os.Getenv("COMSPEC")); trusted != "" {
			return trusted
		}
		if root := os.Getenv("SystemRoot"); root != "" {
			if candidate := filepath.Join(root, "System32", "cmd.exe"); isExecutableFile(candidate) {
				return candidate
			}
		}
		return `C:\Windows\System32\cmd.exe`
	}
	if trusted := resolveTrustedShell(os.Getenv("SHELL")); trusted != "" {
		return trusted
	}
	for _, name := range []string{"bash", "zsh", "sh"} {
		if path := findShellInTrustedDirs(name); path != "" {
			return path
		}
	}
	return "/bin/sh"
}

// resolveTrustedShell 把候选路径解析为受信任的系统 shell 绝对路径。
// 无法确认（非法白名单名、位于非系统目录、不存在/不可执行）时返回空串。
func resolveTrustedShell(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	abs, err := filepath.Abs(value)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	if _, ok := allowedShellNames[strings.ToLower(filepath.Base(abs))]; !ok {
		return ""
	}
	if !isTrustedShellPath(abs) {
		return ""
	}
	return abs
}

// shellEnv 继承当前进程环境并补齐 TERM，保证程序输出标准 ANSI 序列。
func shellEnv() []string {
	env := os.Environ()
	for _, entry := range env {
		if strings.HasPrefix(entry, "TERM=") {
			return env
		}
	}
	return append(env, "TERM=xterm-256color")
}

func isPowerShell(path string) bool {
	base := strings.ToLower(path)
	return strings.Contains(base, "pwsh") || strings.Contains(base, "powershell")
}

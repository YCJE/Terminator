package auth

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"terminator-desktop/backend/internal/api"
	"terminator-desktop/backend/internal/apperror"
	"terminator-desktop/backend/internal/crypto"
	"terminator-desktop/backend/internal/dbgen"
	"terminator-desktop/backend/internal/services/settings"
	"terminator-desktop/backend/internal/timeutil"
	"terminator-desktop/backend/internal/vault"

	"github.com/google/uuid"
)

// SessionDisconnector 断开所有 SSH 会话的接口（避免循环依赖）
type SessionDisconnector interface {
	DisconnectAll()
}

// SyncPauser 暂停后台同步的接口（避免循环依赖）。
// 擦除会整体清空本地数据，必须确保期间没有同步在跑。
type SyncPauser interface {
	PauseSync() func()
}

type AuthService struct {
	q          *dbgen.Queries
	db         *sql.DB
	vault      *vault.Vault
	client     *api.Client
	sshDisconn SessionDisconnector
	syncPauser SyncPauser
	// settingsSvc 用于切换同步通道：登录/注册服务器后必须把 sync_method
	// 从 webdav 改回 server，否则同步仍会走遗留的 WebDAV 配置。
	settingsSvc *settings.SettingsService

	// ephemeralCleaner 清理不在数据库中的敏感残留：会话日志（可能含口令）、
	// 外部编辑留下的远端文件副本。擦除数据时这些内容也必须一并删除。
	ephemeralCleaner func() error

	// 登录失败退避状态：Argon2id 已让单次尝试变慢，此处再叠加应用层退避，
	// 抬高通过 UI 反复试错的成本
	loginMu         sync.Mutex
	loginFailures   int
	loginLockedTill time.Time

	// stateMu 串行化保险库解锁状态与 users 行的变更（登录/注册/锁定/擦除/备份恢复）。
	// 不加这把锁时：两个并发注册都通过 HasUser 检查写入不同用户名的两行，
	// GetUser 固定取 rowid 第一行，vault 里的 masterKey 却来自另一行，导致数据永久无法解密；
	// 在途 Login 也会在 WipeData 清空数据库后重新把 vault 解锁成已失效的密钥。
	// 通过 SetSharedGates 与 BackupService 共享同一把锁。
	stateOnce sync.Once
	stateMu   *sync.Mutex
	// dataGate 与 blob 的 saveItem/deleteItem 互斥：防止擦除/导入提交后，
	// 已预先拷出旧主密钥副本的在途保存把旧密文写进新库。
	// 全局锁顺序固定为：syncGate(PauseSync) → stateMu → dataGate → 数据库连接，
	// 严禁在 stateMu/dataGate 内再获取 syncGate(PauseSync)。
	dataGate *sync.RWMutex
}

// ensureGates 惰性初始化锁，兼容测试中直接字面量构造 AuthService 的场景。
func (s *AuthService) ensureGates() {
	s.stateOnce.Do(func() {
		if s.stateMu == nil {
			s.stateMu = &sync.Mutex{}
		}
		if s.dataGate == nil {
			s.dataGate = &sync.RWMutex{}
		}
	})
}

type UserInfo struct {
	Username  string `json:"username"`
	ServerURL string `json:"serverUrl"`
}

const (
	saltLength = 16
	keyLength  = 32

	// 登录退避参数：前 loginMaxFreeAttempts 次失败不延迟，之后按 2s、4s、8s…
	// 指数增长，上限 loginMaxBackoff。计数在成功登录后清零。
	loginMaxFreeAttempts = 5
	loginBaseBackoff     = 2 * time.Second
	loginMaxBackoff      = 5 * time.Minute
)

func NewAuthService(
	q *dbgen.Queries,
	db *sql.DB,
	vault *vault.Vault,
	client *api.Client,
	settingsSvc *settings.SettingsService) *AuthService {
	return &AuthService{
		q:           q,
		db:          db,
		vault:       vault,
		client:      client,
		settingsSvc: settingsSvc,
		stateMu:     &sync.Mutex{},
		dataGate:    &sync.RWMutex{},
	}
}

// SetSharedGates 注入与 BackupService / blob 写入路径共享的状态锁与数据写入门闩。
//
//wails:ignore 仅由后端装配（main.go）调用，参数无法 JSON 序列化
func (s *AuthService) SetSharedGates(stateMu *sync.Mutex, dataGate *sync.RWMutex) {
	s.ensureGates()
	if stateMu != nil {
		s.stateMu = stateMu
	}
	if dataGate != nil {
		s.dataGate = dataGate
	}
}

// SetSessionDisconnector 注入 SSH 服务引用，用于 WipeData 时断开所有连接
//
//wails:ignore 仅由后端装配（main.go）调用，参数是接口类型无法 JSON 序列化，不暴露给前端
func (s *AuthService) SetSessionDisconnector(d SessionDisconnector) {
	s.sshDisconn = d
}

// SetSyncPauser 注入同步服务引用，用于 WipeData 时暂停后台同步。
// 否则在途同步会把擦除前的旧条目推送到服务器，导致已清除的数据残留在云端。
//
//wails:ignore 仅由后端装配（main.go）调用，参数是接口类型无法 JSON 序列化，不暴露给前端
func (s *AuthService) SetSyncPauser(p SyncPauser) {
	s.syncPauser = p
}

// generateSalt returns a new random 16-byte salt, base64 encoded
func generateSalt() (string, error) {
	salt := make([]byte, saltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(salt), nil
}

func (s *AuthService) HasUser(ctx context.Context) (bool, error) {
	count, err := s.q.HasUser(ctx)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// validatePasswordLength 按字符数校验口令长度。
//
// 必须按 rune 而非 byte 计数：4 个汉字即 12 字节，按字节判断会错误地
// 放过远低于下限的口令。
func validatePasswordLength(password string) error {
	if utf8.RuneCountInString(password) < 6 {
		return apperror.Validation("password must be at least 6 characters")
	}
	return nil
}

func (s *AuthService) RegisterLocal(ctx context.Context, username, password string) error {
	s.ensureGates()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if err := validatePasswordLength(password); err != nil {
		return err
	}

	// 防御性检查：防止通过 Wails binding 直接调用绕过 UI 守卫创建重复用户
	exists, err := s.HasUser(ctx)
	if err != nil {
		// 不能吞掉错误：查询失败时若按"不存在"继续，会插入第二个用户行，
		// 而 GetUser 取的是 LIMIT 1，可能导致原用户永久无法解锁
		return err
	}
	if exists {
		return apperror.Validation("user already exists")
	}

	masterKey := make([]byte, keyLength)
	if _, err := rand.Read(masterKey); err != nil {
		return err
	}
	// defer 确保无论成功或失败都清零 masterKey（覆盖所有后续错误路径）
	defer func() {
		for i := range masterKey {
			masterKey[i] = 0
		}
	}()

	keySalt, err := generateSalt()
	if err != nil {
		return err
	}

	authSalt, err := generateSalt()
	if err != nil {
		return err
	}

	kek, err := crypto.DeriveKEK(password, keySalt)
	if err != nil {
		return err
	}

	loginKey, err := crypto.DeriveLoginKey(password, authSalt)
	if err != nil {
		// kek 已分配，需清零
		for i := range kek {
			kek[i] = 0
		}
		return err
	}

	// defer 确保无论成功或失败都清零敏感密钥切片（vault 已持有副本）
	defer func() {
		for i := range kek {
			kek[i] = 0
		}
		for i := range loginKey {
			loginKey[i] = 0
		}
	}()

	encryptedMasterKey, err := crypto.EncryptAndPack(masterKey, kek)
	if err != nil {
		return err
	}

	err = s.q.CreateUser(ctx, dbgen.CreateUserParams{
		ID:                 uuid.New().String(),
		Username:           username,
		KeySalt:            keySalt,
		AuthSalt:           sql.NullString{String: authSalt, Valid: true},
		EncryptedMasterKey: encryptedMasterKey,
		ServerUrl:          sql.NullString{Valid: false},
		LastSyncTime:       sql.NullString{Valid: false},
	})
	if err != nil {
		// 唯一索引兜底：并发注册时第二个 INSERT 会因 username 唯一约束失败，
		// 统一返回与前置检查一致的提示，避免暴露底层错误
		if isUniqueViolation(err) {
			return apperror.Validation("user already exists")
		}
		return err
	}

	s.vault.Unlock(masterKey, loginKey)
	s.resetLoginFailures()
	return nil
}

// isUniqueViolation 判断错误是否为唯一约束冲突。
// 用于并发注册/登录时 username 唯一索引触发的情形，统一返回友好提示。
// modernc.org/sqlite 的错误文本包含 "UNIQUE constraint failed: users.username"。
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// loginThrottleRemaining 返回距离下次允许尝试的剩余时间；未处于锁定期时返回 0。
func (s *AuthService) loginThrottleRemaining() time.Duration {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()

	if s.loginLockedTill.IsZero() {
		return 0
	}
	if remaining := time.Until(s.loginLockedTill); remaining > 0 {
		return remaining
	}
	// 锁定期已结束：仅清除锁定时间，保留失败计数。
	//
	// 若在此处把 loginFailures 归零，下一次失败又只会落在首个档位，
	// 退避永远停在 2s、指数增长被架空，攻击者每次等 2 秒即可无限重试。
	// 计数只在成功登录（resetLoginFailures）时清零，使间隔按 2s/4s/8s… 递增。
	s.loginLockedTill = time.Time{}
	return 0
}

// recordLoginFailure 记录一次口令错误，超过免费次数后按指数退避设置锁定期。
func (s *AuthService) recordLoginFailure() {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()

	s.loginFailures++
	if s.loginFailures <= loginMaxFreeAttempts {
		return
	}

	// 位移量先夹取，避免失败次数很大时溢出成负数
	shift := s.loginFailures - loginMaxFreeAttempts - 1
	if shift > 20 {
		shift = 20
	}
	backoff := loginBaseBackoff << shift
	if backoff <= 0 || backoff > loginMaxBackoff {
		backoff = loginMaxBackoff
	}
	s.loginLockedTill = time.Now().Add(backoff)
}

func (s *AuthService) resetLoginFailures() {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	s.loginFailures = 0
	s.loginLockedTill = time.Time{}
}

// Login - "unlock vault"
//
// 外层负责失败退避，真正的校验逻辑在 login 中。
func (s *AuthService) Login(ctx context.Context, password string) error {
	// 全程持 stateMu：既与 WipeData/LockVault/备份导入互斥（防止擦除后又用旧快照解锁），
	// 又把并发登录尝试串行化——否则 N 个并发请求会在退避计数写入前同时通过检查，
	// 同时派生 Argon2id（每个峰值占用数百 MB 内存）造成 OOM，且指数退避形同虚设。
	s.ensureGates()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if remaining := s.loginThrottleRemaining(); remaining > 0 {
		return apperror.LoginThrottled(int(remaining.Seconds()) + 1)
	}

	err := s.login(ctx, password)
	if err == nil {
		s.resetLoginFailures()
		return nil
	}

	// 仅口令错误计入失败次数：AuthSalt 缺失等数据损坏问题重试无意义，
	// 不该把用户锁在门外
	var appErr *apperror.AppError
	if errors.As(err, &appErr) && appErr.Code == apperror.CodeDecryptionFailed {
		s.recordLoginFailure()
	}
	return err
}

func (s *AuthService) login(ctx context.Context, password string) error {
	dbUser, err := s.q.GetUser(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// 统一返回模糊错误，防止用户枚举攻击
			return apperror.DecryptionFailed(err)
		}
		return err
	}

	kek, err := crypto.DeriveKEK(password, dbUser.KeySalt)
	if err != nil {
		return err
	}

	// Derive login key for server sync authentication.
	// AuthSalt must be present; a NULL AuthSalt would leave loginKey as all
	// zeros, which is a predictable key. Reject instead of silently falling
	// back to a zero key.
	if !dbUser.AuthSalt.Valid || dbUser.AuthSalt.String == "" {
		// kek 已分配，需清零
		for i := range kek {
			kek[i] = 0
		}
		return apperror.Validation("auth salt is missing; vault data may be corrupted")
	}
	loginKey, err := crypto.DeriveLoginKey(password, dbUser.AuthSalt.String)
	if err != nil {
		for i := range kek {
			kek[i] = 0
		}
		return err
	}

	// defer 确保无论成功或失败都清零敏感密钥切片（vault 已持有副本）
	var masterKey []byte
	defer func() {
		for i := range kek {
			kek[i] = 0
		}
		for i := range loginKey {
			loginKey[i] = 0
		}
		for i := range masterKey {
			masterKey[i] = 0
		}
	}()

	masterKey, err = crypto.UnpackAndDecrypt(dbUser.EncryptedMasterKey, kek)
	if err != nil {
		return apperror.DecryptionFailed(err)
	}

	s.vault.Unlock(masterKey, loginKey)

	go func() {
		debug.FreeOSMemory()
	}()

	return nil
}

// LoginFromSync - "connect and restore"
func (s *AuthService) LoginFromSync(ctx context.Context, serverUrl, username, password string) error {
	s.ensureGates()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	if err := validatePasswordLength(password); err != nil {
		return err
	}

	// 防御性检查：防止通过 Wails binding 直接调用绕过 UI 守卫创建重复用户
	exists, err := s.HasUser(ctx)
	if err != nil {
		// 同上：查询失败时不能按"不存在"继续，否则可能插入第二个用户行
		return err
	}
	if exists {
		return apperror.Validation("user already exists")
	}

	preflightRes, err := s.client.Preflight(ctx, serverUrl, &api.PreflightRequest{
		Username: username,
	})
	if err != nil {
		return err
	}

	kek, err := crypto.DeriveKEK(password, preflightRes.KeySalt)
	if err != nil {
		return err
	}

	// 验证服务器返回的 AuthSalt 不为空，防止空盐派生弱密钥
	if preflightRes.AuthSalt == "" {
		for i := range kek {
			kek[i] = 0
		}
		return apperror.Validation("server returned empty auth salt")
	}
	loginKey, err := crypto.DeriveLoginKey(password, preflightRes.AuthSalt)
	if err != nil {
		for i := range kek {
			kek[i] = 0
		}
		return err
	}

	// defer 确保无论成功或失败都清零敏感密钥切片（vault 已持有副本）
	var masterKey []byte
	defer func() {
		for i := range kek {
			kek[i] = 0
		}
		for i := range loginKey {
			loginKey[i] = 0
		}
		for i := range masterKey {
			masterKey[i] = 0
		}
	}()

	loginKeyBase64 := base64.StdEncoding.EncodeToString(loginKey)
	authRes, err := s.client.Login(ctx, serverUrl, &api.LoginRequest{
		Username: username,
		LoginKey: loginKeyBase64,
	})
	if err != nil {
		return err
	}

	masterKey, err = crypto.UnpackAndDecrypt(preflightRes.EncryptedMasterKey, kek)
	if err != nil {
		return apperror.DecryptionFailed(err)
	}

	epochZero := timeutil.Epoch()
	err = s.q.CreateUser(ctx, dbgen.CreateUserParams{
		ID:                 uuid.New().String(),
		Username:           username,
		KeySalt:            preflightRes.KeySalt,
		AuthSalt:           sql.NullString{String: preflightRes.AuthSalt, Valid: true},
		EncryptedMasterKey: preflightRes.EncryptedMasterKey,
		ServerUrl:          sql.NullString{String: serverUrl, Valid: true},
		LastSyncTime:       sql.NullString{String: epochZero, Valid: true},
	})
	if err != nil {
		// 唯一索引兜底：并发登录/注册时第二个 INSERT 会因 username 唯一约束失败
		if isUniqueViolation(err) {
			return apperror.Validation("user already exists")
		}
		return err
	}

	s.client.SetToken(authRes.AccessToken)
	s.vault.Unlock(masterKey, loginKey)
	s.resetLoginFailures()

	// 从云端登录后同样切回服务器同步：
	// 本地可能残留上一个账户/上一次使用 WebDAV 的配置。
	s.activateServerSync()

	go func() {
		debug.FreeOSMemory()
	}()

	return nil
}

// activateServerSync 把持久化的同步方式切回服务器同步。
//
// 用户可能先用 WebDAV，之后再登录/注册到同步服务器。SyncService 只按
// settings.sync_method 分支，若不重置该字段，新服务器地址完全不生效，
// 同步仍会走旧的 WebDAV 通道（设置页也会把 WebDAV 显示为当前方式）。
func (s *AuthService) activateServerSync() {
	if s.settingsSvc == nil {
		return
	}
	current, err := s.settingsSvc.GetSettings()
	if err != nil {
		slog.Warn("failed to read settings while switching sync method", "error", err)
		return
	}
	if current.SyncMethod == "server" {
		return
	}
	current.SyncMethod = "server"
	if err := s.settingsSvc.SaveSettings(current); err != nil {
		slog.Warn("failed to switch sync method to server", "error", err)
	}
}

func (s *AuthService) RegisterOnServer(ctx context.Context, serverURL string) error {
	user, err := s.q.GetUser(ctx)
	if err != nil {
		return err
	}

	loginKey, err := s.vault.GetLoginKey()
	if err != nil {
		return err
	}
	defer func() {
		for i := range loginKey {
			loginKey[i] = 0
		}
	}()

	// 与本地登录一致：NULL/空 AuthSalt 会让 LoginKey 变成可预测的弱密钥，
	// 注册到服务器后该账户将永久使用空盐派生凭据。数据损坏时应拒绝而不是继续。
	if !user.AuthSalt.Valid || user.AuthSalt.String == "" {
		return apperror.Validation("auth salt is missing; vault data may be corrupted")
	}

	authRes, err := s.client.Register(ctx, serverURL, &api.RegisterRequest{
		Username:           user.Username,
		AuthSalt:           user.AuthSalt.String,
		KeySalt:            user.KeySalt,
		EncryptedMasterKey: user.EncryptedMasterKey,
		LoginKey:           base64.StdEncoding.EncodeToString(loginKey),
	})
	if err != nil {
		return err
	}

	// 切换服务器前暂停后台同步，并等待在途同步结束：
	// 若此时仍有针对旧服务器的同步在跑，它会在下方把 LastSyncTime 写成旧服务器的
	// 游标（晚于 epoch），导致新服务器上的全量同步被跳过，本地既有数据永不上传。
	// 注册已完成后再暂停，避免把网络请求的耗时计入同步阻塞时间。
	if s.syncPauser != nil {
		resume := s.syncPauser.PauseSync()
		defer resume()
	}

	// 必须在暂停同步之后才换 token：若提前 SetToken，仍在向旧服务器同步的请求
	// 重试时会读到新服务器的 token 并作为 Bearer 发给旧服务器（跨服务器凭据泄漏），
	// 旧服务器返回 401 时还会把新 token 一并 ClearToken 清掉。
	s.client.SetToken(authRes.AccessToken)

	epochZero := timeutil.Epoch()
	err = s.q.UpdateUserServerUrl(ctx, dbgen.UpdateUserServerUrlParams{
		ServerUrl:    sql.NullString{String: serverURL, Valid: true},
		LastSyncTime: sql.NullString{String: epochZero, Valid: true},
		ID:           user.ID,
	})
	if err != nil {
		return err
	}

	// 注册成功后显式切回服务器同步，避免遗留的 WebDAV 配置继续生效
	s.activateServerSync()

	go func() {
		debug.FreeOSMemory()
	}()

	return nil
}

// SetEphemeralCleaner 注册 WipeData 时执行的非数据库清理（会话日志、临时文件等）。
//
//wails:ignore 仅由后端装配（main.go）调用，参数是函数类型无法 JSON 序列化
func (s *AuthService) SetEphemeralCleaner(cleaner func() error) {
	s.ephemeralCleaner = cleaner
}

func (s *AuthService) WipeData(ctx context.Context) error {
	// 擦除期间暂停后台同步：在途同步读到的是擦除前的条目，会把它们推回服务器，
	// 使已被用户清除的数据残留在云端
	if s.syncPauser != nil {
		resume := s.syncPauser.PauseSync()
		defer resume()
	}

	// 锁顺序：syncGate → stateMu → dataGate → DB 事务（与 Login/LockVault/saveItem 一致）。
	s.ensureGates()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()

	// 先阻止新的条目写入并等待在途保存完成，再执行清库事务：
	// 否则在事务提交前已 GetMasterKey 的并发 saveItem 会在事务提交后插入一行旧密钥密文，
	// 造成擦除后仍残留无法解密（甚至会被上传到云端）的孤儿数据。
	if s.dataGate != nil {
		s.dataGate.Lock()
		defer s.dataGate.Unlock()
	}

	// 先断开所有 SSH 会话和端口转发，确保擦除数据后无活跃远程连接
	// 用 recover 保护，确保即使断开失败也能继续执行数据擦除
	if s.sshDisconn != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					// 记录但继续执行 wipe
				}
			}()
			s.sshDisconn.DisconnectAll()
		}()
	}

	// 使用事务确保完全清除，避免出现 blob 已删但用户还在的半清除状态
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	qtx := s.q.WithTx(tx)
	if err := qtx.WipeBlobs(ctx); err != nil {
		return err
	}
	// 冲突记录引用的是已加密的 blob 副本，必须与 blob 一并清除，
	// 否则残留的冲突会指向不存在的数据
	if err := qtx.WipeConflicts(ctx); err != nil {
		return err
	}
	if err := qtx.WipeUsers(ctx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}

	s.vault.Lock()
	s.client.ClearToken()
	// 旧账户累积的失败锁定不能延续到擦除后新建的保险库（否则新密码也会被误拒数分钟）
	s.resetLoginFailures()

	// 同时清除 WebDAV 凭据：否则登录另一个账户后，同步可能沿用旧地址与
	// 旧密码去拉取/回写上一账户的数据。
	if s.settingsSvc != nil {
		if err := s.settingsSvc.ClearWebDAVConfig(); err != nil {
			slog.Warn("failed to clear WebDAV config after wipe", "error", err)
		}
	}

	// 数据库之外的敏感残留：会话日志可能包含用户输入的口令，外部编辑的临时
	// 目录存有远端文件副本。擦除已完成，清理失败只记录告警，不回滚用户数据。
	if s.ephemeralCleaner != nil {
		if err := s.ephemeralCleaner(); err != nil {
			slog.Warn("failed to clean up ephemeral files after wipe", "error", err)
		}
	}

	return nil
}

func (s *AuthService) LockVault() {
	// 与 WipeData 一致先拿同步写锁：否则锁定瞬间正在 Authenticate 的在途同步会在
	// HTTP 返回后重新 SetToken，把有效云端 Token 在锁定期间重新留在内存并继续同步。
	if s.syncPauser != nil {
		resume := s.syncPauser.PauseSync()
		defer resume()
	}

	s.ensureGates()
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	s.vault.Lock()
	s.client.ClearToken()
}

// DisconnectCloud removes the cloud server association from the local vault.
// The vault stays unlocked and all data remains; only the server URL is
// cleared and the auth token discarded. Auto-sync should be stopped by the
// caller (SyncService.StopAutoSync) before invoking this.
func (s *AuthService) DisconnectCloud(ctx context.Context) error {
	// 断开云端前暂停后台同步：否则在途同步可能在本函数清空 ServerUrl /
	// LastSyncTime 之后写回 LastSyncTime，或继续向旧服务器推送数据，
	// 覆盖用户刚完成的"断开云"状态。
	if s.syncPauser != nil {
		resume := s.syncPauser.PauseSync()
		defer resume()
	}

	user, err := s.q.GetUser(ctx)
	if err != nil {
		return err
	}

	err = s.q.UpdateUserServerUrl(ctx, dbgen.UpdateUserServerUrlParams{
		ServerUrl:    sql.NullString{Valid: false},
		LastSyncTime: sql.NullString{Valid: false},
		ID:           user.ID,
	})
	if err != nil {
		return err
	}

	s.client.ClearToken()
	return nil
}

func (s *AuthService) GetCurrentUser(ctx context.Context) (*UserInfo, error) {
	user, err := s.q.GetUser(ctx)
	if err != nil {
		return nil, err
	}

	url := ""
	if user.ServerUrl.Valid {
		url = user.ServerUrl.String
	}

	return &UserInfo{
		Username:  user.Username,
		ServerURL: url,
	}, nil
}

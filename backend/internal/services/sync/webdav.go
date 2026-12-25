package sync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"terminator-desktop/backend/internal/crypto"
	"terminator-desktop/backend/internal/dbgen"
	"terminator-desktop/backend/internal/timeutil"
	"terminator-desktop/backend/internal/webdav"
)

// WebDAVConfig WebDAV 同步配置
type WebDAVConfig struct {
	URL      string
	Username string
	Password string
}

// syncFileName WebDAV 上存放同步数据的文件名
const syncFileName = "syncdata.enc"

// webdavBlob 是 WebDAV 同步数据包中单个 blob 的结构
type webdavBlob struct {
	ID        string `json:"id"`
	Blob      string `json:"blob"`       // base64 密文
	UpdatedAt string `json:"updated_at"` // RFC3339Nano
	IsDeleted bool   `json:"is_deleted"`
}

// webdavSyncData 是加密前打包的整体结构
type webdavSyncData struct {
	Blobs    []webdavBlob `json:"blobs"`
	SyncTime string       `json:"sync_time"` // RFC3339Nano
}

// syncWebDAV 执行 WebDAV 全量同步
func (s *SyncService) syncWebDAV(ctx context.Context, cfg WebDAVConfig) error {
	masterKey, err := s.vault.GetMasterKey()
	if err != nil {
		return err
	}
	defer func() {
		for i := range masterKey {
			masterKey[i] = 0
		}
	}()

	// 读取上次同步游标，作为「本轮之前已经同步过」的时间下界。
	// 同一条目的两端时间戳都晚于该下界且密文不同，说明双方各自改过同一项。
	user, err := s.q.GetUser(ctx)
	if err != nil {
		return fmt.Errorf("读取用户信息失败: %w", err)
	}
	lastSyncString := ""
	if user.LastSyncTime.Valid {
		lastSyncString = user.LastSyncTime.String
	}
	baseBound := timeutil.SinceBound(lastSyncString)

	syncFileURL, err := buildSyncFileURL(cfg.URL)
	if err != nil {
		return fmt.Errorf("构造 WebDAV 同步文件 URL 失败: %w", err)
	}

	// 1. 读取本地所有 blob（包括已删除的墓碑记录）
	localBlobs, err := s.loadAllLocalBlobs(ctx)
	if err != nil {
		return fmt.Errorf("读取本地 blob 失败: %w", err)
	}

	// 2. GET 远端文件
	remoteCiphertext, remoteETag, remoteLastModified, err := webdav.GetFile(ctx, syncFileURL, cfg.Username, cfg.Password)
	if err != nil {
		return fmt.Errorf("获取远端同步文件失败: %w", err)
	}

	// 3. 解析远端数据（若存在）
	remoteBlobs := map[string]webdavBlob{}
	remoteSyncTime := ""
	if len(remoteCiphertext) > 0 {
		plainJSON, err := crypto.UnpackAndDecrypt(string(remoteCiphertext), masterKey)
		if err != nil {
			return fmt.Errorf("解密远端同步数据失败: %w", err)
		}

		var remoteData webdavSyncData
		if err = json.Unmarshal(plainJSON, &remoteData); err != nil {
			return fmt.Errorf("解析远端同步数据失败: %w", err)
		}
		remoteSyncTime = remoteData.SyncTime

		for _, rb := range remoteData.Blobs {
			if strings.TrimSpace(rb.ID) == "" {
				continue
			}
			parsed, perr := timeutil.Parse(rb.UpdatedAt)
			if perr != nil {
				// 非法时间戳条目直接跳过：写入 updated_at 文本列后会破坏字典序比较，
				// 导致后续真正更新的副本被 UpsertBlobIfNewer 永久拒绝。
				continue
			}
			rb.UpdatedAt = timeutil.Format(parsed)
			remoteBlobs[rb.ID] = rb
		}
	}

	// 远端包在上次同步后是否被重新上传过：
	// 本地 last_sync_time 记录的是上一轮 PUT 完成时刻，而包内 SyncTime 是 PUT 方打包时刻。
	// 若包内 SyncTime 仍不晚于 last_sync_time，说明 WebDAV 上这个包就是我们上一轮
	// 自己写上去的那个包（里面的 rb 并非新出现的远端修改），本地与 rb 密文不同必然是
	// 本地在上次同步后新改的（例如用户刚解决冲突选了本地）——直接由本地覆盖上传即可，
	// 不能再次报冲突，否则刚删掉的冲突会在下一轮原地复活。
	remotePackageChanged := true
	if st, serr := timeutil.Parse(remoteSyncTime); serr == nil && lastSyncString != "" {
		if lst, lerr := timeutil.Parse(lastSyncString); lerr == nil {
			remotePackageChanged = st.After(lst)
		}
	}

	// 4. 合并：本地为基准，远端较新者覆盖
	merged := make(map[string]webdavBlob, len(localBlobs)+len(remoteBlobs))
	localDBWrites := make([]dbgen.UpsertBlobIfNewerParams, 0)

	for id, lb := range localBlobs {
		at := lb.UpdatedAt
		if t, perr := timeutil.Parse(at); perr == nil {
			at = timeutil.Format(t)
		}
		merged[id] = webdavBlob{
			ID:        lb.ID,
			Blob:      lb.Blob,
			UpdatedAt: at,
			IsDeleted: lb.IsDeleted,
		}
	}

	// 冲突检测：同一条目在本轮之前两端都被各自改动过，且密文不同，
	// 说明双方分别编辑了同一项。无论哪一端胜出，另一端的修改都会被覆盖，
	// 因此留存双方副本交由用户选择；胜者仍按较新者写回，界面不因冲突而停摆。
	hasConflicts := false
	for id, rb := range remoteBlobs {
		local, ok := merged[id]
		if !ok {
			merged[id] = rb
			localDBWrites = append(localDBWrites, dbgen.UpsertBlobIfNewerParams{
				ID:        rb.ID,
				Blob:      rb.Blob,
				UpdatedAt: rb.UpdatedAt,
				IsDeleted: rb.IsDeleted,
			})
			continue
		}

		if local.Blob == rb.Blob {
			// 两端密文已经收敛一致：清除残留的已过期冲突记录，避免幽灵徽标永久存在
			if err = s.q.DeleteConflict(ctx, id); err != nil {
				return fmt.Errorf("清理已收敛的冲突记录失败 (id=%s): %w", id, err)
			}
		} else if (remotePackageChanged || lastSyncString == "") &&
			isConcurrentEdit(local.Blob, rb.Blob, local.UpdatedAt, rb.UpdatedAt, baseBound) {
			if err = s.recordConflict(ctx, dbgen.UpsertConflictParams{
				BlobID:          id,
				LocalBlob:       local.Blob,
				RemoteBlob:      rb.Blob,
				LocalUpdatedAt:  local.UpdatedAt,
				RemoteUpdatedAt: rb.UpdatedAt,
				LocalDeleted:    local.IsDeleted,
				RemoteDeleted:   rb.IsDeleted,
			}); err != nil {
				return fmt.Errorf("记录同步冲突失败 (id=%s): %w", id, err)
			}
			hasConflicts = true
		}

		if remoteWins(local, rb) {
			merged[id] = rb
			localDBWrites = append(localDBWrites, dbgen.UpsertBlobIfNewerParams{
				ID:        rb.ID,
				Blob:      rb.Blob,
				UpdatedAt: rb.UpdatedAt,
				IsDeleted: rb.IsDeleted,
			})
		}
	}

	// 5. 将远端较新的条目写回本地 DB
	// 必须使用 UpsertBlobIfNewer：上面的合并基于同步开始时的快照，GET 远端
	// 文件与写回之间用户可能又保存了同一主机。无条件 Upsert 会用远端旧副本
	// 覆盖这份新编辑，而且不产生冲突记录（冲突检测比较的仍是旧快照）。
	hasRemoteUpdates := len(localDBWrites) > 0
	for _, p := range localDBWrites {
		if err = s.q.UpsertBlobIfNewer(ctx, p); err != nil {
			return fmt.Errorf("写回本地 blob 失败 (id=%s): %w", p.ID, err)
		}
	}

	// 6. 检查本地是否有比远端更新的数据（含删除操作）
	//    不能仅比较数量，因为软删除不改变数量
	hasLocalUpdates := false
	localMap := make(map[string]dbgen.EncryptedBlob, len(localBlobs))
	for _, lb := range localBlobs {
		localMap[lb.ID] = lb
	}
	for _, rb := range remoteBlobs {
		lb, exists := localMap[rb.ID]
		if !exists {
			// 远端有本地不存在的条目（hasRemoteUpdates 已在此场景为 true，
			// 此处冗余标记不影响逻辑，但保留以防上游逻辑变化）
			hasLocalUpdates = true
			break
		}
		if !sameTimestamp(lb.UpdatedAt, rb.UpdatedAt) || lb.IsDeleted != rb.IsDeleted {
			hasLocalUpdates = true // 本地有更新或删除
			break
		}
	}
	if len(localBlobs) != len(remoteBlobs) {
		hasLocalUpdates = true // 数量不同，一定有变更
	}

	// 如果本地和远端数据完全一致（无变更），跳过上传；
	// 但本轮若记录了冲突，仍需通知界面刷新冲突列表
	if !hasRemoteUpdates && !hasLocalUpdates {
		if hasConflicts {
			s.emitter.EmitUpdatesAvailable()
		}
		s.emitter.EmitStatus(SyncStatusSuccess)
		return nil
	}

	// 7. 打包合并后的数据并加密上传
	syncData := webdavSyncData{
		Blobs:    make([]webdavBlob, 0, len(merged)),
		SyncTime: timeutil.Now(),
	}
	for _, b := range merged {
		syncData.Blobs = append(syncData.Blobs, b)
	}

	jsonBytes, err := json.Marshal(syncData)
	if err != nil {
		return fmt.Errorf("序列化同步数据失败: %w", err)
	}

	packedBase64, err := crypto.EncryptAndPack(jsonBytes, masterKey)
	if err != nil {
		return fmt.Errorf("加密同步数据失败: %w", err)
	}

	// 远端文件已存在，但服务端既未返回 ETag 也未返回 Last-Modified：无法做任何
	// 并发保护，无条件 PUT 会在多端并发同步时静默互相覆盖。宁可报错中止，
	// 也不要在无保护的情况下覆盖远端数据。
	if len(remoteCiphertext) > 0 && remoteETag == "" && remoteLastModified == "" {
		return fmt.Errorf("WebDAV 服务端未返回 ETag 或 Last-Modified，无法安全地覆盖远端同步文件，已中止以避免多端并发覆盖")
	}

	_, err = webdav.PutFile(ctx, syncFileURL, cfg.Username, cfg.Password, []byte(packedBase64), remoteETag, remoteLastModified)
	if err != nil {
		var pfErr *webdav.PreconditionFailedError
		if errors.As(err, &pfErr) {
			return fmt.Errorf("WebDAV 同步冲突，远端文件已被修改，将下次重试: %w", err)
		}
		return fmt.Errorf("上传同步数据失败: %w", err)
	}

	// 更新本地最后同步时间
	nowStr := timeutil.Now()
	if err = s.q.UpdateUserLastSyncTime(ctx, dbgen.UpdateUserLastSyncTimeParams{
		LastSyncTime: sql.NullString{String: nowStr, Valid: true},
		ID:           user.ID,
	}); err != nil {
		return fmt.Errorf("更新最后同步时间失败: %w", err)
	}

	if hasRemoteUpdates || hasConflicts {
		s.emitter.EmitUpdatesAvailable()
	}

	s.emitter.EmitStatus(SyncStatusSuccess)
	return nil
}

// loadAllLocalBlobs 读取本地所有 blob（包括已删除的墓碑记录），按 ID 去重。
// GetBlobsSince(epoch) 已返回全部记录（含已删除），无需再调 GetActiveBlobs。
func (s *SyncService) loadAllLocalBlobs(ctx context.Context) (map[string]dbgen.EncryptedBlob, error) {
	result := make(map[string]dbgen.EncryptedBlob)

	epoch := timeutil.Epoch()
	allBlobs, err := s.q.GetBlobsSince(ctx, epoch)
	if err != nil {
		return nil, err
	}
	for _, b := range allBlobs {
		result[b.ID] = b
	}

	return result, nil
}

// buildSyncFileURL 将 WebDAV 基础 URL 和同步文件名拼接成完整 URL
func buildSyncFileURL(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		// 不 %w 包装 url.Parse 原始错误：其中包含未脱敏的完整 URL（可能含明文密码）
		return "", fmt.Errorf("无效的 WebDAV URL（%s）", webdav.RedactURL(baseURL))
	}
	u = u.JoinPath(syncFileName)
	return u.String(), nil
}

// remoteWins 判断 WebDAV 冲突合并时远端条目是否应覆盖本地条目。
//
// 仅当远端严格更新时覆盖；时间戳相同时保留本地（本地为基准），
// 避免多端在同一时刻写入导致反复互相覆盖。
// 时间戳解析失败时退化为零值，使可解析的一方胜出，不中断整轮同步。
func remoteWins(local, remote webdavBlob) bool {
	return parseTimeOrZero(remote.UpdatedAt).After(parseTimeOrZero(local.UpdatedAt))
}

// parseTimeOrZero 解析 RFC3339 时间字符串，失败时返回零值。
// 单条脏数据不应中断整轮同步，退化为零值后由较新的一方胜出。
func parseTimeOrZero(s string) time.Time {
	t, err := timeutil.Parse(s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// sameTimestamp 按时间值比较两个时间戳字符串，兼容旧版可变宽度格式与当前定长格式。
// 二者表示同一时刻但字符串不同时（如 ".5Z" 与 ".500000000Z"）视为相同，
// 避免无变更时的冗余上传；任一无法解析时退化为字符串比较。
func sameTimestamp(a, b string) bool {
	ta, errA := timeutil.Parse(a)
	tb, errB := timeutil.Parse(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return ta.Equal(tb)
}

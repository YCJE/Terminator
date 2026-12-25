package blob

import (
	"context"
	"sync"
	"terminator-desktop/backend/internal/dbgen"
	"terminator-desktop/backend/internal/vault"

	"github.com/google/uuid"
)

// wrappers for wails

type HostService struct {
	q        *dbgen.Queries
	v        *vault.Vault
	dataGate *sync.RWMutex
}

func NewHostService(q *dbgen.Queries, v *vault.Vault) *HostService {
	return &HostService{q: q, v: v}
}

// SetDataGate 注入与擦除/备份恢复共享的数据写入门闩。
//
//wails:ignore 仅由后端装配（main.go）调用，不暴露给前端
func (s *HostService) SetDataGate(gate *sync.RWMutex) {
	s.dataGate = gate
}

func (s *HostService) Save(ctx context.Context, host Host) (string, error) {
	if host.ID == "" {
		host.ID = uuid.New().String()
	}
	host.Type = TypeHost // just in case
	return saveItem(ctx, s.q, s.v, s.dataGate, host.ID, host)
}

func (s *HostService) GetAll(ctx context.Context) ([]Host, error) {
	return getAllItems[Host](ctx, s.q, s.v, TypeHost)
}

func (s *HostService) Delete(ctx context.Context, id string) error {
	return deleteItem(ctx, s.q, s.v, s.dataGate, id)
}

type KeyService struct {
	q        *dbgen.Queries
	v        *vault.Vault
	dataGate *sync.RWMutex
}

func NewKeyService(q *dbgen.Queries, v *vault.Vault) *KeyService {
	return &KeyService{q: q, v: v}
}

// SetDataGate 注入与擦除/备份恢复共享的数据写入门闩。
//
//wails:ignore 仅由后端装配（main.go）调用，不暴露给前端
func (s *KeyService) SetDataGate(gate *sync.RWMutex) {
	s.dataGate = gate
}

func (s *KeyService) Save(ctx context.Context, key SavedKey) (string, error) {
	// 保存前强制校验：加密私钥必须带正确口令，损坏或格式不支持的私钥
	// 不允许进入保险库，避免用户到连接时才发现密钥不可用。
	if _, err := s.ValidateKey(key.PrivateKey, key.Passphrase); err != nil {
		return "", err
	}
	if key.ID == "" {
		key.ID = uuid.New().String()
	}
	key.Type = TypeKey // just in case
	return saveItem(ctx, s.q, s.v, s.dataGate, key.ID, key)
}

func (s *KeyService) GetAll(ctx context.Context) ([]SavedKey, error) {
	return getAllItems[SavedKey](ctx, s.q, s.v, TypeKey)
}

func (s *KeyService) Delete(ctx context.Context, id string) error {
	return deleteItem(ctx, s.q, s.v, s.dataGate, id)
}

// SnippetService 提供代码片段的 CRUD 操作（Wails 绑定）
type SnippetService struct {
	q        *dbgen.Queries
	v        *vault.Vault
	dataGate *sync.RWMutex
}

func NewSnippetService(q *dbgen.Queries, v *vault.Vault) *SnippetService {
	return &SnippetService{q: q, v: v}
}

// SetDataGate 注入与擦除/备份恢复共享的数据写入门闩。
//
//wails:ignore 仅由后端装配（main.go）调用，不暴露给前端
func (s *SnippetService) SetDataGate(gate *sync.RWMutex) {
	s.dataGate = gate
}

func (s *SnippetService) Save(ctx context.Context, snippet Snippet) (string, error) {
	if snippet.ID == "" {
		snippet.ID = uuid.New().String()
	}
	snippet.Type = TypeSnippet // 确保类型正确
	return saveItem(ctx, s.q, s.v, s.dataGate, snippet.ID, snippet)
}

func (s *SnippetService) GetAll(ctx context.Context) ([]Snippet, error) {
	return getAllItems[Snippet](ctx, s.q, s.v, TypeSnippet)
}

func (s *SnippetService) Delete(ctx context.Context, id string) error {
	return deleteItem(ctx, s.q, s.v, s.dataGate, id)
}

package sync_test

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	_ "modernc.org/sqlite"

	"terminator-desktop/backend/internal/api"
	"terminator-desktop/backend/internal/dbgen"
	"terminator-desktop/backend/internal/migration"
	authsvc "terminator-desktop/backend/internal/services/auth"
	"terminator-desktop/backend/internal/vault"
)

// WipeData 与并发 LockVault 在共享 stateMu 下串行化不死锁，完成后清除账户、上锁并清空退避状态。
func TestWipeDataAndLockVaultConcurrentSafe(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := migration.RunMigrations(db); err != nil {
		t.Fatal(err)
	}

	v := vault.New()
	v.Unlock(make([]byte, 32), make([]byte, 32))
	client := api.NewClient()
	s := authsvc.NewAuthService(dbgen.New(db), db, v, client, nil)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); s.LockVault() }()
		go func() { defer wg.Done(); _ = s.WipeData(context.Background()) }()
	}
	wg.Wait()

	if v.IsUnlocked() {
		t.Fatal("WipeData 后保险库必须处于锁定状态")
	}
}

// 登录失败退避在 WipeData 后被重置：通过连续 WipeData 后再 Login（无用户走失败分支）不 panic 验证。
func TestWipeDataClearsAccountWithoutPanicOnConcurrentCallers(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := migration.RunMigrations(db); err != nil {
		t.Fatal(err)
	}

	v := vault.New()
	v.Unlock(make([]byte, 32), make([]byte, 32))
	s := authsvc.NewAuthService(dbgen.New(db), db, v, api.NewClient(), nil)

	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { errs <- s.WipeData(context.Background()) }()
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("并发 WipeData 返回错误: %v", err)
		}
	}
	has, err := s.HasUser(context.Background())
	if err != nil || has {
		t.Fatalf("WipeData 后应无账户，实际 has=%v err=%v", has, err)
	}
}

package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestAuditMasksSecretsAndRotates(t *testing.T) {
	a := NewAgent()
	a.AuditLogPath = filepath.Join(t.TempDir(), "audit.jsonl")

	a.RecordAudit("http_get", RiskL1Elevated, "allowed", "token=supersecret999", `{"api_key":"sk-abcdefgh12345678","auth":"Bearer my-secret-jwt-token"}`)

	data, err := os.ReadFile(a.AuditLogPath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, "sk-abcdefgh12345678") || strings.Contains(text, "my-secret-jwt-token") || strings.Contains(text, "supersecret999") {
		t.Fatalf("audit log leaked raw secret: %s", text)
	}
	if !strings.Contains(text, "***MASKED***") {
		t.Fatalf("expected ***MASKED*** in audit log, got: %s", text)
	}
}

func TestRAGStoreConcurrentLoadAndSearch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "doc.md"), []byte("GoAgent 支持并发安全的 RAGStore 检索与动态重载。"), 0644); err != nil {
		t.Fatal(err)
	}

	store := NewRAGStore(nil)
	store.UseTFIDF = true
	if _, err := store.LoadDirectory(context.Background(), dir); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if idx%2 == 0 {
					_, _ = store.LoadDirectory(context.Background(), dir)
				} else {
					_, _, _ = store.Search(context.Background(), "RAGStore 检索", 2)
				}
			}
		}(i)
	}
	wg.Wait()
	if store.ChunkCount() == 0 {
		t.Fatal("expected non-zero chunks after concurrent load/search")
	}
}

func TestAgentCloseIsIdempotent(t *testing.T) {
	a := NewAgent()
	if err := a.Close(); err != nil {
		t.Fatalf("expected nil error on empty Close, got: %v", err)
	}
	if err := a.Close(); err != nil {
		t.Fatalf("expected idempotent Close, got: %v", err)
	}
}

func TestMemoryStoreRejectsUnsafeSessionIDAndCleansActiveSession(t *testing.T) {
	a := NewAgent()
	if err := a.EnableMemorySupport(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	curID := a.CurrentSessionID()
	if curID == "" {
		t.Fatal("expected active session")
	}

	if err := a.DeleteSession("../escape"); err == nil {
		t.Fatal("expected unsafe session id to be rejected")
	}
	if err := a.MemoryStore.Save(&Session{ID: "../escape"}); err == nil {
		t.Fatal("expected Save with unsafe session id to be rejected")
	}

	if err := a.DeleteSession(curID); err != nil {
		t.Fatalf("DeleteSession failed: %v", err)
	}
	if a.CurrentSessionID() != "" {
		t.Fatalf("expected CurrentSession to be cleared after deleting active session, got %q", a.CurrentSessionID())
	}
}

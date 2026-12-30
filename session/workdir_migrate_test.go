package session

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRecoverExistingDirPath(t *testing.T) {
	root := t.TempDir()
	newRoot := filepath.Join(root, "mini-code-work")
	want := filepath.Join(newRoot, "worker-project_ai")
	if err := os.MkdirAll(want, 0o755); err != nil {
		t.Fatalf("mkdir want: %v", err)
	}
	old := filepath.Join(root, "mini_code-work", "worker-project_ai")
	if got := recoverExistingDirPath(old); got != want {
		t.Fatalf("recovered path = %q, want %q", got, want)
	}
	if got := recoverExistingDirPath(want); got != want {
		t.Fatalf("existing path changed: %q", got)
	}
	if got := recoverExistingDirPath(filepath.Join(root, "does-not-exist", "sub")); got != "" {
		t.Fatalf("missing path should stay unrecovered, got %q", got)
	}
	// Ambiguous siblings must not be guessed.
	if err := os.MkdirAll(filepath.Join(root, "foo-bar"), 0o755); err != nil {
		t.Fatalf("mkdir foo-bar: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "foo_bar"), 0o755); err != nil {
		t.Fatalf("mkdir foo_bar: %v", err)
	}
	if got := recoverExistingDirPath(filepath.Join(root, "foo-bar", "x")); got != "" {
		// foo-bar exists as the first segment, its missing child x has no match.
		if got != "" {
			t.Fatalf("missing child should not resolve, got %q", got)
		}
	}
}

func TestSessionStoreMigratesMissingWorkDirsOnOpen(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "agent.db")
	newRoot := filepath.Join(root, "mini-code-work")
	newSessionDir := filepath.Join(newRoot, "worker-project_ai")
	newWorkerDir := filepath.Join(newRoot, "worker-df1c0021")
	if err := os.MkdirAll(newSessionDir, 0o755); err != nil {
		t.Fatalf("mkdir session dir: %v", err)
	}
	if err := os.MkdirAll(newWorkerDir, 0o755); err != nil {
		t.Fatalf("mkdir worker dir: %v", err)
	}
	legacySessionDir := filepath.Join(root, "mini_code-work", "worker-project_ai")
	legacyWorkerDir := filepath.Join(root, "mini_code-work", "worker-df1c0021")

	store, err := NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	rec := NewSessionRecord("legacy path", "build", legacySessionDir, "")
	rec.Metadata = map[string]interface{}{workerDirMetaKey: legacySessionDir}
	if err := store.Create(rec); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if err := store.CreateWorker(&WorkerRecord{Name: "legacy worker", WorkDir: legacyWorkerDir}); err != nil {
		t.Fatalf("create worker: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	// Reopening the store runs the startup work-dir migration.
	reopened, err := NewSessionStore(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { reopened.Close() })

	gotSession, err := reopened.Get(rec.SessionID)
	if err != nil || gotSession == nil {
		t.Fatalf("get session: %v", err)
	}
	if gotSession.WorkDir != newSessionDir {
		t.Fatalf("session work_dir = %q, want %q", gotSession.WorkDir, newSessionDir)
	}
	if metaDir, _ := gotSession.Metadata[workerDirMetaKey].(string); metaDir != newSessionDir {
		t.Fatalf("metadata worker_dir = %q, want %q", metaDir, newSessionDir)
	}
	workers, err := reopened.ListWorkers()
	if err != nil {
		t.Fatalf("list workers: %v", err)
	}
	found := false
	for _, w := range workers {
		if w.Name == "legacy worker" {
			found = true
			if w.WorkDir != newWorkerDir {
				t.Fatalf("worker work_dir = %q, want %q", w.WorkDir, newWorkerDir)
			}
		}
	}
	if !found {
		t.Fatalf("legacy worker not found")
	}
	if _, err := os.Stat(filepath.Join(root, "mini_code-work")); !os.IsNotExist(err) {
		t.Fatalf("legacy root must not be created by migration: %v", err)
	}
}

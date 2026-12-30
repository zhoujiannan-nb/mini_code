package channels

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureWorkspaceDir(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "mini-code-work")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatalf("mkdir parent: %v", err)
	}
	// Existing parent: missing workspace is recreated.
	wd := filepath.Join(parent, "worker-a")
	ensureWorkspaceDir(wd)
	if st, err := os.Stat(wd); err != nil || !st.IsDir() {
		t.Fatalf("workspace was not created: %v", err)
	}
	// Missing parent (stale renamed/deleted root): must not be resurrected.
	stale := filepath.Join(root, "mini_code-work", "worker-a")
	ensureWorkspaceDir(stale)
	if _, err := os.Stat(filepath.Join(root, "mini_code-work")); !os.IsNotExist(err) {
		t.Fatalf("stale workspace root must not be recreated: %v", err)
	}
}

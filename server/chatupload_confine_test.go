package server

import (
	"os"
	"path/filepath"
	"testing"
)

// An agent can write its own run directory, so it can replace uploads/ with a link
// to somewhere it cannot normally write. The server runs as root: following that
// link turns "attach a file to my chat" into "plant a file in skills/".
func TestEnsureUploadDirRefusesEscapingSymlink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "data") // the server's work dir: the confinement boundary
	runDir := filepath.Join(root, "tasks", "1", "main")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "skills") // a sibling tree the agent must not reach
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(runDir, "uploads")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	if got, err := ensureUploadDir(root, runDir); err == nil {
		t.Fatalf("escaping upload symlink accepted, dir=%q", got)
	}
	// It must not have created a directory at the link target either.
	entries, err := os.ReadDir(outside)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("server wrote into the symlink target: %v", entries)
	}
}

func TestEnsureUploadDirCreatesAndReuses(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "tasks", "1", "main")

	dir, err := ensureUploadDir(root, runDir)
	if err != nil {
		t.Fatalf("fresh run dir rejected: %v", err)
	}
	want := filepath.Join(runDir, "uploads")
	if dir != want {
		t.Fatalf("dir = %q, want %q", dir, want)
	}
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		t.Fatalf("uploads not created as a directory: %v", err)
	}

	// Idempotent: a second upload reuses the same directory.
	again, err := ensureUploadDir(root, runDir)
	if err != nil || again != dir {
		t.Fatalf("second call = %q, %v; want %q", again, err, dir)
	}
}

// A symlink that stays inside the run directory is not an escape and must not be
// mistaken for one: the check is confinement, not "no symlinks anywhere".
func TestEnsureUploadDirAllowsInternalSymlink(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "tasks", "1", "main")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realInner := filepath.Join(runDir, "attachments")
	if err := os.MkdirAll(realInner, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realInner, filepath.Join(runDir, "uploads")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	dir, err := ensureUploadDir(root, runDir)
	if err != nil {
		t.Fatalf("internal symlink rejected: %v", err)
	}
	if dir != realInner {
		t.Fatalf("dir = %q, want the resolved %q", dir, realInner)
	}
}

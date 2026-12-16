package main

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestCleanupStaleBackupStagingRemovesOnlyTemporaryEntries(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLOUDDECK_BACKUP_DIR", root)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep"), []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	dump := filepath.Join(root, ".database-backup-123")
	if err := os.MkdirAll(filepath.Join(dump, "dump"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dump, ".pgpass"), []byte("127.0.0.1:5432:db:user:synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".restore-download-1.tar.gz", ".clouddeck-s3-encrypted-1", ".filesystem-restore-download-1.tar.gz"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	archive := "11111111-2222-4333-8444-555555555555.tar.gz"
	if err := os.WriteFile(filepath.Join(root, archive), []byte("CDBKENC2"), 0600); err != nil {
		t.Fatal(err)
	}
	// A symlink with a matching name is not followed or removed.
	if err := os.Symlink(outside, filepath.Join(root, ".clouddeck-link")); err != nil {
		t.Fatal(err)
	}

	removed, err := cleanupStaleBackupStaging()
	if err != nil {
		t.Fatal(err)
	}
	if removed != 4 {
		t.Fatalf("removed %d entries, want 4", removed)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	if len(names) != 2 || names[0] != ".clouddeck-link" || names[1] != archive {
		t.Fatalf("unexpected remaining entries %v", names)
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Fatal("cleanup followed a symlink out of the backup directory")
	}
}

func TestCleanupStaleBackupStagingToleratesMissingDirectory(t *testing.T) {
	t.Setenv("CLOUDDECK_BACKUP_DIR", filepath.Join(t.TempDir(), "absent"))
	if removed, err := cleanupStaleBackupStaging(); err != nil || removed != 0 {
		t.Fatalf("got %d, %v", removed, err)
	}
}

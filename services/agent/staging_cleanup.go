package main

import (
	"os"
	"path/filepath"
	"strings"
)

// Temporary names the agent creates inside CLOUDDECK_BACKUP_DIR. A process
// killed mid-operation (crash, OOM, SIGKILL) cannot run its deferred cleanup,
// and these entries can hold plaintext dumps or database credential files.
var stagingPrefixes = []string{
	".database-backup-",
	".database-restore-",
	".restore-download-",
	".filesystem-restore-download-",
	".clouddeck-",
}

// cleanupStaleBackupStaging removes leftover temporary entries from the backup
// directory. It runs once at agent start-up, before any command is accepted,
// so no in-flight operation can own them. Backup archives (<uuid>.tar.gz) are
// never touched.
func cleanupStaleBackupStaging() (int, error) {
	root := strings.TrimSpace(os.Getenv("CLOUDDECK_BACKUP_DIR"))
	if root == "" {
		root = "/var/lib/clouddeck-agent/backups"
	}
	if !filepath.IsAbs(root) {
		return 0, nil
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	removed := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		for _, prefix := range stagingPrefixes {
			if strings.HasPrefix(name, prefix) {
				if err := os.RemoveAll(filepath.Join(root, name)); err == nil {
					removed++
				}
				break
			}
		}
	}
	return removed, nil
}

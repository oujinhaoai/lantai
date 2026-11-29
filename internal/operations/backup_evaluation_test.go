package operations

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func TestBackupReuseEvaluationRejectsUnrelatedVerifiedBackups(t *testing.T) {
	i, first, _ := completeTestBackup(t)
	_, foreign, _ := completeTestBackup(t)
	if _, err := EvaluateBackupReuse(t.Context(), first, foreign); err == nil || !strings.Contains(err.Error(), "same instance") {
		t.Fatal("cross-instance backup comparison accepted", err)
	}
	otherKey := filepath.Join(t.TempDir(), "other-key")
	if _, err := i.Backup(t.Context(), BackupOptions{Destination: otherKey, KeyID: ids.New()}); err != nil {
		t.Fatal(err)
	}
	if _, err := EvaluateBackupReuse(t.Context(), first, otherKey); err == nil || !strings.Contains(err.Error(), "recovery key identity") {
		t.Fatal("different recovery key comparison accepted", err)
	}
}

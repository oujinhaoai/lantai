package operations

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

func TestBackupStoreIndependentPointsAndRefusal(t *testing.T) {
	if err := storeSupported(); err != nil {
		if _, e := ImportBackupStore(t.Context(), "unused", "unused"); !errors.Is(e, fsutil.ErrUnsupported) {
			t.Fatal("unsupported platform must refuse", e)
		}
		if _, e := ExportBackupStore(t.Context(), "unused", ids.New(), "unused"); !errors.Is(e, fsutil.ErrUnsupported) {
			t.Fatal("unsupported export must refuse", e)
		}
		t.Skip("store requires POSIX private directories and no-replace directory durability")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	i := backupInstance(t)
	same, _ := backupBlob(t, i, []byte("shared-synthetic"))
	old, oldPath := backupBlob(t, i, []byte("old-only-synthetic"))
	keyID := ids.New()
	key := []byte("synthetic recovery material only")
	capture := func(name string) (BackupManifest, string, RecoveryPackageInfo) {
		t.Helper()
		snapshot := filepath.Join(dir, name)
		m, e := i.Backup(t.Context(), BackupOptions{Destination: snapshot, KeyID: keyID})
		if e != nil {
			t.Fatal(e)
		}
		f := RecoveryPackagePath(snapshot)
		p, e := WriteRecoveryPackage(t.Context(), snapshot, f, keyID, func(w io.Writer) error { _, er := w.Write(key); return er })
		if e != nil {
			t.Fatal(e)
		}
		return m, f, p
	}
	a, pa, ia := capture("a")
	if err = os.Remove(filepath.Join(i.Layout().Home, filepath.FromSlash(oldPath))); err != nil {
		t.Fatal(err)
	}
	added, _ := backupBlob(t, i, []byte("new-only-synthetic"))
	b, pb, ib := capture("b")
	store := filepath.Join(dir, "store")
	first, err := ImportBackupStore(t.Context(), store, pa)
	if err != nil || first.State != "complete" || first.NewBlobCount != 2 || first.ReusedBlobCount != 0 {
		t.Fatalf("first: %+v %v", first, err)
	}
	shared := filepath.Join(store, "objects", same)
	before, err := os.Stat(shared)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ImportBackupStore(t.Context(), store, pb)
	if err != nil || second.State != "complete" || second.NewBlobCount != 1 || second.ReusedBlobCount != 1 {
		t.Fatalf("second: %+v %v (%v)", second, err, errors.Unwrap(err))
	}
	after, err := os.Stat(shared)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("shared object replaced", err)
	}
	entries, err := os.ReadDir(filepath.Join(store, "objects"))
	if err != nil || len(entries) != 3 {
		t.Fatal("actual shared object count", entries, err)
	}
	// Simulate a crash before point acceptance. Exact import may finish, but
	// export never consumes a missing COMPLETE or invents a new recovery point.
	if err = os.Remove(filepath.Join(storePointPath(store, b.BackupID), "COMPLETE")); err != nil {
		t.Fatal(err)
	}
	// Simulate an interrupted installation after the intent but before one
	// point-local entry and the COMPLETE boundary reached stable storage.
	if err = os.Remove(filepath.Join(storePointPath(store, b.BackupID), "entries", "000000")); err != nil {
		t.Fatal(err)
	}
	incomplete := filepath.Join(dir, "incomplete.lantai")
	if _, err = ExportBackupStore(t.Context(), store, b.BackupID, incomplete); err == nil {
		t.Fatal("incomplete point exported")
	}
	if _, err = os.Stat(incomplete); !os.IsNotExist(err) {
		t.Fatal("incomplete final path exists")
	}
	retry, err := ImportBackupStore(t.Context(), store, pb)
	if err != nil || retry.NewBlobCount != 0 || retry.ReusedBlobCount != 2 || retry.PackageSHA != ib.SHA256 {
		t.Fatal("same point did not resume", retry, err)
	}
	for _, tc := range []struct {
		id   ids.ID
		p    string
		info RecoveryPackageInfo
	}{{a.BackupID, pa, ia}, {b.BackupID, pb, ib}} {
		dest := filepath.Join(dir, string(tc.id)+".lantai")
		for range 2 {
			out, e := ExportBackupStore(t.Context(), store, tc.id, dest)
			if e != nil || out.State != "exported" || out.PackageSHA != tc.info.SHA256 {
				t.Fatal("exact export/replay", out, e, errors.Unwrap(e))
			}
		}
		actual, e := os.ReadFile(dest)
		if e != nil {
			t.Fatal(e)
		}
		raw, e := os.ReadFile(tc.p)
		if e != nil || !bytes.Equal(actual, raw) {
			t.Fatal("export not byte-identical", e)
		}
	}
	if _, err = ExportBackupStore(t.Context(), store, a.BackupID, filepath.Join(dir, string(b.BackupID)+".lantai")); err == nil {
		t.Fatal("different independent target overwritten")
	}
	if _, err = ExportBackupStore(t.Context(), store, a.BackupID, filepath.Join(store, "export.lantai")); err == nil {
		t.Fatal("export inside shared store")
	}
	different := filepath.Join(dir, "different.lantai")
	if _, err = WriteRecoveryPackage(t.Context(), filepath.Dir(pa), different, keyID, func(w io.Writer) error { _, e := w.Write([]byte("other synthetic key bytes")); return e }); err != nil {
		t.Fatal(err)
	}
	if _, err = ImportBackupStore(t.Context(), store, different); err == nil {
		t.Fatal("same key ID with different material accepted")
	}
	competing, err := fsutil.TryLock(filepath.Join(store, "store.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = ExportBackupStore(t.Context(), store, b.BackupID, filepath.Join(dir, "busy.lantai")); !errors.Is(err, fsutil.ErrLocked) {
		t.Fatal("concurrent store operation", err)
	}
	if err = competing.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(store, "objects", added), []byte("bad-only-synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = ImportBackupStore(t.Context(), store, pb); err == nil {
		t.Fatal("corrupt object silently replaced")
	}
	if _, err = ExportBackupStore(t.Context(), store, b.BackupID, filepath.Join(dir, "corrupt.lantai")); err == nil {
		t.Fatal("corrupt point exported")
	}
	if _, err = ExportBackupStore(t.Context(), store, a.BackupID, filepath.Join(dir, "old-unaffected.lantai")); err != nil {
		t.Fatal("other logically independent point failed", err)
	}
	if err = os.Remove(filepath.Join(store, "objects", old)); err != nil {
		t.Fatal(err)
	}
	if _, err = ExportBackupStore(t.Context(), store, a.BackupID, filepath.Join(dir, "missing.lantai")); err == nil {
		t.Fatal("missing shared object accepted")
	}
	cancelled, stop := context.WithCancel(t.Context())
	stop()
	if _, err = ImportBackupStore(cancelled, store, pa); err == nil {
		t.Fatal("cancelled import accepted")
	}
	if _, err = VerifyRecoveryPackage(t.Context(), pa); err != nil {
		t.Fatal("source changed", err)
	}
}

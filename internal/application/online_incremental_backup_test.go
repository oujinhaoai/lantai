//go:build lantai_incremental_experiment && (linux || darwin)

package application

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

// No API, socket, scheduler or ordinary job journal participates. This harness
// only runs on a fresh synthetic App and uses the production admission and
// instance gates for the entire operation, exactly as for online full backup.
func captureSyntheticOnline(t *testing.T, ctx context.Context, a *App, store string) (operations.BackupCaptureReceipt, error) {
	t.Helper()
	return captureSyntheticObserved(t, ctx, a, store, nil)
}

func captureSyntheticObserved(t *testing.T, ctx context.Context, a *App, store string, observe func(string, operations.BackupCaptureReceipt)) (operations.BackupCaptureReceipt, error) {
	t.Helper()
	if a.backupControl != nil {
		t.Fatal("incremental experiment must not share an ordinary online controller")
	}
	defer a.business.open()
	if err := a.business.wait(ctx); err != nil {
		return operations.BackupCaptureReceipt{}, err
	}
	maintenance, err := a.Instance.Maintain(ctx, "backup")
	if err != nil {
		return operations.BackupCaptureReceipt{}, err
	}
	defer maintenance.End()
	c := maintenance.Context()
	opts, err := a.backupCaptureOptions(c, operations.BackupOptions{})
	if err != nil {
		return operations.BackupCaptureReceipt{}, err
	}
	return a.Instance.CaptureBackupStoreObserved(c, store, opts, func(w io.Writer) error {
		return a.Identity.WriteBackupRecoveryMaterial(c, w)
	}, observe)
}

func TestOnlineIncrementalSyntheticIndependentRestore(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	a := openTestApp(t)
	home := a.Instance.Layout().Home
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(dir, "store")
	if err = os.Mkdir(store, 0700); err != nil {
		t.Fatal(err)
	}
	fsInfo, err := fsutil.Inspect(store)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("synthetic store filesystem: %s", fsInfo.Type)
	shared, old, added := []byte("synthetic-shared"), []byte("synthetic-old-only"), []byte("synthetic-new-only")
	blobPath := func(content []byte) string {
		sha := strings.TrimPrefix(string(digest.Of(content)), "sha256:")
		return filepath.Join("blobs", "sha256", sha[:2], sha[2:4], sha)
	}
	write := func(rel string, content []byte) {
		t.Helper()
		file := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, content, 0600); err != nil {
			t.Fatal(err)
		}
	}
	mutable := filepath.Join("logs", "synthetic-snapshot.txt")
	write(blobPath(shared), shared)
	write(blobPath(old), old)
	write(mutable, []byte("A"))
	full := filepath.Join(dir, "ordinary")
	manifest, err := a.Backup(ctx, operations.BackupOptions{Destination: full})
	if err != nil || manifest.RecoveryPackage == nil {
		t.Fatal("ordinary complete backup", err)
	}
	original := operations.RecoveryPackagePath(full)
	originalManifest, err := os.ReadFile(filepath.Join(full, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	stats, err := a.Instance.BackupStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeWatermark, err := a.Events.Metrics(ctx)
	if err != nil {
		t.Fatal(err)
	}

	first, err := captureSyntheticOnline(t, ctx, a, store)
	if err != nil || first.State != "complete" || first.NewBlobCount != 2 || first.NewBlobBytes != int64(len(shared)+len(old)) || first.ReusedBlobCount != 0 || !a.Ready() {
		t.Fatalf("capture A: %+v, %v", first, err)
	}
	sharedObject := filepath.Join(store, "objects", filepath.Base(blobPath(shared)))
	before, err := os.Stat(sharedObject)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(filepath.Join(home, blobPath(old))); err != nil {
		t.Fatal(err)
	}
	write(blobPath(added), added)
	write(mutable, []byte("B"))
	second, err := captureSyntheticOnline(t, ctx, a, store)
	if err != nil || second.State != "complete" || second.BackupID == first.BackupID || second.PackageSHA == first.PackageSHA || second.NewBlobCount != 1 || second.NewBlobBytes != int64(len(added)) || second.ReusedBlobCount != 1 || second.ReusedBlobBytes != int64(len(shared)) || !a.Ready() {
		t.Fatalf("capture B: %+v, %v", second, err)
	}
	after, err := os.Stat(sharedObject)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("reuse replaced an existing object", err)
	}
	objects, err := os.ReadDir(filepath.Join(store, "objects"))
	if err != nil || len(objects) != 3 {
		t.Fatal("expected exactly three physical object files", err)
	}
	for _, point := range []operations.BackupCaptureReceipt{first, second} {
		if point.CapacityPhase != "publish" || point.FreeBytes == nil || point.RequiredBytes == nil || *point.RequiredBytes != point.ReserveBytes || *point.FreeBytes < *point.RequiredBytes {
			t.Fatalf("capacity report: %+v", point)
		}
		path := filepath.Join(store, "points", string(point.BackupID))
		for _, name := range []string{"snapshot", "recovery.lantai"} {
			if _, err := os.Lstat(filepath.Join(path, name)); !os.IsNotExist(err) {
				t.Fatal("capture retained a full snapshot/package", err)
			}
		}
		t.Logf("point complete: new CAS %d (%d bytes), reused CAS %d (%d bytes), export %d bytes, install budget %d logical bytes, reserve %d bytes", point.NewBlobCount, point.NewBlobBytes, point.ReusedBlobCount, point.ReusedBlobBytes, point.PackageSize, point.PlannedWriteBytes, point.ReserveBytes)
	}
	statsAfter, err := a.Instance.BackupStats(ctx)
	if err != nil || statsAfter != stats {
		t.Fatal("experimental capture modified ordinary backup records", err)
	}
	watermark, err := a.Events.Metrics(ctx)
	if err != nil || watermark.BackupThrough != beforeWatermark.BackupThrough {
		t.Fatal("experimental capture acknowledged ordinary backup watermarks", err)
	}
	info, err := operations.VerifyRecoveryPackage(ctx, original)
	if err != nil || info.SHA256 != manifest.RecoveryPackage.SHA256 || info.Size != manifest.RecoveryPackage.Size {
		t.Fatal("source full package changed", err)
	}
	gotManifest, err := os.ReadFile(filepath.Join(full, "manifest.json"))
	if err != nil || !bytes.Equal(gotManifest, originalManifest) {
		t.Fatal("source full snapshot changed", err)
	}
	if _, err = operations.VerifyBackup(ctx, full); err != nil {
		t.Fatal("source snapshot verification", err)
	}
	if err = a.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(home, filepath.Join(dir, "source-offline")); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(full, filepath.Join(dir, "ordinary-offline")); err != nil {
		t.Fatal(err)
	}

	points := []operations.BackupCaptureReceipt{first, second}
	files := []string{filepath.Join(dir, "a.lantai"), filepath.Join(dir, "b.lantai")}
	for n, point := range points {
		if n == 1 {
			// B must export without the point A manifest or numbered entries.
			if err = os.Rename(filepath.Join(store, "points", string(first.BackupID)), filepath.Join(dir, "point-a-offline")); err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range []string{files[n], files[n] + ".copy"} {
			out, e := operations.ExportBackupStore(ctx, store, point.BackupID, path)
			if e != nil || out.State != "exported" || out.PackageSHA != point.PackageSHA || out.PackageSize != point.PackageSize {
				t.Fatal("export binding mismatch", e, errors.Unwrap(e))
			}
		}
		one, e := os.ReadFile(files[n])
		if e != nil {
			t.Fatal(e)
		}
		two, e := os.ReadFile(files[n] + ".copy")
		if e != nil || !bytes.Equal(one, two) {
			t.Fatal("independent exports differ byte-for-byte", e)
		}
	}
	if err = os.Rename(store, filepath.Join(dir, "store-offline")); err != nil {
		t.Fatal(err)
	}
	for n, file := range files {
		target := filepath.Join(dir, filepath.Base(file)+"-restored")
		m, e := RestorePackage(ctx, file, operations.RestoreOptions{Home: target}, identity.Config{Password: testPassword})
		if e != nil || m.Restore == nil || m.Restore.Stage != "reconciliation_required" || m.RecoveryEpoch != manifest.RecoveryEpoch+1 || m.InstanceID != manifest.InstanceID {
			t.Fatal("independent cold restore did not reach the existing gate", e)
		}
		assertBytes := func(path string, want []byte) {
			t.Helper()
			got, e := os.ReadFile(filepath.Join(target, path))
			if e != nil || !bytes.Equal(got, want) {
				t.Fatal("cold-restored bytes differ", e)
			}
		}
		assertBytes(blobPath(shared), shared)
		want := [][]byte{old, added}
		assertBytes(blobPath(want[n]), want[n])
		assertBytes(mutable, []byte{'A' + byte(n)})
		if _, e = os.Lstat(filepath.Join(target, blobPath(want[1-n]))); !os.IsNotExist(e) {
			t.Fatal("cold restore leaked another point's CAS entry", e)
		}
	}
}

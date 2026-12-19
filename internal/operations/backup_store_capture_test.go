//go:build lantai_incremental_experiment && (linux || darwin)

package operations

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

func syntheticStoreDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func syntheticCaptureOptions() BackupOptions {
	return BackupOptions{
		KeyID: ids.New(),
		Check: func(context.Context) error { return nil },
		Watermarks: func(context.Context) (map[string]int64, error) {
			return map[string]int64{"events": 0, "audit": 0, "pruned": 0}, nil
		},
	}
}

func syntheticCaptureKey(w io.Writer) error {
	_, err := io.WriteString(w, "synthetic operations-only key fixture")
	return err
}

func TestOnlineIncrementalCapacityAndUnknownState(t *testing.T) {
	i := backupInstance(t)
	opts := syntheticCaptureOptions()
	if r, err := i.CaptureBackupStore(t.Context(), "unused", opts, syntheticCaptureKey); err == nil || r.Reason != "maintenance_required" {
		t.Fatal("capture attempted without maintenance", r, err)
	}
	m, err := i.Maintain(t.Context(), "backup")
	if err != nil {
		t.Fatal(err)
	}
	defer m.End()
	ctx := m.Context()
	sha, _ := backupBlob(t, i, []byte("incremental synthetic bytes"))
	unknown := errors.New("capacity unavailable for test")
	for _, tc := range []struct {
		name, reason, phase, state string
		call                       int
		free                       uint64
		fault                      error
	}{
		{"insufficient at admission", "capacity_insufficient", "admission", "refused", 1, 0, nil},
		{"unknown at admission", "capacity_unknown", "admission", "refused", 1, 0, unknown},
		{"insufficient before snapshot", "capacity_insufficient", "freeze", "incomplete", 2, 0, nil},
		{"insufficient before install", "capacity_insufficient", "install", "incomplete", 3, 0, nil},
		{"unknown before publication", "capacity_unknown", "publish", "incomplete", 4, 0, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := syntheticStoreDir(t)
			calls := 0
			r, err := i.captureBackupStore(ctx, dir, opts, syntheticCaptureKey, func(string) (uint64, error) {
				calls++
				if calls == tc.call {
					return tc.free, tc.fault
				}
				return 1 << 40, nil
			})
			want := tc.fault
			if want == nil {
				want = syscall.ENOSPC
			}
			if !errors.Is(err, want) || r.State != tc.state || r.Reason != tc.reason || r.CapacityPhase != tc.phase || calls != tc.call || r.RequiredBytes == nil || (tc.fault == nil) != (r.FreeBytes != nil) {
				t.Fatalf("unexpected capacity report %+v (%v), calls=%d", r, err, calls)
			}
			if r.State == "refused" {
				files, e := os.ReadDir(dir)
				if e != nil || len(files) != 0 {
					t.Fatal("admission failure wrote to store", e)
				}
				return
			}
			assertCaptureUnpublished(t, ctx, dir, r.BackupID)
			if retry, err := i.CaptureBackupStore(ctx, dir, opts, syntheticCaptureKey); err == nil || retry.Reason != "store_unresolved" || retry.BackupID != "" {
				t.Fatal("unresolved capture allowed a new point", retry, err)
			}
		})
	}
	t.Run("cancel before publication", func(t *testing.T) {
		dir := syntheticStoreDir(t)
		prior, err := i.CaptureBackupStore(ctx, dir, opts, syntheticCaptureKey)
		if err != nil || prior.State != "complete" {
			t.Fatal("seed earlier complete point", prior, err)
		}
		c, cancel := context.WithCancel(ctx)
		defer cancel()
		calls := 0
		r, err := i.captureBackupStore(c, dir, opts, syntheticCaptureKey, func(string) (uint64, error) {
			calls++
			if calls == 4 {
				cancel()
			}
			return 1 << 40, nil
		})
		if !errors.Is(err, context.Canceled) || r.State != "incomplete" || r.Reason != "cancelled" {
			t.Fatal("cancelled capture accepted", r, err)
		}
		assertCaptureUnpublished(t, ctx, dir, r.BackupID)
		target := filepath.Join(syntheticStoreDir(t), "earlier.lantai")
		exported, err := ExportBackupStore(ctx, dir, prior.BackupID, target)
		if err != nil || exported.State != "exported" || exported.PackageSHA != prior.PackageSHA {
			t.Fatal("interrupted capture blocked the earlier complete point", exported, err)
		}
		verified, err := VerifyRecoveryPackage(ctx, target)
		if err != nil || verified.Manifest.BackupID != prior.BackupID || verified.SHA256 != prior.PackageSHA || verified.Size != prior.PackageSize {
			t.Fatal("earlier independent package differs", err)
		}
		t.Log("earlier complete point independently exported and verified after interrupted capture")
	})
	store := syntheticStoreDir(t)
	first, err := i.CaptureBackupStore(ctx, store, opts, syntheticCaptureKey)
	if err != nil || first.State != "complete" {
		t.Fatal("seed point", first, err)
	}
	object := filepath.Join(store, "objects", sha)
	original, err := os.ReadFile(object)
	if err != nil {
		t.Fatal(err)
	}
	original[0] ^= 1
	if err = os.WriteFile(object, original, 0600); err != nil {
		t.Fatal(err)
	}
	second, err := i.CaptureBackupStore(ctx, store, opts, syntheticCaptureKey)
	if err == nil || second.State != "refused" || second.Reason != "store_unresolved" || second.BackupID != "" {
		t.Fatal("unverified object accepted or repaired", second, err)
	}
	review, blocked, e := ReconcileBackupStore(ctx, store)
	if e != nil || !blocked || len(review) != 1 || review[0].BackupID != first.BackupID || review[0].State != "unverified" {
		t.Fatal("corrupt previous point not fenced", review, blocked, e)
	}
	still, err := os.ReadFile(object)
	if err != nil || string(still) != string(original) {
		t.Fatal("capture changed corrupt shared object", err)
	}
	t.Run("untrusted object outside previous manifest", func(t *testing.T) {
		dir := syntheticStoreDir(t)
		a, err := i.CaptureBackupStore(ctx, dir, opts, syntheticCaptureKey)
		if err != nil {
			t.Fatal(err)
		}
		sum, _ := backupBlob(t, i, []byte("second"))
		name := filepath.Join(dir, "objects", sum)
		if err = os.WriteFile(name, []byte("broken"), 0600); err != nil {
			t.Fatal(err)
		}
		b, err := i.CaptureBackupStore(ctx, dir, opts, syntheticCaptureKey)
		if err == nil || b.State != "incomplete" || b.Reason != "object_unverified" {
			t.Fatal("untrusted reuse candidate accepted", b, err)
		}
		assertCaptureUnpublished(t, ctx, dir, b.BackupID)
		if got, e := os.ReadFile(name); e != nil || string(got) != "broken" {
			t.Fatal("untrusted candidate overwritten")
		}
		points, blocked, e := ReconcileBackupStore(ctx, dir)
		if e != nil || !blocked || len(points) != 2 || points[0].BackupID != a.BackupID || points[0].State != "complete" || points[1].BackupID != b.BackupID || points[1].State != "incomplete" {
			t.Fatal("failed reuse changed prior evidence", points, e)
		}
	})
}

func assertCaptureUnpublished(t *testing.T, ctx context.Context, store string, id ids.ID) {
	t.Helper()
	if !id.Valid() {
		t.Fatal("missing capture ID")
	}
	if _, err := os.Lstat(storePointPath(store, id)); !os.IsNotExist(err) {
		t.Fatal("capture published canonical point", err)
	}
	target := filepath.Join(syntheticStoreDir(t), "refused.lantai")
	if _, err := ExportBackupStore(ctx, store, id, target); err == nil {
		t.Fatal("incomplete point exported")
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("incomplete export was published", err)
	}
}

func TestOnlineIncrementalInterruptionBeforePublish(t *testing.T) {
	const child = "LANTAI_INCREMENTAL_CRASH_CHILD"
	if os.Getenv(child) == "1" {
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		// The parent supplies a fresh test directory as cwd, not an arbitrary
		// store path. Refuse a nonempty directory before making any changes.
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			t.Fatal("crash fixture requires an empty test directory", err)
		}
		i := backupInstance(t)
		backupBlob(t, i, []byte("synthetic crash bytes"))
		m, err := i.Maintain(t.Context(), "backup")
		if err != nil {
			t.Fatal(err)
		}
		defer m.End()
		calls := 0
		_, err = i.captureBackupStore(m.Context(), dir, syntheticCaptureOptions(), syntheticCaptureKey, func(path string) (uint64, error) {
			calls++
			if calls == 4 { // All point bytes and the staged marker were verified and synced.
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				panic("SIGKILL did not end test process")
			}
			return fsutil.FreeBytes(path)
		})
		t.Fatal("did not reach prepublication crash boundary", err)
	}
	store := syntheticStoreDir(t)
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOnlineIncrementalInterruptionBeforePublish$", "-test.count=1")
	cmd.Dir = store
	cmd.Env = append(os.Environ(), child+"=1")
	if output, err := cmd.CombinedOutput(); err == nil {
		t.Fatal("crash subprocess completed normally")
	} else {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
			t.Fatalf("expected SIGKILL, got %v: %s", err, output)
		}
	}
	entries, err := os.ReadDir(filepath.Join(store, "points"))
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".capture-") {
		t.Fatal("prepublication interruption left an unexpected point", err)
	}
	name := entries[0].Name()
	id, _, _ := strings.Cut(strings.TrimPrefix(name, ".capture-"), "-")
	if _, err = os.Stat(filepath.Join(store, "points", name, "COMPLETE")); err != nil {
		t.Fatal("did not interrupt after staged COMPLETE", err)
	}
	assertCaptureUnpublished(t, t.Context(), store, ids.ID(id))
	t.Log("SIGKILL after staged COMPLETE: no canonical point and export refused")
}

func TestOnlineIncrementalOriginalPointFence(t *testing.T) {
	i := backupInstance(t)
	options := syntheticCaptureOptions()
	maintenance, err := i.Maintain(t.Context(), "backup")
	if err != nil {
		t.Fatal(err)
	}
	defer maintenance.End()
	ctx := maintenance.Context()
	store := syntheticStoreDir(t)
	backupBlob(t, i, []byte("common"))
	a, err := i.CaptureBackupStore(ctx, store, options, syntheticCaptureKey)
	if err != nil {
		t.Fatal(err)
	}
	sha, _ := backupBlob(t, i, []byte("new-only"))
	b, err := i.CaptureBackupStore(ctx, store, options, syntheticCaptureKey)
	if err != nil {
		t.Fatal(err)
	}
	binding, err := readStoreBinding(store)
	if err != nil {
		t.Fatal(err)
	}
	h, err := loadCaptureHistory(store, binding)
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the durable record present just before publication. The
	// application test also kills a real worker on both sides of rename.
	h.Points[1].State = "publication_unconfirmed"
	if err = h.save(store); err != nil {
		t.Fatal(err)
	}
	refuse := func() {
		t.Helper()
		if r, e := i.CaptureBackupStore(ctx, store, options, syntheticCaptureKey); e == nil || r.BackupID != "" || r.State != "refused" {
			t.Fatal("allocated replacement", r, e)
		}
	}
	refuse()
	check := func(blocked bool) {
		t.Helper()
		review, stop, e := ReconcileBackupStore(ctx, store)
		if e != nil || stop != blocked || len(review) != 2 || review[0].BackupID != a.BackupID || review[0].State != "complete" || review[1].BackupID != b.BackupID || (review[1].State == "complete") == blocked {
			t.Fatal("lost original points", review, e)
		}
	}
	object := filepath.Join(store, "objects", sha)
	// Keep the held object inside a separate private synthetic directory.
	held := filepath.Join(syntheticStoreDir(t), "held")
	if err = os.Rename(object, held); err != nil {
		t.Fatal(err)
	}
	check(true)
	refuse()
	if err = os.Rename(held, object); err != nil {
		t.Fatal(err)
	}
	unknown := filepath.Join(store, "points", ".capture-unrelated")
	if err = os.Mkdir(unknown, 0700); err != nil {
		t.Fatal(err)
	}
	check(true)
	if err = os.Rename(unknown, filepath.Join(syntheticStoreDir(t), "held")); err != nil {
		t.Fatal(err)
	}
	check(false)
	check(false)
	// No implicit capture and no recovery from a missing/altered journal.
	journal := filepath.Join(store, captureJournal)
	if err = os.Rename(journal, filepath.Join(syntheticStoreDir(t), "history")); err != nil {
		t.Fatal(err)
	}
	refuse()
	if _, stop, e := ReconcileBackupStore(ctx, store); e == nil || !stop {
		t.Fatal("missing journal inferred from directory order")
	}
	h.Binding.KeyID = ids.New()
	if err = h.save(store); err != nil {
		t.Fatal(err)
	}
	refuse()
	if _, stop, e := ReconcileBackupStore(ctx, store); e == nil || !stop {
		t.Fatal("wrong source binding accepted")
	}
}

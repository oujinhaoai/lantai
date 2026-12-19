//go:build lantai_incremental_experiment && (linux || darwin)

package application

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

// The parent knows only a fresh synthetic directory and the fixture oracle.
// No live *App or in-memory capture history survives the child process.
func TestOnlineIncrementalRestartReconciliation(t *testing.T) {
	const crash = "LANTAI_SYNTHETIC_CAPTURE_CRASH"
	type oracle struct {
		A, B    operations.BackupCaptureReceipt
		Digests [3]string
		Sizes   [3]int64
	}
	ctx := t.Context()
	if stop := os.Getenv(crash); stop != "" {
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 || (stop != "allocated" && stop != "staged" && stop != "renamed") {
			t.Fatal("requires empty synthetic process directory")
		}
		source := filepath.Join(dir, "source")
		store := filepath.Join(dir, "store")
		for _, path := range []string{source, store} {
			if err = os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv("TMPDIR", source)
		a := openTestApp(t)
		l := incrementalLab{t: t, a: a, root: dir, home: a.Instance.Layout().Home, store: store}
		if rel, e := filepath.Rel(source, l.home); e != nil || !filepath.IsLocal(rel) {
			t.Fatal("synthetic source escaped test root")
		}
		if _, err = l.run(ctx, "capture A"); err != nil {
			t.Fatal(err)
		}
		if err = l.prepare(ctx, 1); err != nil {
			t.Fatal(err)
		}
		_, err = captureSyntheticObserved(t, ctx, a, store, func(phase string, b operations.BackupCaptureReceipt) {
			if phase != stop {
				return
			}
			want := oracle{A: *l.points[0].Capture, B: b}
			for index, file := range l.files {
				want.Digests[index], want.Sizes[index] = file.digest, file.size
			}
			raw, e := json.Marshal(want)
			if e != nil || fsutil.WriteFileAtomic(filepath.Join(dir, "oracle.json"), raw, 0600) != nil {
				t.Fatal("cannot record synthetic oracle")
			}
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			panic("SIGKILL failed")
		})
		t.Fatal("failed to interrupt original capture", err)
	}
	for _, phase := range []string{"allocated", "staged", "renamed"} {
		t.Run(phase, func(t *testing.T) {
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil || os.Chmod(dir, 0700) != nil {
				t.Fatal("private test directory required")
			}
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOnlineIncrementalRestartReconciliation$", "-test.count=1")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), crash+"="+phase)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ProcessState.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("expected real interruption, got %v %s", err, out)
			}
			var want oracle
			raw, err := os.ReadFile(filepath.Join(dir, "oracle.json"))
			if err != nil || json.Unmarshal(raw, &want) != nil || want.A.BackupID == want.B.BackupID || !want.B.BackupID.Valid() {
				t.Fatal("missing synthetic oracle")
			}
			source := filepath.Join(dir, "source")
			if err = os.Rename(source, filepath.Join(dir, "source-offline")); err != nil {
				t.Fatal(err)
			}
			// Fresh operator. Only expected fixture bytes are supplied for the
			// eventual cold restore. Journal identities must be found on disk.
			restart := func() *incrementalLab {
				l := &incrementalLab{t: t, home: source, root: dir, store: filepath.Join(dir, "store"), sourceIsolated: true, captureStopped: true}
				for n := range l.files {
					l.files[n] = labBlob{digest: want.Digests[n], size: want.Sizes[n]}
				}
				return l
			}
			l := restart()
			review, err := l.run(ctx, "reconcile")
			if err != nil {
				t.Fatal(err)
			}
			a, b := review.Points[0], review.Points[1]
			if !a.SharedComplete || a.IndependentVerified || a.Capture.BackupID != want.A.BackupID || a.Capture.PackageSHA != want.A.PackageSHA ||
				b.Capture == nil || b.Capture.BackupID != want.B.BackupID || b.Capture.PackageSHA != want.B.PackageSHA ||
				b.SharedComplete != (phase == "renamed") || b.IndependentVerified || review.Points[2].Capture != nil || review.LastIndependent != "" {
				t.Fatalf("lost original capture boundary: %+v", review)
			}
			if phase != "renamed" {
				if _, err = l.run(ctx, "export B"); err == nil || !review.SharedUnresolved || b.Capture.State != "incomplete" || review.LastShared != string(want.A.BackupID) {
					t.Fatal("unpublished original point accepted")
				}
			} else if review.SharedUnresolved || review.LastShared != string(want.B.BackupID) {
				t.Fatal("renamed point not reconciled")
			}
			if _, err = l.run(ctx, "capture C"); err == nil {
				t.Fatal("replacement capture admitted")
			}
			again, err := l.run(ctx, "reconcile")
			if err != nil || review.SharedUnresolved != again.SharedUnresolved || !reflect.DeepEqual(review.Points, again.Points) {
				t.Fatal("non-idempotent reconciliation", err)
			}
			export, err := l.run(ctx, "export A")
			if err != nil || !export.Points[0].IndependentVerified || export.LastIndependent != string(want.A.BackupID) {
				t.Fatal("previous point could not export", err)
			}
			l = restart()
			checked, err := l.run(ctx, "reconcile")
			if err != nil || !checked.Points[0].IndependentVerified || checked.Points[1].IndependentVerified {
				t.Fatal("independent verification not recovered", err)
			}
			if _, err = l.run(ctx, "isolate-store"); err != nil {
				t.Fatal(err)
			}
			final, err := l.run(ctx, "restore A")
			if err != nil || final.Points[0].RestoreGate != "reconciliation_required" {
				t.Fatal("old point cold restore failed", err)
			}
			t.Logf("SIGKILL %s: B state=%s; original A independently verified and cold restored to %s", phase, b.Capture.State, final.Points[0].RestoreGate)
			if err = os.Truncate(filepath.Join(dir, "A.lantai"), 64); err != nil {
				t.Fatal(err)
			}
			status, err := l.run(ctx, "status")
			if err == nil || status.Points[0].IndependentVerified || status.LastIndependent != "" {
				t.Fatal("stale independent success after corruption")
			}
		})
	}
}

package operations

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

func privateTempCopy(t *testing.T, dir string, raw []byte) string {
	t.Helper()
	f, err := fsutil.CreatePrivateTemp(dir, recoveryTempPrefix)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err = f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}
func TestRecoveryPackagePrivateTempNames(t *testing.T) {
	// Exercise both platform name formats even when running on one OS.
	for _, tc := range []struct {
		name string
		want bool
	}{
		{recoveryTempPrefix + "0", true},
		{recoveryTempPrefix + "4294967295", true},
		{recoveryTempPrefix + "ABCDEFGHIJKLMNOPQRSTUVWXYZ", true},
		{recoveryTempPrefix + "234567ABCDEFGHIJKLMNOPQRST", true},
		{recoveryTempPrefix, false},
		{recoveryTempPrefix + "manual-copy", false},
		{recoveryTempPrefix + "12345678901", false},
		{recoveryTempPrefix + "ABCDEFGHIJKLMNOPQRSTUVWXY0", false},
		{"other-1234", false},
	} {
		if got := isRecoveryTempName(tc.name); got != tc.want {
			t.Errorf("name %q: got %v, want %v", tc.name, got, tc.want)
		}
	}
	actual := privateTempCopy(t, t.TempDir(), []byte("synthetic"))
	if !isRecoveryTempName(filepath.Base(actual)) {
		t.Fatal("platform private temp generator name not recognized")
	}
}

func TestRecoveryPackageCanonicalStageResume(t *testing.T) {
	file, m, key := recoveryFixture(t)
	snapshot := filepath.Join(filepath.Dir(file), "snapshot")
	target := RecoveryPackagePath(snapshot)
	keyWriter := func(w io.Writer) error { _, err := w.Write(key); return err }
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	partial := privateTempCopy(t, snapshot, raw[:len(raw)-1])
	foreign := filepath.Join(snapshot, recoveryTempPrefix+"manual-copy")
	if err := os.Rename(privateTempCopy(t, snapshot, raw), foreign); err != nil {
		t.Fatal(err)
	}
	var staged string
	var stagedInfo os.FileInfo
	for _, cause := range []error{syscall.ENOSPC, syscall.ENOTSUP, syscall.EINVAL, os.ErrPermission} {
		disk := recoveryPackageIO{publish: func(temp, final string) error {
			staged = temp
			stagedInfo, err = os.Stat(temp)
			if err != nil {
				t.Fatal(err)
			}
			return &os.LinkError{Op: "synthetic", Old: "/private/path", New: "/private/target", Err: cause}
		}, syncDir: fsutil.SyncDir}
		_, err = writeRecoveryPackage(t.Context(), snapshot, target, m.KeyID, keyWriter, disk)
		var phase *RecoveryPackageBuildError
		if !errors.As(err, &phase) || phase.Stage != "publish" || !errors.Is(err, cause) || strings.Contains(err.Error(), "/private/") {
			t.Fatalf("missing redacted diagnostic: %v", err)
		}
		if cause == syscall.EINVAL && phase.Reason != "operation_unsupported" {
			t.Fatalf("exclusive publication refused: %v", err)
		}
		if _, e := os.Stat(target); !os.IsNotExist(e) {
			t.Fatal("failure reported a final path")
		}
		status, e := InspectBackupPackage(t.Context(), snapshot)
		if e != nil || !status.SnapshotVerified || status.FinalState != "missing" || status.TemporaryCount != 3 || status.TemporaryVerifiedPointCount != 2 || status.TemporaryOtherOrInvalidCount != 1 {
			t.Fatalf("status: %+v %v", status, e)
		}
	}
	// The same verified staging inode is published, not a third full copy.
	var reused bool
	disk := recoveryPackageIO{publish: func(temp, final string) error {
		st, e := os.Stat(temp)
		if e != nil {
			return e
		}
		reused = temp == staged && os.SameFile(stagedInfo, st)
		return publishRecoveryPackage(temp, final)
	}, syncDir: fsutil.SyncDir}
	info, err := writeRecoveryPackage(t.Context(), snapshot, target, m.KeyID, keyWriter, disk)
	if err != nil || !reused {
		t.Fatalf("verified stage not reused: %v", err)
	}
	actual, err := VerifyRecoveryPackage(t.Context(), target)
	if err != nil || actual.SHA256 != info.SHA256 {
		t.Fatal("published artifact differs", err)
	}
	if got, err := os.ReadFile(partial); err != nil || len(got) != len(raw)-1 {
		t.Fatal("partial evidence changed")
	}
	if got, err := os.ReadFile(foreign); err != nil || string(got) != string(raw) {
		t.Fatal("foreign evidence adopted or changed")
	}
	status, err := InspectBackupPackage(t.Context(), snapshot)
	if err != nil || status.FinalState != "verified" || status.TemporaryCount != 2 || status.TemporaryVerifiedPointCount != 1 {
		t.Fatalf("status: %+v %v", status, err)
	}
}
func TestRecoveryPackageAmbiguousStageAndWrongKeyRefused(t *testing.T) {
	file, m, key := recoveryFixture(t)
	snapshot := filepath.Join(filepath.Dir(file), "snapshot")
	target := RecoveryPackagePath(snapshot)
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	first := privateTempCopy(t, snapshot, raw)
	second := privateTempCopy(t, snapshot, raw)
	writeKey := func(w io.Writer) error { _, e := w.Write(key); return e }
	_, err = WriteRecoveryPackage(t.Context(), snapshot, target, m.KeyID, writeKey)
	var phase *RecoveryPackageBuildError
	if !errors.As(err, &phase) || phase.Reason != "ambiguous_temporary" {
		t.Fatalf("ambiguous stage: %v", err)
	}
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("ambiguous stage published")
	}
	// Different recovery bytes must never be adopted by matching backup ID alone.
	// A new complete package can be built, but old evidence must stay unchanged.
	info, err := WriteRecoveryPackage(t.Context(), snapshot, target, m.KeyID, func(w io.Writer) error { _, e := w.Write([]byte("different synthetic bytes--")); return e })
	if err != nil {
		t.Fatal(err)
	}
	if info.Manifest.Files[len(info.Manifest.Files)-1].SHA256 == recoveryDigest(key) {
		t.Fatal("reused old recovery bytes")
	}
	for _, p := range []string{first, second} {
		got, e := os.ReadFile(p)
		if e != nil || string(got) != string(raw) {
			t.Fatal("old stage removed or modified")
		}
	}
}
func TestRecoveryPackageDiagnosisRedaction(t *testing.T) {
	for reason, cause := range map[string]error{"insufficient_space": syscall.ENOSPC, "operation_unsupported": syscall.ENOTSUP, "permission_denied": os.ErrPermission, "missing": os.ErrNotExist, "target_exists": os.ErrExist, "cancelled": context.Canceled} {
		e := recoveryBuildError("publish", &os.PathError{Op: "write", Path: "/private/synthetic/path", Err: cause})
		if e.Error() != "backup_package_stage_publish_"+reason || !errors.Is(e, cause) {
			t.Fatalf("diagnostic %v", e)
		}
	}
}

package operations

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/oujinhaoai/lantai/internal/contract/clock"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
	"github.com/oujinhaoai/lantai/internal/storage/fileop"
)

// RecoveryPackageBuildError exposes only a fixed phase and reason. The cause
// remains available to internal errors.Is/As, never to the public job text.
type RecoveryPackageBuildError struct {
	Stage  string
	Reason string
	cause  error
}

func (e *RecoveryPackageBuildError) Error() string {
	return "backup_package_stage_" + e.Stage + "_" + e.Reason
}
func (e *RecoveryPackageBuildError) Unwrap() error { return e.cause }

// RecoveryPackagePrepareError redacts source-owned destination resolution errors
// before returning them through local CLI or the existing online job.
func RecoveryPackagePrepareError(err error) error { return recoveryBuildError("prepare", err) }

func recoveryBuildError(stage string, err error) error {
	if err == nil {
		return nil
	}
	var prior *RecoveryPackageBuildError
	if errors.As(err, &prior) {
		return err
	}
	var access *RecoveryPackageAccessError
	reason := "failed"
	switch {
	case errors.Is(err, context.Canceled):
		reason = "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "timeout"
	case errors.As(err, &access):
		reason = strings.TrimPrefix(access.Reason, "backup_package_")
	case errors.Is(err, errRecoveryTempAmbiguous):
		reason = "ambiguous_temporary"
	case errors.Is(err, errRecoveryTempLimit):
		reason = "too_many_temporaries"
	case errors.Is(err, fs.ErrExist):
		reason = "target_exists"
	case errors.Is(err, fs.ErrPermission):
		reason = "permission_denied"
	case fileop.Classify(err) == errcode.StorageFull:
		reason = "insufficient_space"
	case errors.Is(err, ErrRecoveryPublishUnsupported), errors.Is(err, fsutil.ErrUnsupported), errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.ENOSYS), errors.Is(err, syscall.EXDEV):
		reason = "operation_unsupported"
	case fileop.Classify(err) == errcode.StorageUnavailable:
		reason = "storage_unavailable"
	case errors.Is(err, fs.ErrNotExist):
		reason = "missing"
	}
	return &RecoveryPackageBuildError{Stage: stage, Reason: reason, cause: err}
}

const recoveryTempPrefix = ".recovery-package-"
const recoveryTempLimit = 8

var errRecoveryTempAmbiguous = errors.New("recovery package: ambiguous verified temporary candidates")
var errRecoveryTempLimit = errors.New("recovery package: too many temporary candidates")

// Matching only the recorded point, not just its ID or a filename, prevents
// adopting an orphan from a different capture or recovery material.
func sameRecoveryPoint(a, b RecoveryPackageManifest) bool {
	return a.Contract == b.Contract && a.BackupID == b.BackupID && a.InstanceID == b.InstanceID && a.RecoveryEpoch == b.RecoveryEpoch && a.KeyID == b.KeyID && a.ManifestDigest == b.ManifestDigest && a.CapturedAt == b.CapturedAt && a.Sensitive == b.Sensitive && sameRecoveryFiles(a.Files, b.Files)
}

// A fixed limit bounds full rereads. No partial, mismatching or unsafe file is
// removed or adopted. Only the directory's own normally generated staging names
// are examined, and callers must already have verified the complete snapshot.
func recoveryTempNames(dir string) ([]string, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names := []string{}
	scanned := 0
	for {
		entries, err := f.ReadDir(128)
		scanned += len(entries)
		if scanned > 1024 {
			return nil, errRecoveryTempLimit
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), recoveryTempPrefix) {
				continue
			}
			if len(names) >= recoveryTempLimit {
				return nil, errRecoveryTempLimit
			}
			names = append(names, filepath.Join(dir, entry.Name()))
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return names, nil
}

// Match both private-temp generators used by fsutil: os.CreateTemp uses a
// decimal random suffix on Unix, while Windows uses crypto/rand.Text (base32).
// A name is only a candidate hint; private access, identity, full integrity
// and exact point matching are still mandatory. Unknown names are not adopted.
func isRecoveryTempName(name string) bool {
	suffix, ok := strings.CutPrefix(name, recoveryTempPrefix)
	if !ok || suffix == "" {
		return false
	}
	if len(suffix) <= 10 && strings.IndexFunc(suffix, func(r rune) bool { return r < '0' || r > '9' }) < 0 {
		return true
	}
	return len(suffix) >= 26 && len(suffix) <= 64 && strings.IndexFunc(suffix, func(r rune) bool {
		return !(r >= 'A' && r <= 'Z' || r >= '2' && r <= '7')
	}) < 0
}

func findRecoveryTemp(ctx context.Context, dir string, wanted RecoveryPackageManifest, expectedSize int64) (string, RecoveryPackageInfo, os.FileInfo, error) {
	var info RecoveryPackageInfo
	var stat os.FileInfo
	var match string
	names, err := recoveryTempNames(dir)
	if err != nil {
		return "", info, nil, err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return "", info, nil, err
		}
		// A foreign name is only counted as evidence, even if it contains a package.
		if !isRecoveryTempName(filepath.Base(name)) {
			continue
		}
		st, err := os.Lstat(name)
		if err != nil {
			return "", info, nil, err
		}
		// Invalid or partial staging remains private evidence. Never follow links.
		if !st.Mode().IsRegular() || st.Size() != expectedSize {
			continue
		}
		f, p, e := OpenExportRecoveryPackage(ctx, name)
		if e != nil {
			if ctx.Err() != nil {
				return "", info, nil, ctx.Err()
			}
			continue
		}
		observed, e := f.Stat()
		_ = f.Close()
		if e != nil {
			return "", info, nil, e
		}
		if !os.SameFile(st, observed) || !sameRecoveryPoint(p.Manifest, wanted) {
			continue
		}
		if match != "" {
			return "", info, nil, errRecoveryTempAmbiguous
		}
		match, info, stat = name, p, observed
	}
	return match, info, stat, nil
}

// BackupPackageStatus is a read-only aggregate, not a recovery receipt. It
// never reports a temporary name, file path, key identity or recovery material.
type BackupPackageStatus struct {
	Schema                       string `json:"schema"`
	BackupID                     ids.ID `json:"backup_id"`
	SnapshotVerified             bool   `json:"snapshot_verified"`
	FinalState                   string `json:"final_state"`
	FinalReason                  string `json:"final_reason,omitempty"`
	FinalSize                    int64  `json:"final_size,omitempty"`
	TemporaryCount               int    `json:"temporary_count"`
	TemporaryBytes               int64  `json:"temporary_bytes"`
	TemporaryVerifiedPointCount  int    `json:"temporary_verified_point_count"`
	TemporaryOtherOrInvalidCount int    `json:"temporary_other_or_invalid_count"`
}

func packageMatchesSnapshot(p RecoveryPackageManifest, m BackupManifest, manifest digest.Digest) bool {
	return p.BackupID == m.BackupID && p.InstanceID == m.InstanceID && p.RecoveryEpoch == m.RecoveryEpoch && p.KeyID == m.KeyID && p.ManifestDigest == manifest && p.CapturedAt == clock.Format(m.CreatedAt)
}

// InspectBackupPackage verifies a selected complete v1 snapshot and local final
// and temporary containers. Matching here binds the snapshot and recovery key
// identity, not the actual current key bytes: only the source-owned resume
// path may publish, after comparing its exact recovery material and inventory.
func InspectBackupPackage(ctx context.Context, snapshot string) (out BackupPackageStatus, resultErr error) {
	stage := "snapshot_verify"
	defer func() { resultErr = recoveryBuildError(stage, resultErr) }()
	dir, err := filepath.Abs(snapshot)
	if err != nil {
		return out, err
	}
	m, err := VerifyBackup(ctx, dir)
	if err != nil {
		return out, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return out, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return out, err
	}
	defer root.Close()
	if err = regularPath(root, "manifest.json"); err != nil {
		return out, err
	}
	raw, err := root.ReadFile("manifest.json")
	if err != nil {
		return out, err
	}
	md := digest.Of(raw)
	if err = regularPath(root, "COMPLETE"); err != nil {
		return out, err
	}
	marker, err := root.ReadFile("COMPLETE")
	if err != nil {
		return out, err
	}
	if len(marker) > 128 || strings.TrimSpace(string(marker)) != string(md) {
		return out, errors.New("recovery package: snapshot marker changed during inspection")
	}
	out = BackupPackageStatus{Schema: "lantai.backup-package-status/v1", BackupID: m.BackupID, SnapshotVerified: true, FinalState: "missing"}
	stage = "reconcile"
	final := RecoveryPackagePath(dir)
	if _, err := os.Lstat(final); err == nil {
		f, p, e := OpenExportRecoveryPackage(ctx, final)
		if e != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			out.FinalState = "unverified"
			out.FinalReason = recoveryBuildError("final_verify", e).Error()
		} else {
			_ = f.Close()
			if packageMatchesSnapshot(p.Manifest, m, md) {
				out.FinalState = "verified"
				out.FinalSize = p.Size
			} else {
				out.FinalState = "mismatch"
				out.FinalReason = "backup_package_identity"
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return out, err
	}
	names, err := recoveryTempNames(dir)
	if err != nil {
		return out, err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		out.TemporaryCount++
		st, err := os.Lstat(name)
		if err != nil {
			return out, err
		}
		if !st.Mode().IsRegular() || st.Size() < 0 || st.Size() > recoverySizeLimit {
			out.TemporaryOtherOrInvalidCount++
			continue
		}
		// At most 8 * recoverySizeLimit: bounded below int64 overflow.
		out.TemporaryBytes += st.Size()
		f, p, e := OpenExportRecoveryPackage(ctx, name)
		if e != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			out.TemporaryOtherOrInvalidCount++
			continue
		}
		_ = f.Close()
		if packageMatchesSnapshot(p.Manifest, m, md) {
			out.TemporaryVerifiedPointCount++
		} else {
			out.TemporaryOtherOrInvalidCount++
		}
	}
	return out, nil
}

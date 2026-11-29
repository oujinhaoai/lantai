package operations

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/clock"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

const BackupReuseEvaluationSchema = "lantai.backup-reuse-evaluation/v1"

type BackupInventorySummary struct {
	BackupID     ids.ID `json:"backup_id"`
	CapturedAt   string `json:"captured_at"`
	Format       string `json:"format"`
	Verification string `json:"verification"`
	PayloadBytes int64  `json:"payload_bytes"`
	BlobCount    int    `json:"blob_count"`
	BlobBytes    int64  `json:"blob_bytes"`
	PackageBytes int64  `json:"package_bytes,omitempty"`
}

// BackupReuseEvaluation is a read-only estimate, not an incremental backup
// manifest or a promise of physical savings. Mutable snapshot files, keys,
// headers and completion markers are never reuse candidates.
type BackupReuseEvaluation struct {
	Schema                           string                 `json:"schema"`
	Mode                             string                 `json:"mode"`
	InstanceID                       ids.ID                 `json:"instance_id"`
	RecoveryEpoch                    int64                  `json:"recovery_epoch"`
	Baseline                         BackupInventorySummary `json:"baseline"`
	Candidate                        BackupInventorySummary `json:"candidate"`
	IdenticalBlobCount               int                    `json:"identical_blob_count"`
	IdenticalBlobBytes               int64                  `json:"identical_blob_bytes"`
	NewBlobCount                     int                    `json:"new_blob_count"`
	NewBlobBytes                     int64                  `json:"new_blob_bytes"`
	BaselineOnlyBlobCount            int                    `json:"baseline_only_blob_count"`
	BaselineOnlyBlobBytes            int64                  `json:"baseline_only_blob_bytes"`
	CandidateNonReusablePayloadBytes int64                  `json:"candidate_non_reusable_payload_bytes"`
	FullBackupStillRequired          bool                   `json:"full_backup_still_required"`
	IndependentRestoreVerified       bool                   `json:"independent_restore_verified"`
}

type evaluatedInventory struct {
	summary       BackupInventorySummary
	instance, key ids.ID
	epoch         int64
	captured      time.Time
	blobs         map[string]int64
}

func addInventoryBytes(target *int64, size int64) error {
	if size < 0 || *target > math.MaxInt64-size {
		return errors.New("operations: backup inventory byte total overflow")
	}
	*target += size
	return nil
}
func (i *evaluatedInventory) add(path, sha string, size int64) error {
	if err := addInventoryBytes(&i.summary.PayloadBytes, size); err != nil {
		return err
	}
	if !strings.HasPrefix(path, "blobs/") {
		return nil
	}
	f := BackupFile{Path: path, Stored: path, SHA256: sha, Size: size}
	if !validBackupBlob(f) {
		return errors.New("operations: invalid immutable CAS inventory")
	}
	if _, exists := i.blobs[sha]; exists {
		return errors.New("operations: duplicate immutable CAS entry")
	}
	i.blobs[sha] = size
	i.summary.BlobCount++
	return addInventoryBytes(&i.summary.BlobBytes, size)
}

func verifiedInventory(ctx context.Context, path string) (evaluatedInventory, error) {
	var out evaluatedInventory
	if err := ctx.Err(); err != nil {
		return out, err
	}
	st, err := os.Lstat(path)
	if err != nil {
		return out, err
	}
	out.blobs = map[string]int64{}
	switch {
	case st.Mode().IsRegular():
		f, err := os.Open(path)
		if err != nil {
			return out, err
		}
		defer f.Close()
		opened, err := f.Stat()
		if err != nil || !os.SameFile(st, opened) {
			return out, errors.New("operations: backup file changed while opening")
		}
		info, err := VerifyOpenRecoveryPackage(ctx, f)
		if err != nil {
			return out, err
		}
		m := info.Manifest
		out.instance, out.key, out.epoch = m.InstanceID, m.KeyID, m.RecoveryEpoch
		out.captured, err = time.Parse(time.RFC3339Nano, m.CapturedAt)
		if err != nil {
			return out, err
		}
		out.summary = BackupInventorySummary{BackupID: m.BackupID, CapturedAt: m.CapturedAt, Format: "recovery_package_v1",
			Verification: "container_and_inventory_verified", PackageBytes: info.Size}
		for _, item := range m.Files {
			if err := ctx.Err(); err != nil {
				return out, err
			}
			if err := out.add(strings.TrimPrefix(item.Path, "snapshot/"), item.SHA256, item.Size); err != nil {
				return out, err
			}
		}
	case st.IsDir():
		m, err := VerifyBackup(ctx, path)
		if err != nil {
			return out, err
		}
		after, err := os.Lstat(path)
		if err != nil || !os.SameFile(st, after) {
			return out, errors.New("operations: backup directory changed during verification")
		}
		out.instance, out.key, out.epoch = m.InstanceID, m.KeyID, m.RecoveryEpoch
		out.captured = m.CreatedAt
		out.summary = BackupInventorySummary{BackupID: m.BackupID, CapturedAt: clock.Format(m.CreatedAt), Format: "snapshot_v1",
			Verification: "snapshot_and_databases_verified"}
		for _, files := range [][]BackupFile{m.Files, m.Blobs} {
			for _, item := range files {
				if err := ctx.Err(); err != nil {
					return out, err
				}
				if err := out.add(item.Path, item.SHA256, item.Size); err != nil {
					return out, err
				}
			}
		}
	default:
		return out, errors.New("operations: expected an explicitly selected real backup file or directory")
	}
	return out, ctx.Err()
}

// EvaluateBackupReuse verifies both selected complete backups using the
// existing readers. It opens no running data root, writes no files, has no
// network path, and returns only aggregates (not item paths, digests or keys).
func EvaluateBackupReuse(ctx context.Context, baseline, candidate string) (BackupReuseEvaluation, error) {
	var zero BackupReuseEvaluation
	a, err := verifiedInventory(ctx, baseline)
	if err != nil {
		return zero, err
	}
	b, err := verifiedInventory(ctx, candidate)
	if err != nil {
		return zero, err
	}
	if a.instance != b.instance || a.epoch != b.epoch || a.key != b.key {
		return zero, errors.New("operations: evaluation requires the same instance, recovery epoch and recovery key identity")
	}
	if a.summary.BackupID == b.summary.BackupID || !a.captured.Before(b.captured) {
		return zero, errors.New("operations: evaluation requires distinct backups ordered by capture time")
	}
	out := BackupReuseEvaluation{Schema: BackupReuseEvaluationSchema, Mode: "estimate_only",
		InstanceID: a.instance, RecoveryEpoch: a.epoch, Baseline: a.summary, Candidate: b.summary, FullBackupStillRequired: true}
	for sha, size := range b.blobs {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if prior, ok := a.blobs[sha]; ok {
			if prior != size {
				return zero, errors.New("operations: identical CAS digest has inconsistent size")
			}
			out.IdenticalBlobCount++
			out.IdenticalBlobBytes += size
		} else {
			out.NewBlobCount++
			out.NewBlobBytes += size
		}
	}
	for sha, size := range a.blobs {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if _, ok := b.blobs[sha]; !ok {
			out.BaselineOnlyBlobCount++
			out.BaselineOnlyBlobBytes += size
		}
	}
	out.CandidateNonReusablePayloadBytes = b.summary.PayloadBytes - out.IdenticalBlobBytes
	return out, ctx.Err()
}

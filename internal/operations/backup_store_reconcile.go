//go:build lantai_incremental_experiment && (linux || darwin)

package operations

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

// This private journal belongs only to the synthetic capture experiment. It
// never enters a point, independent package or ordinary online job. Order is
// allocated under store.lock, independent of timestamps and directory order.
const captureJournal = "capture-history.json"
const maxLabPoints = 1000

type captureHistory struct {
	Binding backupStoreBinding     `json:"binding"`
	Points  []BackupCaptureReceipt `json:"points"`
}

func (h captureHistory) save(dir string) error {
	raw, err := json.Marshal(h)
	if err != nil || len(raw) > 2<<20 {
		return errors.New("invalid experimental capture history")
	}
	return fsutil.WriteFileAtomic(filepath.Join(dir, captureJournal), raw, 0600)
}

func loadCaptureHistory(dir string, binding backupStoreBinding) (captureHistory, error) {
	var h captureHistory
	raw, err := storeRead(filepath.Join(dir, captureJournal), 2<<20)
	if err != nil || json.Unmarshal(raw, &h) != nil || h.Binding != binding || len(h.Points) == 0 || len(h.Points) > maxLabPoints {
		return captureHistory{}, errors.New("missing or mismatched experimental capture history")
	}
	expected, err := json.Marshal(h)
	if err != nil || !bytes.Equal(raw, expected) {
		return captureHistory{}, errors.New("ambiguous capture history")
	}
	seen := map[ids.ID]bool{}
	for n, p := range h.Points {
		if p.Schema != "lantai.backup-store-capture/v1" || !p.BackupID.Valid() || seen[p.BackupID] ||
			(p.State != "complete" && (n != len(h.Points)-1 || (p.State != "incomplete" && p.State != "publication_unconfirmed"))) ||
			(p.State != "incomplete" && (p.PackageSize <= 0 || p.PackageSize > recoverySizeLimit || !digest.ValidHex(p.PackageSHA))) {
			return captureHistory{}, errors.New("invalid capture identity or ordering")
		}
		seen[p.BackupID] = true
	}
	return h, nil
}

// Reconstruct into a discard sink under the same store lock as export. The
// pre-rename journal digest, not a mutable COMPLETE marker, binds the bytes.
// A staged directory is never a candidate, even if it contains COMPLETE.
func verifyCapturedPoint(ctx context.Context, dir string, root os.FileInfo, binding backupStoreBinding, p BackupCaptureReceipt) error {
	point := storePointPath(dir, p.BackupID)
	for _, sub := range []string{point, filepath.Join(point, "entries")} {
		if _, err := captureStoreDir(sub, root); err != nil {
			return err
		}
	}
	raw, err := storeRead(filepath.Join(point, "point.json"), 4096)
	if err != nil {
		return err
	}
	complete, err := storeRead(filepath.Join(point, "COMPLETE"), 128)
	if err != nil || string(complete) != recoveryDigest(raw)+"\n" {
		return errors.New("capture marker mismatch")
	}
	var meta backupStorePoint
	if json.Unmarshal(raw, &meta) != nil || meta.Schema != backupStorePointSchema || meta.PackageSHA != p.PackageSHA || meta.PackageSize != p.PackageSize {
		return errors.New("capture receipt mismatch")
	}
	prefix, err := storeRead(filepath.Join(point, "prefix"), recoveryHeaderLimit+int64(len(recoveryMagic)+8))
	if err != nil || recoveryDigest(prefix) != meta.PrefixSHA {
		return errors.New("capture prefix mismatch")
	}
	info, offset, err := parseRecoveryHeader(bytes.NewReader(prefix), meta.PackageSize)
	if err != nil || offset != int64(len(prefix)) || info.Manifest.BackupID != p.BackupID || storeBinding(info) != binding {
		return errors.New("capture binding mismatch")
	}
	sha, err := storeStream(ctx, dir, point, prefix, info, io.Discard)
	if err != nil || sha != p.PackageSHA {
		return errors.New("capture dependencies unverifiable")
	}
	return nil
}

func checkCaptureRoot(ctx context.Context, dir string) error {
	return scanCaptureDir(ctx, dir, func(name string) error {
		switch name {
		case "store.json", "store.lock", "objects", "points", captureJournal:
			return nil
		default:
			return errors.New("incremental store contains an unresolved entry")
		}
	})
}

// checkPoints also checks the previous points before admitting a new capture.
// An unknown entry or damaged point blocks writes, without revoking evidence
// for a different point whose bytes still verify.
func (h captureHistory) checkPoints(ctx context.Context, dir string, root os.FileInfo) ([]BackupCaptureReceipt, bool) {
	points := append([]BackupCaptureReceipt(nil), h.Points...)
	known := map[string]bool{}
	blocked := false
	for n, p := range points {
		known[string(p.BackupID)] = true
		if p.State == "incomplete" || verifyCapturedPoint(ctx, dir, root, h.Binding, p) != nil {
			blocked = true
			if p.State == "complete" {
				points[n].State = "unverified"
			}
			points[n].Reason = "capture_unresolved"
			if _, err := os.Lstat(storePointPath(dir, p.BackupID)); p.State != "complete" && os.IsNotExist(err) {
				points[n].State, points[n].Reason = "incomplete", "canonical_point_missing"
			}
		}
	}
	err := scanCaptureDir(ctx, filepath.Join(dir, "points"), func(name string) error {
		if !known[name] {
			return errors.New("unresolved point or stage")
		}
		return nil
	})
	return points, blocked || err != nil
}

// ReconcileBackupStore only confirms the original canonical point after
// complete byte revalidation and a fresh parent sync. It never reads a live
// source, publishes a stage, exports, or starts another capture.
func ReconcileBackupStore(ctx context.Context, dir string) (points []BackupCaptureReceipt, blocked bool, err error) {
	lock, err := storeLock(dir, false)
	if err != nil {
		return nil, true, errors.New("experimental store unavailable or busy")
	}
	defer lock.Unlock()
	root, err := captureStoreDir(dir, nil)
	if err != nil {
		return nil, true, err
	}
	for _, name := range []string{"objects", "points"} {
		if _, err = captureStoreDir(filepath.Join(dir, name), root); err != nil {
			return nil, true, err
		}
	}
	binding, err := readStoreBinding(dir)
	if err != nil {
		return nil, true, err
	}
	h, err := loadCaptureHistory(dir, binding)
	if err != nil {
		return nil, true, err
	}
	points, blocked = h.checkPoints(ctx, dir, root)
	blocked = blocked || checkCaptureRoot(ctx, dir) != nil
	if err = ctx.Err(); err != nil {
		return nil, true, err
	}
	if blocked {
		return points, true, nil
	}
	last := &points[len(points)-1]
	if last.State == "publication_unconfirmed" {
		if err = fsutil.SyncDir(filepath.Join(dir, "points")); err != nil {
			return points, true, err
		}
		last.State, last.Reason = "complete", ""
		h.Points = points
		if err = h.save(dir); err != nil {
			last.State = "publication_unconfirmed"
			return points, true, err
		}
	}
	return points, false, nil
}

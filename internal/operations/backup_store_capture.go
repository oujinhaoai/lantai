//go:build lantai_incremental_experiment && (linux || darwin)

package operations

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/oujinhaoai/lantai/internal/contract/canonjson"
	"github.com/oujinhaoai/lantai/internal/contract/clock"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

// BackupCaptureReceipt reports logical bytes, not reserved disk blocks or a
// restore receipt. Capacity is the last gate measured (reserve included).
type BackupCaptureReceipt struct {
	BackupStoreReceipt
	Reason            string  `json:"reason,omitempty"`
	CapacityPhase     string  `json:"capacity_phase,omitempty"`
	FreeBytes         *uint64 `json:"free_bytes,omitempty"`
	RequiredBytes     *uint64 `json:"required_bytes,omitempty"`
	ReserveBytes      uint64  `json:"reserve_bytes"`
	PlannedWriteBytes uint64  `json:"planned_write_bytes,omitempty"`
	// Application FSCK and physical I/O are not included in these counters.
	SourceCASHashedBytes uint64 `json:"source_cas_hashed_bytes"`
	SourceCASCopiedBytes uint64 `json:"source_cas_copied_bytes"`
	DigestStreamBytes    uint64 `json:"digest_stream_bytes"`
}

// CaptureBackupStore is wired only by the synthetic acceptance harness. It
// must never drop maintenance while reading live CAS. It creates no resumable
// source record, releases no ordinary backup pin, and certifies no watermark.
func (i *Instance) CaptureBackupStore(ctx context.Context, dir string, opts BackupOptions, writeKey func(io.Writer) error) (BackupCaptureReceipt, error) {
	return i.captureBackupStore(ctx, dir, opts, writeKey, fsutil.FreeBytes)
}

// CaptureBackupStoreObserved exposes process interruption boundaries only in
// the opt-in experiment. No environment switches are read by the worker.
func (i *Instance) CaptureBackupStoreObserved(ctx context.Context, dir string, opts BackupOptions, writeKey func(io.Writer) error, observe func(string, BackupCaptureReceipt)) (BackupCaptureReceipt, error) {
	return i.captureWithCheckpoint(ctx, dir, opts, writeKey, fsutil.FreeBytes, observe)
}

func (i *Instance) captureBackupStore(ctx context.Context, dir string, opts BackupOptions, writeKey func(io.Writer) error, freeBytes func(string) (uint64, error)) (BackupCaptureReceipt, error) {
	return i.captureWithCheckpoint(ctx, dir, opts, writeKey, freeBytes, nil)
}

func (i *Instance) captureWithCheckpoint(ctx context.Context, dir string, opts BackupOptions, writeKey func(io.Writer) error, freeBytes func(string) (uint64, error), observe func(string, BackupCaptureReceipt)) (out BackupCaptureReceipt, err error) {
	out.Schema, out.State, out.Reason = "lantai.backup-store-capture/v1", "refused", "maintenance_required"
	out.ReserveBytes = i.cfg.MinFreeBytes
	defer func() {
		switch {
		case errors.Is(err, context.Canceled):
			out.Reason = "cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			out.Reason = "timeout"
		case errors.Is(err, syscall.ENOSPC) && out.Reason != "capacity_insufficient":
			out.Reason = "write_no_space"
		}
	}()
	if i.IsRecoveryDrill() || i.State() != StateMaintenance || i.gate.RequireMaintenance(ctx) != nil {
		return out, errors.New("incremental capture requires exclusive online maintenance")
	}
	if opts.BackupID != "" || opts.Destination != "" || opts.CheckDestination != nil {
		out.Reason = "ordinary_backup_options_refused"
		return out, errors.New("incremental capture cannot resume or target an ordinary backup")
	}
	release, err := i.lockBackup(ctx)
	if err != nil {
		return out, err
	}
	defer release()
	out.Reason = "store_unresolved"
	for _, source := range []string{i.layout.Home, i.cfg.SecretsDir} {
		if _, err = independentTarget(source, dir); err != nil {
			return out, err
		}
	}
	root, err := captureStoreDir(dir, nil)
	if err != nil {
		return out, err
	}
	capacity := func(phase string, extra uint64) error {
		out.CapacityPhase, out.FreeBytes, out.RequiredBytes = phase, nil, nil
		out.Reason = "capacity_unknown"
		if err := ctx.Err(); err != nil {
			return err
		}
		if extra > ^uint64(0)-out.ReserveBytes {
			return errors.New("incremental capacity overflow")
		}
		required := extra + out.ReserveBytes
		out.RequiredBytes = &required
		free, e := freeBytes(dir)
		if e != nil {
			return e
		}
		out.FreeBytes = &free
		if free < required {
			out.Reason = "capacity_insufficient"
			return syscall.ENOSPC
		}
		out.Reason = ""
		return nil
	}
	if err = capacity("admission", 0); err != nil {
		return out, err
	}
	out.Reason = "store_unresolved"
	lock, err := storeLock(dir, true)
	if err != nil {
		return out, err
	}
	defer lock.Unlock()
	if err = checkCaptureRoot(ctx, dir); err != nil {
		return out, err
	}
	out.Reason = "key_binding"
	var key bytes.Buffer
	defer func() { clear(key.Bytes()) }()
	if !opts.KeyID.Valid() || opts.Check == nil || opts.Watermarks == nil || writeKey == nil {
		return out, errors.New("incremental capture requires the application capture checks and recovery material")
	}
	if err = writeKey(&key); err != nil {
		return out, err
	}
	if key.Len() == 0 || key.Len() > 4096 {
		return out, errors.New("incremental capture: invalid recovery material length")
	}
	marker := i.Marker()
	binding := backupStoreBinding{Schema: backupStoreSchema, InstanceID: marker.InstanceID, RecoveryEpoch: marker.RecoveryEpoch, KeyID: opts.KeyID, KeySHA: recoveryDigest(key.Bytes())}
	old, err := readStoreBinding(dir)
	fresh := errors.Is(err, os.ErrNotExist)
	if !fresh && (err != nil || binding != old) {
		return out, errors.New("incremental store binding unavailable or different")
	}
	out.Reason = "store_unresolved"
	objects, points := filepath.Join(dir, "objects"), filepath.Join(dir, "points")
	if fresh {
		raw, e := json.Marshal(binding)
		if e != nil {
			return out, e
		}
		if err = storeInstallBytes(ctx, filepath.Join(dir, "store.json"), raw); err != nil {
			return out, err
		}
		for _, path := range []string{objects, points} {
			if err = storeDir(path, true); err != nil {
				return out, err
			}
		}
	}
	objectsInfo, err := captureStoreDir(objects, root)
	if err != nil {
		return out, err
	}
	pointsInfo, err := captureStoreDir(points, root)
	if err != nil {
		return out, err
	}
	history := captureHistory{Binding: binding}
	if !fresh {
		history, err = loadCaptureHistory(dir, binding)
		if err != nil || len(history.Points) >= maxLabPoints || history.Points[len(history.Points)-1].State != "complete" {
			return out, errors.New("incremental store requires original capture reconciliation")
		}
	}
	if _, blocked := history.checkPoints(ctx, dir, root); blocked {
		return out, errors.New("incremental store contains an unresolved point")
	}
	check := func(context.Context) error {
		for _, path := range []struct {
			name string
			info os.FileInfo
		}{{dir, root}, {objects, objectsInfo}, {points, pointsInfo}} {
			current, e := captureStoreDir(path.name, root)
			if e != nil || !os.SameFile(path.info, current) {
				return errors.New("incremental store directory unavailable or replaced")
			}
		}
		return ctx.Err()
	}
	if err = check(ctx); err != nil {
		return out, err
	}
	id, err := i.ids.New()
	if err != nil {
		return out, err
	}
	out.BackupID = id
	out.State, out.Reason = "incomplete", "capture_allocated"
	history.Points = append(history.Points, out)
	if err = history.save(dir); err != nil {
		return out, err
	}
	if observe != nil {
		observe("allocated", out)
	}
	stage, err := os.MkdirTemp(points, ".capture-"+string(id)+"-")
	if err != nil {
		return out, err
	}
	// Never adopt or clean an unknown stage after failure. Only the canonical
	// point name is exportable; the shared objects are append-only.
	out.State, out.Reason = "incomplete", "freeze_failed"
	if err = fsutil.SyncDir(points); err != nil {
		return out, err
	}
	snapshot := filepath.Join(stage, "snapshot")
	if err = os.Mkdir(snapshot, 0700); err != nil {
		return out, err
	}
	m := BackupManifest{Contract: BackupContract, BackupID: id, State: "capturing", CreatedAt: i.clock.Now(), KeyID: opts.KeyID, Files: []BackupFile{}, Blobs: []BackupFile{}}
	opts.CheckDestination = check
	missing := map[string]bool{}
	var newBytes, blobBytes uint64
	err = i.freezeBackup(ctx, snapshot, &m, opts, func() error {
		out.Reason = "object_unverified"
		for _, item := range m.Blobs {
			if uint64(item.Size) > uint64(recoverySizeLimit)-blobBytes {
				return errors.New("incremental CAS exceeds package limit")
			}
			blobBytes += uint64(item.Size)
			name := filepath.Join(objects, item.SHA256)
			if _, e := os.Lstat(name); errors.Is(e, fs.ErrNotExist) {
				missing[item.SHA256] = true
				newBytes += uint64(item.Size)
			} else if e != nil {
				return e
			} else if e = storeCheck(ctx, name, item.Size, item.SHA256, io.Discard); e != nil {
				return e
			}
		}
		out.SourceCASHashedBytes = blobBytes
		out.Reason = "capacity_unknown"
		nonCAS, e := frozenSourceBytes(ctx, i.layout.Home)
		if e != nil {
			return e
		}
		if e = capacity("freeze", newBytes+3*nonCAS); e != nil {
			return e
		}
		out.Reason = "freeze_failed"
		return nil
	})
	if err != nil {
		return out, err
	}
	m.State, m.CompletedAt = "complete", i.clock.Now()
	out.Reason = "inventory_failed"
	info, prefix, raw, complete, err := capturePackageInventory(m, key.Bytes())
	if err != nil {
		return out, err
	}
	out.PackageSize = info.Size
	// Exact remaining logical payload plus bounded point.json/COMPLETE bytes;
	// the package footer is included in this conservative check but not stored.
	out.PlannedWriteBytes = uint64(info.Size) - blobBytes + newBytes + 4096 + 128
	if err = capacity("install", out.PlannedWriteBytes); err != nil {
		return out, err
	}
	out.Reason = "install_failed"
	if err = installCaptureEntries(ctx, i.layout.Home, snapshot, dir, stage, info, raw, complete, key.Bytes(), missing, check, &out); err != nil {
		return out, err
	}
	out.Reason = "verification_failed"
	if err = verifyFrozenBackup(ctx, snapshot, m, func(item BackupFile) error {
		return storeCheck(ctx, filepath.Join(objects, item.SHA256), item.Size, item.SHA256, io.Discard)
	}); err != nil {
		return out, err
	}
	if err = storeInstallBytes(ctx, filepath.Join(stage, "prefix"), prefix); err != nil {
		return out, err
	}
	// Reconstruct the container only into a counting discard sink. Capture
	// never creates the temporary or final full package used by export.
	out.PackageSHA, err = storeStream(ctx, dir, stage, prefix, info, byteCounter{&out.DigestStreamBytes})
	if err != nil {
		return out, err
	}
	meta, err := json.Marshal(backupStorePoint{Schema: backupStorePointSchema, PackageSHA: out.PackageSHA, PackageSize: info.Size, PrefixSHA: recoveryDigest(prefix)})
	if err != nil {
		return out, err
	}
	if err = storeInstallBytes(ctx, filepath.Join(stage, "point.json"), meta); err != nil {
		return out, err
	}
	if err = storeInstallBytes(ctx, filepath.Join(stage, "COMPLETE"), []byte(recoveryDigest(meta)+"\n")); err != nil {
		return out, err
	}
	// Remove only this invocation's non-CAS scratch copy, not any point,
	// shared object, or unknown temporary content from a previous invocation.
	if err = os.RemoveAll(snapshot); err != nil {
		return out, err
	}
	if err = fsutil.SyncDir(stage); err != nil {
		return out, err
	}
	if err = capacity("publish", 0); err != nil {
		return out, err
	}
	out.Reason = "publish_failed"
	if err = check(ctx); err != nil {
		return out, err
	}
	prepared := out
	prepared.State, prepared.Reason = "publication_unconfirmed", ""
	history.Points[len(history.Points)-1] = prepared
	if err = history.save(dir); err != nil {
		return out, err
	}
	if observe != nil {
		observe("staged", out)
	}
	if err = check(ctx); err != nil {
		return out, err
	}
	if err = publishRecoveryPackage(stage, storePointPath(dir, id)); err != nil {
		return out, err
	}
	out.State = "publication_unconfirmed"
	if observe != nil {
		observe("renamed", out)
	}
	if err = fsutil.SyncDir(points); err != nil {
		return out, err
	}
	out.State, out.Reason = "complete", ""
	history.Points[len(history.Points)-1] = out
	if err = history.save(dir); err != nil {
		out.State = "publication_unconfirmed"
		return out, err
	}
	return out, nil
}

func captureStoreDir(dir string, root os.FileInfo) (os.FileInfo, error) {
	if err := storeDir(dir, false); err != nil {
		return nil, err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok || !st.IsDir() || st.Mode().Perm() != 0700 || int(s.Uid) != os.Geteuid() || (root != nil && s.Dev != root.Sys().(*syscall.Stat_t).Dev) {
		return nil, errors.New("incremental store requires owner-private directories on one local filesystem")
	}
	return st, nil
}

func scanCaptureDir(ctx context.Context, dir string, check func(string) error) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	for count := 0; ; {
		if err = ctx.Err(); err != nil {
			return err
		}
		names, e := f.Readdirnames(128)
		count += len(names)
		if count > 100000 {
			return errors.New("incremental store exceeds directory scan bound")
		}
		for _, name := range names {
			if err = check(name); err != nil {
				return err
			}
		}
		if errors.Is(e, io.EOF) {
			return nil
		}
		if e != nil {
			return e
		}
	}
}

func frozenSourceBytes(ctx context.Context, home string) (uint64, error) {
	var total uint64
	for _, base := range []string{"db", "instance.json", "config.yaml", "projects", "trash", "staging", "quarantine", "audit", "logs"} {
		start := filepath.Join(home, base)
		err := filepath.WalkDir(start, func(path string, d fs.DirEntry, err error) error {
			if e := ctx.Err(); e != nil {
				return e
			}
			if path == start && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || d.IsDir() {
				return err
			}
			st, e := d.Info()
			if e != nil {
				return e
			}
			if !st.Mode().IsRegular() || st.Size() < 0 || uint64(st.Size()) > uint64(recoverySizeLimit)-total {
				return errors.New("incremental capture: source capacity unknown")
			}
			total += uint64(st.Size())
			return nil
		})
		if err != nil {
			return 0, err
		}
	}
	return total, nil
}

func capturePackageInventory(m BackupManifest, key []byte) (RecoveryPackageInfo, []byte, []byte, []byte, error) {
	var zero RecoveryPackageInfo
	raw, err := json.Marshal(m)
	if err != nil {
		return zero, nil, nil, nil, err
	}
	raw, err = canonjson.Canonicalize(raw)
	if err != nil {
		return zero, nil, nil, nil, err
	}
	raw = append(raw, '\n')
	if len(raw) > recoveryHeaderLimit {
		return zero, nil, nil, nil, errors.New("incremental capture: snapshot manifest exceeds limit")
	}
	complete := []byte(string(digest.Of(raw)) + "\n")
	p := RecoveryPackageManifest{Contract: RecoveryPackageContract, PackageID: ids.New(), BackupID: m.BackupID, InstanceID: m.InstanceID, RecoveryEpoch: m.RecoveryEpoch, KeyID: m.KeyID, ManifestDigest: digest.Of(raw), CapturedAt: clock.Format(m.CreatedAt), Sensitive: true}
	for _, files := range [][]BackupFile{m.Files, m.Blobs} {
		for _, f := range files {
			p.Files = append(p.Files, RecoveryPackageFile{Path: "snapshot/" + f.Stored, Size: f.Size, SHA256: f.SHA256})
		}
	}
	p.Files = append(p.Files,
		RecoveryPackageFile{Path: "snapshot/manifest.json", Size: int64(len(raw)), SHA256: recoveryDigest(raw)},
		RecoveryPackageFile{Path: "snapshot/COMPLETE", Size: int64(len(complete)), SHA256: recoveryDigest(complete)})
	sort.Slice(p.Files, func(a, b int) bool { return p.Files[a].Path < p.Files[b].Path })
	p.Files = append(p.Files, RecoveryPackageFile{Path: recoveryKeyPath, Size: int64(len(key)), SHA256: recoveryDigest(key)})
	header, err := encodeRecoveryHeader(p)
	if err != nil {
		return zero, nil, nil, nil, err
	}
	size, err := recoveryPackageSize(header, p.Files)
	if err != nil {
		return zero, nil, nil, nil, err
	}
	prefix := binary.BigEndian.AppendUint64([]byte(recoveryMagic), uint64(len(header)))
	prefix = append(prefix, header...)
	info, _, err := parseRecoveryHeader(bytes.NewReader(prefix), size)
	if err == nil {
		err = verifyRecoverySnapshotInventory(info, raw, complete)
	}
	return info, prefix, raw, complete, err
}

func installCaptureEntries(ctx context.Context, home, snapshot, dir, stage string, info RecoveryPackageInfo, raw, complete, key []byte, missing map[string]bool, check func(context.Context) error, out *BackupCaptureReceipt) error {
	if err := storeDir(filepath.Join(stage, "entries"), true); err != nil {
		return err
	}
	live, err := os.OpenRoot(home)
	if err != nil {
		return err
	}
	defer live.Close()
	frozen, err := os.OpenRoot(snapshot)
	if err != nil {
		return err
	}
	defer frozen.Close()
	for index, item := range info.Manifest.Files {
		if err = check(ctx); err != nil {
			return err
		}
		name, blob, e := storeEntryName(dir, stage, index, item)
		if e != nil {
			return e
		}
		if blob && !missing[item.SHA256] {
			if e = storeCheck(ctx, name, item.Size, item.SHA256, io.Discard); e != nil {
				return e
			}
			// A previous interrupted install must also pass directory durability.
			if e = fsutil.SyncDir(filepath.Dir(name)); e != nil {
				return e
			}
			out.ReusedBlobCount++
			out.ReusedBlobBytes += item.Size
			continue
		}
		var r io.Reader
		var f *os.File
		switch item.Path {
		case recoveryKeyPath:
			r = bytes.NewReader(key)
		case "snapshot/manifest.json":
			r = bytes.NewReader(raw)
		case "snapshot/COMPLETE":
			r = bytes.NewReader(complete)
		default:
			src := frozen
			if blob {
				src = live
			}
			rel := strings.TrimPrefix(item.Path, "snapshot/")
			if e = regularPath(src, rel); e != nil {
				return e
			}
			f, e = src.Open(rel)
			if e != nil {
				return e
			}
			r = f
		}
		if blob {
			r = io.TeeReader(r, byteCounter{&out.SourceCASCopiedBytes})
		}
		installed, e := storeInstall(ctx, name, r, item.Size, item.SHA256)
		if f != nil {
			e = errors.Join(e, f.Close())
		}
		if e != nil {
			return e
		}
		if !installed {
			return errors.New("incremental capture: destination entry appeared during capture")
		}
		if blob {
			out.NewBlobCount++
			out.NewBlobBytes += item.Size
		}
	}
	return nil
}

type byteCounter struct{ total *uint64 }

func (c byteCounter) Write(p []byte) (int, error) {
	*c.total += uint64(len(p))
	return len(p), nil
}

package operations

// Offline, append-only sharing of already complete recovery packages. The
// original package is the format authority: a point retains the exact prefix,
// per-point entries, and references to verified immutable CAS object bytes.
// No active-instance read, capture, network, retirement, or GC is introduced.
import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
)

const backupStoreSchema = "lantai.offline-backup-store/v1"
const backupStorePointSchema = "lantai.offline-backup-point/v1"

type backupStoreBinding struct {
	Schema        string `json:"schema"`
	InstanceID    ids.ID `json:"instance_id"`
	KeyID         ids.ID `json:"key_id"`
	RecoveryEpoch int64  `json:"recovery_epoch"`
	KeySHA        string `json:"key_sha256"`
}
type backupStorePoint struct {
	Schema      string `json:"schema"`
	PackageSHA  string `json:"package_sha256"`
	PackageSize int64  `json:"package_size"`
	PrefixSHA   string `json:"prefix_sha256"`
}

// BackupStoreReceipt contains aggregates only; it is not a restore receipt or
// evidence that the backing file system survives physical power loss.
type BackupStoreReceipt struct {
	Schema          string `json:"schema"`
	BackupID        ids.ID `json:"backup_id"`
	State           string `json:"state"`
	PackageSHA      string `json:"package_sha256"`
	PackageSize     int64  `json:"package_size"`
	NewBlobCount    int    `json:"new_blob_count"`
	NewBlobBytes    int64  `json:"new_blob_bytes"`
	ReusedBlobCount int    `json:"reused_blob_count"`
	ReusedBlobBytes int64  `json:"reused_blob_bytes"`
}

func storeSupported() error {
	// Directory privacy and no-replace rename/fsync are essential to this first
	// implementation. Do not weaken them on platforms lacking verified support.
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return fsutil.ErrUnsupported
	}
	return nil
}
func storeLocalDisk(name string) error {
	info, err := fsutil.Inspect(name)
	if err != nil {
		return err
	}
	if !info.Known || info.Remote || info.FUSE || info.Type == "tmpfs" {
		return errors.New("backup store: verified local persistent filesystem required")
	}
	return nil
}
func storeRequireSpace(dir string, size int64) error {
	free, err := fsutil.FreeBytes(dir)
	if err != nil {
		return err
	}
	if size < 0 || uint64(size) > free {
		return syscall.ENOSPC
	}
	return nil
}
func storeDir(name string, create bool) error {
	if !filepath.IsAbs(name) || filepath.Clean(name) != name {
		return errors.New("backup store: canonical absolute directory required")
	}
	st, err := os.Lstat(name)
	if errors.Is(err, os.ErrNotExist) && create {
		parent := filepath.Dir(name)
		resolved, e := filepath.EvalSymlinks(parent)
		if e != nil || resolved != parent {
			return errors.New("backup store: real directory parent required")
		}
		if err = storeLocalDisk(parent); err != nil {
			return err
		}
		if err = os.Mkdir(name, 0700); err != nil {
			return err
		}
		if err = fsutil.SyncDir(parent); err != nil {
			return err
		}
		st, err = os.Lstat(name)
	}
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 {
		return errors.New("backup store: real private directory required")
	}
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil || resolved != name {
		return errors.New("backup store: directory links rejected")
	}
	if err = storeLocalDisk(name); err != nil {
		return err
	}
	if err = fsutil.CheckPrivate(name); err != nil {
		return err
	}
	if create {
		return fsutil.SyncDir(filepath.Dir(name))
	}
	return nil
}
func storeOpen(name string) (*os.File, error) {
	st, err := os.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("backup store: regular private file required")
	}
	if err = recoveryExportMetadata(st); err != nil {
		return nil, err
	}
	if err = fsutil.CheckPrivateFile(name); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(name, os.O_RDONLY|recoveryExportOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(st, actual) {
		f.Close()
		return nil, errors.New("backup store: file identity changed")
	}
	return f, nil
}
func storeRead(name string, limit int64) ([]byte, error) {
	f, err := storeOpen(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("backup store: metadata exceeds bound")
	}
	return raw, nil
}
func storeCheck(ctx context.Context, name string, size int64, sha string, dst io.Writer) error {
	f, err := storeOpen(name)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() != size {
		return errors.New("backup store: entry size differs")
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(contextReader{ctx, f}, size+1))
	if err != nil {
		return err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != sha {
		return errors.New("backup store: entry integrity differs")
	}
	return nil
}

// No replacement of existing entries, even if corrupt. A durable partial
// import can resume using exactly the same source package, never a new point.
func storeInstall(ctx context.Context, name string, src io.Reader, size int64, sha string) (bool, error) {
	if _, err := os.Lstat(name); err == nil {
		if err = storeCheck(ctx, name, size, sha, io.Discard); err != nil {
			return false, err
		}
		return false, fsutil.SyncDir(filepath.Dir(name))
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	tmp, err := fsutil.CreatePrivateTemp(filepath.Dir(name), ".backup-store-")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(contextReader{ctx, src}, size+1))
	if err != nil {
		return false, err
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != sha {
		return false, errors.New("backup store: source entry changed")
	}
	if err = tmp.Sync(); err != nil {
		return false, err
	}
	if err = tmp.Close(); err != nil {
		return false, err
	}
	if err = publishRecoveryPackage(tmp.Name(), name); err != nil {
		return false, err
	}
	if err = fsutil.SyncDir(filepath.Dir(name)); err != nil {
		return false, err
	}
	return true, storeCheck(ctx, name, size, sha, io.Discard)
}
func storeInstallBytes(ctx context.Context, name string, raw []byte) error {
	_, err := storeInstall(ctx, name, bytes.NewReader(raw), int64(len(raw)), recoveryDigest(raw))
	return err
}
func storeBinding(info RecoveryPackageInfo) backupStoreBinding {
	b := backupStoreBinding{Schema: backupStoreSchema, InstanceID: info.Manifest.InstanceID, KeyID: info.Manifest.KeyID, RecoveryEpoch: info.Manifest.RecoveryEpoch}
	for _, item := range info.Manifest.Files {
		if item.Path == recoveryKeyPath {
			b.KeySHA = item.SHA256
		}
	}
	return b
}
func storeBindingValid(b backupStoreBinding) bool {
	return b.Schema == backupStoreSchema && b.InstanceID.Valid() && b.KeyID.Valid() && b.RecoveryEpoch >= 1 && digest.Digest("sha256:"+b.KeySHA).Valid()
}
func storeLock(dir string, create bool) (*fsutil.Lock, error) {
	if err := storeDir(dir, create); err != nil {
		return nil, err
	}
	marker := filepath.Join(dir, "store.json")
	if _, err := os.Lstat(marker); errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, err
		}
		// Never initialize an existing unrelated directory. A previous interrupted
		// initialization may leave only the non-sensitive lock file.
		entries, e := os.ReadDir(dir)
		if e != nil {
			return nil, e
		}
		for _, entry := range entries {
			if entry.Name() != "store.lock" {
				return nil, errors.New("backup store: unrelated or unresolved directory")
			}
		}
	} else if err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, "store.lock")
	// TryLock's generic diagnostic file is 0644 by default; this dedicated
	// private store creates its lock without replacing any previous inode.
	f, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err == nil {
		if err = f.Close(); err != nil {
			return nil, err
		}
		if err = fsutil.SyncDir(dir); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	st, err := os.Lstat(lockPath)
	if err != nil || !st.Mode().IsRegular() || recoveryExportMetadata(st) != nil {
		return nil, errors.New("backup store: unsafe lock")
	}

	return fsutil.TryLock(lockPath)
}
func readStoreBinding(dir string) (backupStoreBinding, error) {
	var b backupStoreBinding
	raw, err := storeRead(filepath.Join(dir, "store.json"), 4096)
	if err != nil {
		return b, err
	}
	if err = json.Unmarshal(raw, &b); err != nil || !storeBindingValid(b) {
		return b, errors.New("backup store: invalid store binding")
	}
	return b, nil
}
func storePointPath(dir string, id ids.ID) string { return filepath.Join(dir, "points", string(id)) }
func storeEntryName(dir, point string, n int, item RecoveryPackageFile) (string, bool, error) {
	if strings.HasPrefix(item.Path, "snapshot/blobs/") {
		p := strings.TrimPrefix(item.Path, "snapshot/")
		if !validBackupBlob(BackupFile{Path: p, Stored: p, SHA256: item.SHA256, Size: item.Size}) {
			return "", false, errors.New("backup store: invalid CAS entry")
		}
		return filepath.Join(dir, "objects", item.SHA256), true, nil
	}
	return filepath.Join(point, "entries", fmt.Sprintf("%06d", n)), false, nil
}
func storeStream(ctx context.Context, dir, point string, prefix []byte, info RecoveryPackageInfo, w io.Writer) (string, error) {
	h := sha256.New()
	dst := io.MultiWriter(w, h)
	if _, err := dst.Write(prefix); err != nil {
		return "", err
	}
	for n, item := range info.Manifest.Files {
		name, _, err := storeEntryName(dir, point, n, item)
		if err != nil {
			return "", err
		}
		if err = storeCheck(ctx, name, item.Size, item.SHA256, dst); err != nil {
			return "", err
		}
	}
	footer := h.Sum(nil)
	if _, err := dst.Write(footer); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ImportBackupStore imports one already published package. Deep database and
// snapshot verification uses the original recovery reader on the same input
// descriptor. This offline stage needs temporary full-snapshot space; it is
// not an incremental capture from a running instance.
func ImportBackupStore(ctx context.Context, dir, file string) (out BackupStoreReceipt, resultErr error) {
	defer func() { resultErr = recoveryBuildError("store_import", resultErr) }()
	if err := storeSupported(); err != nil {
		return out, err
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return out, err
	}
	file, err = filepath.Abs(file)
	if err != nil {
		return out, err
	}
	if _, err = independentTarget(dir, file); err != nil {
		return out, err
	}
	if err = storeLocalDisk(filepath.Dir(file)); err != nil {
		return out, err
	}
	f, info, err := OpenExportRecoveryPackage(ctx, file)
	if err != nil {
		return out, err
	}
	defer f.Close()
	_, offset, err := readRecoveryHeader(f)
	if err != nil {
		return out, err
	}
	prefix := make([]byte, offset)
	if _, err = f.ReadAt(prefix, 0); err != nil {
		return out, err
	}
	binding := storeBinding(info)
	lock, err := storeLock(dir, true)
	if err != nil {
		return out, err
	}
	defer lock.Unlock()
	marker := filepath.Join(dir, "store.json")
	existing, err := readStoreBinding(dir)
	newStore := errors.Is(err, os.ErrNotExist)
	if !newStore {
		if err != nil {
			return out, err
		}
		if existing != binding {
			return out, errors.New("backup store: different instance, epoch or recovery material")
		}
	}
	if err = storeRequireSpace(dir, info.Size); err != nil {
		return out, err
	}
	// Deep verification precedes establishing a new store identity or point.
	check, err := os.MkdirTemp(dir, ".verify-")
	if err != nil {
		return out, err
	}
	// This directory was created by this invocation. Unknown older staging is
	// not discovered or deleted. Never silently report successful cleanup.
	defer func() {
		if check != "" {
			if e := os.RemoveAll(check); e != nil && resultErr == nil {
				resultErr = e
			}
		}
	}()
	if _, err = extractVerifiedRecovery(ctx, f, info, offset, filepath.Join(check, "snapshot"), func(r io.Reader) error { _, e := io.Copy(io.Discard, r); return e }); err != nil {
		return out, err
	}
	// The private full-snapshot staging is no longer needed. Release its
	// verified bytes before installing the new entries; never delete the
	// original package or any preexisting shared data.
	if err = os.RemoveAll(check); err != nil {
		return out, err
	}
	check = ""
	if newStore {
		raw, e := json.Marshal(binding)
		if e != nil {
			return out, e
		}
		if err = storeInstallBytes(ctx, marker, raw); err != nil {
			return out, err
		}
	}
	for _, name := range []string{"objects", "points"} {
		if err = storeDir(filepath.Join(dir, name), true); err != nil {
			return out, err
		}
	}
	point := storePointPath(dir, info.Manifest.BackupID)
	meta := backupStorePoint{Schema: backupStorePointSchema, PackageSHA: info.SHA256, PackageSize: info.Size, PrefixSHA: recoveryDigest(prefix)}
	raw, err := json.Marshal(meta)
	if err != nil {
		return out, err
	}
	if err = storeDir(point, true); err != nil {
		return out, err
	}
	// An interrupted directory creation may have no intent yet. Only an empty
	// directory can be bound; ambiguous contents are preserved and refused.
	if _, err = os.Lstat(filepath.Join(point, "point.json")); errors.Is(err, os.ErrNotExist) {
		entries, e := os.ReadDir(point)
		if e != nil {
			return out, e
		}
		if len(entries) != 0 {
			return out, errors.New("backup store: unresolved point directory")
		}
	} else if err != nil {
		return out, err
	}
	if err = storeInstallBytes(ctx, filepath.Join(point, "point.json"), raw); err != nil {
		return out, err
	}
	if err = storeInstallBytes(ctx, filepath.Join(point, "prefix"), prefix); err != nil {
		return out, err
	}
	if err = storeDir(filepath.Join(point, "entries"), true); err != nil {
		return out, err
	}
	out = BackupStoreReceipt{Schema: "lantai.backup-store-receipt/v1", BackupID: info.Manifest.BackupID, State: "importing", PackageSHA: info.SHA256, PackageSize: info.Size}
	for n, item := range info.Manifest.Files {
		name, blob, e := storeEntryName(dir, point, n, item)
		if e != nil {
			return out, e
		}
		installed, e := storeInstall(ctx, name, io.NewSectionReader(f, offset, item.Size), item.Size, item.SHA256)
		if e != nil {
			return out, e
		}
		offset += item.Size
		if blob {
			if installed {
				out.NewBlobCount++
				out.NewBlobBytes += item.Size
			} else {
				out.ReusedBlobCount++
				out.ReusedBlobBytes += item.Size
			}
		}
	}
	// Before accepting COMPLETE, prove reconstruction has EXACT original bytes.
	sha, err := storeStream(ctx, dir, point, prefix, info, io.Discard)
	if err != nil {
		return out, err
	}
	if sha != info.SHA256 {
		return out, errors.New("backup store: source package digest differs")
	}
	if err = storeInstallBytes(ctx, filepath.Join(point, "COMPLETE"), []byte(recoveryDigest(raw)+"\n")); err != nil {
		return out, err
	}
	out.State = "complete"
	return out, nil
}

// ExportBackupStore reconstructs the original independent v1 bearer package;
// no new restore format or approval path is created. Only complete points can
// export. Existing exports must verify byte-identically, never be overwritten.
func ExportBackupStore(ctx context.Context, dir string, id ids.ID, target string) (out BackupStoreReceipt, resultErr error) {
	defer func() { resultErr = recoveryBuildError("store_export", resultErr) }()
	if err := storeSupported(); err != nil {
		return out, err
	}
	if !id.Valid() {
		return out, errors.New("backup store: original backup ID required")
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return out, err
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return out, err
	}
	if _, err = independentTarget(dir, target); err != nil {
		return out, err
	}
	if err = storeDir(filepath.Dir(target), false); err != nil {
		return out, err
	}
	lock, err := storeLock(dir, false)
	if err != nil {
		return out, err
	}
	defer lock.Unlock()
	binding, err := readStoreBinding(dir)
	if err != nil {
		return out, err
	}
	point := storePointPath(dir, id)
	for _, name := range []string{filepath.Join(dir, "objects"), filepath.Join(dir, "points"), point, filepath.Join(point, "entries")} {
		if err = storeDir(name, false); err != nil {
			return out, err
		}
	}
	raw, err := storeRead(filepath.Join(point, "point.json"), 4096)
	if err != nil {
		return out, err
	}
	complete, err := storeRead(filepath.Join(point, "COMPLETE"), 128)
	if err != nil {
		return out, err
	}
	if string(complete) != recoveryDigest(raw)+"\n" {
		return out, errors.New("backup store: point not complete")
	}
	var meta backupStorePoint
	if err = json.Unmarshal(raw, &meta); err != nil || meta.Schema != backupStorePointSchema || !digest.Digest("sha256:"+meta.PackageSHA).Valid() {
		return out, errors.New("backup store: invalid point binding")
	}
	prefix, err := storeRead(filepath.Join(point, "prefix"), recoveryHeaderLimit+int64(len(recoveryMagic)+8))
	if err != nil {
		return out, err
	}
	if recoveryDigest(prefix) != meta.PrefixSHA {
		return out, errors.New("backup store: prefix integrity differs")
	}
	info, offset, err := parseRecoveryHeader(bytes.NewReader(prefix), meta.PackageSize)
	if err != nil {
		return out, err
	}
	if offset != int64(len(prefix)) || info.Manifest.BackupID != id || storeBinding(info) != binding {
		return out, errors.New("backup store: point identity differs")
	}
	out = BackupStoreReceipt{Schema: "lantai.backup-store-receipt/v1", BackupID: id, State: "exporting", PackageSHA: meta.PackageSHA, PackageSize: meta.PackageSize}
	if _, err = os.Lstat(target); err == nil {
		// Even on an export replay, missing/corrupt store objects cannot be hidden
		// by a previously written independent package.
		sha, e := storeStream(ctx, dir, point, prefix, info, io.Discard)
		if e != nil {
			return out, e
		}
		if sha != meta.PackageSHA {
			return out, errors.New("backup store: reconstructed digest differs")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if err = storeRequireSpace(filepath.Dir(target), meta.PackageSize); err != nil {
			return out, err
		}
		tmp, e := fsutil.CreatePrivateTemp(filepath.Dir(target), ".backup-store-export-")
		if e != nil {
			return out, e
		}
		defer os.Remove(tmp.Name())
		defer tmp.Close()
		sha, e := storeStream(ctx, dir, point, prefix, info, tmp)
		if e != nil {
			return out, e
		}
		if sha != meta.PackageSHA {
			return out, errors.New("backup store: reconstructed digest differs")
		}
		if err = tmp.Sync(); err != nil {
			return out, err
		}
		if err = tmp.Close(); err != nil {
			return out, err
		}
		vf, verified, e := OpenExportRecoveryPackage(ctx, tmp.Name())
		if e != nil {
			return out, e
		}
		vf.Close()
		if verified.SHA256 != meta.PackageSHA {
			return out, errors.New("backup store: staged export differs")
		}
		if err = publishRecoveryPackage(tmp.Name(), target); err != nil {
			return out, err
		}
	} else {
		return out, err
	}
	if err = fsutil.SyncDir(filepath.Dir(target)); err != nil {
		return out, err
	}
	vf, verified, err := OpenExportRecoveryPackage(ctx, target)
	if err != nil {
		return out, err
	}
	defer vf.Close()
	if verified.SHA256 != meta.PackageSHA || verified.Size != meta.PackageSize {
		return out, errors.New("backup store: final export differs")
	}
	out.State = "exported"
	return out, nil
}

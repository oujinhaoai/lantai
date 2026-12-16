package application

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/oujinhaoai/lantai/internal/backupmgmt"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/platform/fsutil"
	"github.com/oujinhaoai/lantai/internal/storage/fileop"
)

func privateBackupDirectory(st os.FileInfo) bool {
	return st.IsDir() && backupPrivateOwner(st) && (runtime.GOOS == "windows" || st.Mode().Perm() == 0700)
}

// A new job retains the exact directory that passed admission. A captured
// resume may instead need to reconcile an already installed final package.
type backupTarget struct {
	dir     string
	info    os.FileInfo
	final   os.FileInfo
	created bool
}

func (t backupTarget) check() error {
	st, err := os.Lstat(t.dir)
	if err != nil {
		return err
	}
	if !st.IsDir() || !os.SameFile(t.info, st) {
		return operations.ErrRecoveryPublishUnsafe
	}
	if !privateBackupDirectory(st) {
		return fsutil.ErrInsecurePermissions
	}
	if t.final != nil {
		current, err := os.Lstat(operations.RecoveryPackagePath(t.dir))
		if err != nil || !os.SameFile(current, t.final) {
			return &operations.RecoveryPackageAccessError{Reason: "backup_package_changed"}
		}
	}
	return nil
}

// Never remove an existing job, a replacement, or anything inside a directory.
func (t backupTarget) removeEmpty() error {
	if !t.created {
		return nil
	}
	st, err := os.Lstat(t.dir)
	if err != nil || !os.SameFile(t.info, st) || !st.IsDir() {
		return operations.ErrRecoveryProbeCleanup
	}
	if err = os.Remove(t.dir); err != nil {
		return errors.Join(operations.ErrRecoveryProbeCleanup, err)
	}
	if err = fsutil.SyncDir(filepath.Dir(t.dir)); err != nil {
		return errors.Join(operations.ErrRecoveryProbeCleanup, err)
	}
	return nil
}

func publicationCode(err error) string {
	var access *operations.RecoveryPackageAccessError
	switch {
	case errors.Is(err, os.ErrPermission), errors.Is(err, fsutil.ErrInsecurePermissions),
		errors.As(err, &access) && (access.Reason == "backup_package_permissions" || access.Reason == "backup_package_owner"):
		return "backup_publish_permission_denied"
	case fileop.Classify(err) == errcode.StorageFull:
		return "backup_publish_insufficient_space"
	case errors.Is(err, operations.ErrRecoveryPublishUnsupported):
		return "backup_publish_unsupported"
	case errors.Is(err, operations.ErrRecoveryPublishUnsafe), errors.As(err, &access), errors.Is(err, os.ErrExist):
		return "backup_publish_unsafe"
	case errors.Is(err, operations.ErrRecoveryProbeCleanup):
		return "backup_publish_cleanup_failed"
	default:
		return "backup_publish_check_failed"
	}
}

func (b *BackupControl) probeTarget(t backupTarget) error {
	if b.testPublicationFault != nil {
		if err := b.testPublicationFault(t.dir); err != nil {
			return err
		}
	}
	if err := t.check(); err != nil {
		return err
	}
	if err := operations.ProbeRecoveryPublication(t.dir); err != nil {
		return err
	}
	return t.check()
}

func (b *BackupControl) prepareTarget(t *backupTarget, resume, captured bool) error {
	var err error
	if resume {
		t.info, err = os.Lstat(t.dir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if captured && t.info == nil {
			// Only operations may rebuild a missing destination from a valid
			// capture-reset journal. Never recreate a lost frozen point here.
			return nil
		}
	}
	if t.info == nil {
		if err = os.Mkdir(t.dir, 0700); err != nil {
			return err
		}
		t.created = true
		t.info, err = os.Lstat(t.dir)
		if err != nil {
			return err
		}
		if err = fsutil.SyncDir(b.root); err != nil {
			return err
		}
	}
	if !t.info.IsDir() {
		return operations.ErrRecoveryPublishUnsafe
	}
	if !privateBackupDirectory(t.info) {
		return fsutil.ErrInsecurePermissions
	}
	if captured {
		t.final, err = os.Lstat(operations.RecoveryPackagePath(t.dir))
		if err == nil {
			// No new publication needed. The worker still checks the source,
			// full contents, directory sync, file identity and completion record.
			return t.check()
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return b.probeTarget(*t)
}

func (b *BackupControl) publicationRefusalLocked(err error) error {
	now := b.now()
	reason := publicationCode(err)
	b.publicationFailure = &backupmgmt.Availability{Configured: true, Error: reason, CheckedAt: &now}
	return &backupmgmt.AdmissionError{Reason: reason}
}

// Call only for a fresh intent, after authority, replay and busy checks. Never
// use cached availability to admit or permanently lock out a repaired mount.
func (b *BackupControl) admitTargetLocked(name string, resume, captured bool) (backupTarget, error) {
	t := backupTarget{dir: filepath.Join(b.root, name)}
	a := b.inspectAvailabilityLocked()
	if a.Available {
		if err := b.prepareTarget(&t, resume, captured); err != nil {
			return backupTarget{}, b.publicationRefusalLocked(errors.Join(err, t.removeEmpty()))
		}
		if err := b.preflight(); err != nil {
			if cleanup := t.removeEmpty(); cleanup != nil {
				return backupTarget{}, b.publicationRefusalLocked(cleanup)
			}
			a.Available = false
			a.Error = availabilityCode(err)
		} else if t.info != nil && t.final == nil {
			// Reconciling an installed package never proves new renames work.
			b.publicationFailure = nil
		}
	}
	now := b.now()
	a.CheckedAt = &now
	b.lastAvailability = a
	if !a.Available {
		return backupTarget{}, &backupmgmt.AdmissionError{Reason: a.Error}
	}
	return t, nil
}

// Only operations' validated capture reset may change the pinned directory.
func (b *BackupControl) checkResetTarget(t *backupTarget) error {
	if err := b.checkDestination(); err != nil {
		return err
	}
	st, err := os.Lstat(t.dir)
	if err != nil {
		return err
	}
	if os.SameFile(t.info, st) {
		return t.check()
	}
	t.info, t.final = st, nil
	err = b.probeTarget(*t)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil {
		return b.publicationRefusalLocked(err)
	}
	b.publicationFailure = nil
	return nil
}

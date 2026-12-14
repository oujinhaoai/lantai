//go:build linux || darwin

package application

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/backupmgmt"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/operations"
)

func TestBackupPublicationAdmission(t *testing.T) {
	a := openTestApp(t)
	b := testBackupControl(t, a)
	stopBackupScheduler(b)
	calls := 0
	var fault error
	var probed string
	b.testPublicationFault = func(dir string) error {
		calls++
		probed = dir
		st, err := os.Lstat(dir)
		if err != nil || !privateBackupDirectory(st) || filepath.Dir(dir) != b.root ||
			!ids.ID(filepath.Base(dir)).Valid() || !a.Ready() || a.Instance.State() != operations.StateReady {
			t.Fatal("wrong directory or already in maintenance", err)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal("work began before publication check", entries, err)
		}
		return fault
	}
	for _, tc := range []struct {
		cause error
		code  string
	}{
		{operations.ErrRecoveryPublishUnsupported, "backup_publish_unsupported"},
		{operations.ErrRecoveryPublishUnsafe, "backup_publish_unsafe"},
		{operations.ErrRecoveryProbeCleanup, "backup_publish_cleanup_failed"},
		{syscall.EACCES, "backup_publish_permission_denied"},
		{syscall.EPERM, "backup_publish_permission_denied"},
		{syscall.ENOSPC, "backup_publish_insufficient_space"},
		{syscall.EDQUOT, "backup_publish_insufficient_space"},
		{syscall.EIO, "backup_publish_check_failed"},
		{syscall.EROFS, "backup_publish_check_failed"},
		{syscall.EINVAL, "backup_publish_check_failed"},
		{&operations.RecoveryPackageAccessError{Reason: "backup_package_owner"}, "backup_publish_permission_denied"},
		{&operations.RecoveryPackageAccessError{Reason: "backup_package_hardlinks"}, "backup_publish_unsafe"},
	} {
		fault = &os.PathError{Op: "synthetic", Path: b.root, Err: tc.cause}
		before := calls
		if j, err := b.Trigger(BackupRequest{}, "retry"); !errors.Is(err, backupmgmt.ErrUnavailable) || err.Error() != tc.code || j.ID != "" {
			t.Fatal("wrong refusal", j, err)
		}
		// A read-only refresh must neither write probes nor erase the last failure.
		st, err := os.Stat(b.root)
		if err != nil {
			t.Fatal(err)
		}
		for range 3 {
			view, err := b.Overview()
			if err != nil || view.Availability.Available || view.Availability.Error != tc.code ||
				view.Availability.CheckedAt == nil || view.Current != nil || !a.Ready() {
				t.Fatal("incorrect unavailable overview", view, err)
			}
		}
		if after, err := os.Stat(b.root); err != nil || !after.ModTime().Equal(st.ModTime()) || calls != before+1 {
			t.Fatal("read-only request probed storage", calls, err)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "http://lantai-backup/backup", strings.NewReader("{}"))
	req.Header.Set("X-Lantai-Instance", string(a.Instance.InstanceID()))
	w := httptest.NewRecorder()
	fault = operations.ErrRecoveryPublishUnsupported
	b.Handler().ServeHTTP(w, req)
	if w.Code != 503 || strings.TrimSpace(w.Body.String()) != `{"error":"backup_publish_unsupported"}` {
		t.Fatal("local control response", w.Code, w.Body)
	}
	if len(b.jobs) != 0 || len(b.receipts) != 0 || b.active != "" || !a.Ready() {
		t.Fatal("failed probe accepted work")
	}
	for _, dir := range []string{b.journalDir(), filepath.Join(a.Instance.Layout().Home, "backups", "records")} {
		if entries, err := os.ReadDir(dir); !errors.Is(err, os.ErrNotExist) && (err != nil || len(entries) != 0) {
			t.Fatal("created a job, pin or snapshot record", err, entries)
		}
	}
	if entries, err := os.ReadDir(b.root); err != nil || len(entries) != 1 || entries[0].Name() != BackupRootMarker {
		t.Fatal("refused job left a directory", entries, err)
	}

	fault = nil
	j, err := b.Trigger(BackupRequest{}, "retry")
	if err != nil || filepath.Join(b.root, string(j.ID)) != probed {
		t.Fatal("did not use the probed directory", j, err)
	}
	if got := waitBackup(t, b, string(j.ID)); got.State != "complete" {
		t.Fatal(got)
	}
	before := calls
	fault = syscall.EIO
	if replay, err := b.Trigger(BackupRequest{}, "retry"); err != nil || replay.ID != j.ID || calls != before {
		t.Fatal("replay repeated admission", replay, err)
	}
	if view, err := b.Overview(); err != nil || !view.Availability.Available || calls != before {
		t.Fatal("successful repair not reflected", view, err)
	}
}

func TestBackupPublicationCaptureReset(t *testing.T) {
	a, b, j, _, _ := failedCaptureForRecovery(t)
	b.run = a.Backup
	dir := filepath.Join(b.root, string(j.ID))
	old, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	b.testPublicationFault = func(path string) error {
		calls++
		if calls == 1 {
			return nil
		}
		st, e := os.Lstat(path)
		if e != nil || path != dir || os.SameFile(old, st) {
			t.Error("expected the validated successor directory", e)
		}
		return operations.ErrRecoveryPublishUnsupported
	}
	if _, err := b.Start(BackupRequest{Resume: j.ID}); err != nil {
		t.Fatal(err)
	}
	got := waitBackup(t, b, string(j.ID))
	if got.State != "failed" || got.BackupID != j.BackupID || got.Error != "backup_publish_unsupported" || calls != 2 {
		t.Fatal("reset was not gated", calls, got)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("wrote a manifest or snapshot before probing the successor", entries, err)
	}
	b.testPublicationFault = nil
	if _, err := b.Start(BackupRequest{Resume: j.ID}); err != nil {
		t.Fatal(err)
	}
	if got = waitBackup(t, b, string(j.ID)); got.State != "complete" || got.BackupID != j.BackupID {
		t.Fatal("lost the original reset journal", got)
	}
}

func TestBackupPublicationScheduleAdmission(t *testing.T) {
	a := openTestApp(t)
	b := testBackupControl(t, a)
	freezeBackupClock(b, time.Date(2026, 10, 1, 1, 59, 0, 0, time.UTC))
	s := backupmgmt.Schedule{Enabled: true, Timezone: "UTC", Time: "02:00"}
	calls := 0
	b.testPublicationFault = func(dir string) error {
		calls++
		if calls == 2 {
			return nil
		}
		if calls == 3 && !ids.ID(filepath.Base(dir)).Valid() {
			t.Fatal("due check did not use the real job directory")
		}
		return operations.ErrRecoveryPublishUnsupported
	}
	if _, err := saveBackupTestSchedule(t, b, s, "plan"); !errors.Is(err, backupmgmt.ErrUnavailable) || b.management.Schedule.Revision != 0 {
		t.Fatal("unsafe plan enabled", err)
	}
	plan, err := saveBackupTestSchedule(t, b, s, "plan")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = saveBackupTestSchedule(t, b, s, "plan"); err != nil || calls != 2 {
		t.Fatal("plan replay probed again", err)
	}
	for range 2 {
		b.runSchedule(*plan.NextRunAt, false)
	}
	view, _ := b.Overview()
	events := view.RecentScheduleEvents
	if len(events) != 1 || events[0].State != "unavailable" || events[0].Error != "backup_publish_unsupported" ||
		events[0].JobID != "" || calls != 3 || len(b.jobs) != 0 || !a.Ready() || !view.Schedule.NextRunAt.After(*plan.NextRunAt) {
		t.Fatal("failed slot changed business or silently started", view, calls)
	}
	plan.Enabled = false
	if _, err := saveBackupTestSchedule(t, b, plan, "disable"); err != nil || calls != 3 {
		t.Fatal("disabled plan required a writable destination", err)
	}
	if entries, err := os.ReadDir(b.root); err != nil || len(entries) != 1 || entries[0].Name() != BackupRootMarker {
		t.Fatal("probe or job directory left behind", entries, err)
	}
}

func TestBackupPublicationAdmissionPreservesReplacedDirectory(t *testing.T) {
	a := openTestApp(t)
	b := testBackupControl(t, a)
	var target string
	b.testPublicationFault = func(dir string) error {
		target = dir
		if err := os.Rename(dir, dir+".original"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return nil
	}
	if _, err := b.Start(BackupRequest{}); !errors.Is(err, backupmgmt.ErrUnavailable) || !a.Ready() {
		t.Fatal("accepted replaced directory", err)
	}
	for _, dir := range []string{target, target + ".original"} {
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal("removed or populated displaced directory", err)
		}
	}
}

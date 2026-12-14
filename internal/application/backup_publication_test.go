//go:build linux || darwin

package application

import (
	"bytes"
	"context"
	"encoding/base32"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/oujinhaoai/lantai/internal/backupmgmt"
	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/identity/httpauth"
	"github.com/oujinhaoai/lantai/internal/identity/totp"
	"github.com/oujinhaoai/lantai/internal/identity/totp/totptest"
	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/transport/httpapi"
)

// Exercise the public handlers in process, including both HumanGrants and
// the actual package response. A snapshot or a server-side copy cannot pass.
func TestBackupManagementHTTPDownloadColdRestore(t *testing.T) {
	ctx := t.Context()
	a, clk, secret := openBackupHTTPApp(t)
	b := testBackupControl(t, a)
	admin, err := a.Identity.Login(ctx, identity.LoginRequest{
		Name: "ada", Password: "correct horse battery staple", Channel: identity.ChannelBrowser,
		Code: totptest.Fresh(t, clk, secret),
	})
	if err != nil {
		t.Fatal(err)
	}
	const origin = "https://lantai.test"
	h, err := httpapi.New(httpapi.Deps{
		Identity: a.Identity, Human: a.Identity, Catalog: a.Catalog, Storage: a.Storage,
		Query: a.Query, Operations: a, Backups: a.BackupManagement(), BackupScope: a.BackupControlScope,
	}, httpapi.Config{InstanceID: a.Instance.InstanceID(), AllowedOrigins: []string{origin}})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, key string, body any, want int, out any) *httptest.ResponseRecorder {
		t.Helper()
		var input bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&input).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		r := httptest.NewRequestWithContext(ctx, method, origin+path, &input)
		r.AddCookie(&http.Cookie{Name: httpauth.CookieName, Value: admin.Token})
		r.Header.Set("Origin", origin)
		if method == "POST" {
			r.Header.Set(httpauth.CSRFHeader, admin.CSRFToken)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Idempotency-Key", key)
		} else if key != "" {
			r.Header.Set("X-Lantai-Backup-Download", key)
		}
		w := httptest.NewRecorder()
		h.API().ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, want)
		}
		if out != nil {
			if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
		return w
	}
	approve := func(action authz.Action, command any) ids.ID {
		t.Helper()
		var ch identity.Challenge
		request("POST", "/api/v1/identity/challenges", "challenge", map[string]any{"action": action, "command": command}, 201, &ch)
		if ch.Action != action || ch.Summary == "" || len(ch.Targets) == 0 {
			t.Fatal("missing approval target or summary")
		}
		var grant identity.Grant
		request("POST", "/api/v1/identity/challenges/"+string(ch.ChallengeID)+"/verify", "verify", map[string]string{"code": totptest.Fresh(t, clk, secret)}, 201, &grant)
		return grant.GrantID
	}

	project, err := a.Catalog.CreateProject(ctx, catalog.ProjectRequest{Who: admin.Context, IdempotencyKey: "project", Key: "cold-restore"})
	if err != nil {
		t.Fatal(err)
	}
	role := identity.SetProjectRole{ProjectID: project.ProjectID, PrincipalID: admin.Context.PrincipalID, Role: identity.RoleContributor, Grant: true}
	request("POST", "/api/v1/identity/commands", "role", map[string]any{
		"action": identity.ActGrantProjectRole, "command": role, "grant_id": approve(identity.ActGrantProjectRole, role),
	}, 200, nil)
	content := bytes.Repeat([]byte("synthetic cold recovery\n"), 1024)
	file := manifest.InputFile{Path: "source.txt", Role: "primary", SHA256: backupDigest(content), Size: int64(len(content))}
	upload, err := a.Storage.CreateUpload(ctx, storage.CreateUploadRequest{
		Who: admin.Context, IdempotencyKey: "upload", ProjectID: project.ProjectID,
		Files: []storage.FileSpec{{SHA256: file.SHA256, Size: file.Size}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.Storage.PutPart(ctx, storage.PartRequest{
		Who: admin.Context, UploadID: upload.UploadID, SHA256: file.SHA256,
		PartNumber: 1, PartSHA256: file.SHA256, Size: file.Size, Body: bytes.NewReader(content),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Storage.CompleteFile(ctx, admin.Context, upload.UploadID, file.SHA256); err != nil {
		t.Fatal(err)
	}
	version, err := a.Catalog.CommitVersion(ctx, catalog.VersionRequest{
		Who: admin.Context, IdempotencyKey: "commit", UploadID: upload.UploadID, Slug: "synthetic/source",
		Content: catalog.ContentInput{AssetType: manifest.TypeDoc, Files: []manifest.InputFile{file},
			Rights:   &manifest.Rights{Usage: "production", License: "LicenseRef-Owned", Sensitivity: "normal"},
			Metadata: map[string]any{"source_label": "cold recovery fixture"}},
	})
	if err != nil || version.DescriptionPending {
		t.Fatal("synthetic asset commit", err)
	}

	const root = "/api/v1/admin/backups"
	var accepted BackupJob
	start := approve(identity.ActBackupStart, identity.ApproveBackup{Kind: "start"})
	// Reject before accepting a job. A read-only refresh must retain the
	// diagnostic, and the same authorized operation can retry after repair.
	b.testPublicationFault = func(dir string) error {
		return &os.PathError{Op: "probe", Path: dir, Err: operations.ErrRecoveryPublishUnsupported}
	}
	var refused errcode.Envelope
	reply := request("POST", root, "start", map[string]any{"grant_id": start}, 503, &refused)
	if refused.Error.Code != errcode.StorageUnavailable || len(refused.Error.Details) != 1 ||
		refused.Error.Details[0].Reason != "backup_publish_unsupported" || strings.Contains(reply.Body.String(), b.root) {
		t.Fatal("missing redacted publication refusal")
	}
	var overview backupmgmt.Overview
	request("GET", root, "", nil, 200, &overview)
	if overview.Availability.Available || overview.Availability.Error != "backup_publish_unsupported" ||
		overview.Current != nil || overview.LastSuccess != nil || !a.Ready() {
		t.Fatal("failed admission changed business or lost the diagnostic", overview)
	}
	b.testPublicationFault = nil
	request("POST", root, "start", map[string]any{"grant_id": start}, 202, &accepted)
	if !accepted.ID.Valid() || accepted.State != "draining" || accepted.Package != nil {
		t.Fatal("unexpected admission receipt", accepted)
	}
	waitBackup(t, b, string(accepted.ID))
	path := root + "/" + string(accepted.ID)
	var job BackupJob
	request("GET", path, "", nil, 200, &job)
	p := job.Package
	if job.State != "complete" || job.ID != accepted.ID || p == nil || !p.Sensitive || p.Format != operations.RecoveryPackageContract {
		t.Fatal("missing completion receipt", job)
	}
	request("GET", path+"/package", "", nil, 403, nil)
	export := approve(identity.ActBackupExport, identity.ApproveBackup{Kind: "download", JobID: job.ID, PackageSHA256: p.SHA256})
	body := map[string]any{"grant_id": export, "package_sha256": p.SHA256}
	var permit struct {
		Token   string             `json:"download_token"`
		URL     string             `json:"url"`
		Package backupmgmt.Package `json:"package"`
	}
	request("POST", path+"/download-request", "export", body, 200, &permit)
	if permit.Token == "" || permit.URL != path+"/package" || permit.Package != *p {
		t.Fatal("download permit does not match completion")
	}
	response := request("GET", permit.URL, permit.Token, nil, 200, nil)
	raw := response.Body.Bytes()
	if int64(len(raw)) != p.Size || backupDigest(raw) != p.SHA256 || response.Header().Get("X-Lantai-Content-SHA256") != p.SHA256 {
		t.Fatal("HTTP download differs from completion")
	}
	saved := filepath.Join(t.TempDir(), "downloaded.lantai")
	if err := os.WriteFile(saved, raw, 0600); err != nil {
		t.Fatal(err)
	}

	// A historical receipt and even an existing permit cannot authorize
	// a missing file. Preserve it under a different name for comparison.
	final := operations.RecoveryPackagePath(filepath.Join(b.root, string(job.ID)))
	if err := os.Rename(final, final+".detached"); err != nil {
		t.Fatal(err)
	}
	for _, denied := range []*httptest.ResponseRecorder{
		request("GET", permit.URL, permit.Token, nil, 503, nil),
		request("POST", path+"/download-request", "export", body, 503, nil),
	} {
		var failure errcode.Envelope
		if err := json.Unmarshal(denied.Body.Bytes(), &failure); err != nil || failure.Error.Code != errcode.StorageUnavailable ||
			len(failure.Error.Details) != 1 || failure.Error.Details[0].Reason != "backup_package_unavailable" ||
			strings.Contains(denied.Body.String(), b.root) || strings.Contains(denied.Body.String(), "download_token") ||
			denied.Header().Get("Set-Cookie") != "" || denied.Header().Get("Content-Disposition") != "" {
			t.Fatal("missing artifact did not fail closed with a redacted reason")
		}
	}
	original, err := os.ReadFile(final + ".detached")
	if err != nil || !bytes.Equal(original, raw) || backupDigest(original) != p.SHA256 {
		t.Fatal("original artifact changed", err)
	}
	home := a.Instance.Layout().Home
	if !strings.HasPrefix(a.Instance.Config().SecretsDir, home+string(os.PathSeparator)) {
		t.Fatal("fixture must detach its secrets with its home")
	}
	if err := a.Close(ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{home, b.root} {
		if err := os.Rename(dir, filepath.Join(t.TempDir(), "offline")); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatal("original root still reachable", err)
		}
	}
	info, err := operations.VerifyRecoveryPackage(ctx, saved)
	if err != nil || info.SHA256 != p.SHA256 || info.Manifest.PackageID != p.ID || info.Manifest.BackupID != job.BackupID {
		t.Fatal("independent package verification", err)
	}
	target, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	marker, err := RestorePackage(ctx, saved, operations.RestoreOptions{Home: target}, identity.Config{Password: testPassword})
	if err != nil || marker.Restore == nil || marker.Restore.Stage != "reconciliation_required" ||
		marker.Restore.ManifestDigest != info.Manifest.ManifestDigest || marker.Restore.BackupID != job.BackupID ||
		marker.InstanceID != info.Manifest.InstanceID || marker.RecoveryEpoch != info.Manifest.RecoveryEpoch+1 {
		t.Fatal("wrong cold restore point or missing gate", err)
	}
	opts := Options{Instance: operations.Options{Home: target, Clock: clk}, Identity: identity.Config{Password: testPassword}}
	offline, err := OpenOffline(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer offline.Close(context.Background())
	if offline.Ready() {
		t.Fatal("business admission opened without reconciliation")
	}
	if err := offline.Maintenance(ctx, func(c context.Context) error {
		reset, err := offline.Identity.BeginOfflineReset(c, "ada", "synthetic isolated recovery password")
		if err != nil {
			return err
		}
		seed, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(reset.Enrollment.Secret)
		if err != nil {
			return err
		}
		_, err = reset.Confirm(c, totp.Code(seed, totp.Counter(clk.Now())), "synthetic managed package recovery drill")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err = offline.Close(ctx); err != nil {
		t.Fatal(err)
	}
	restored, err := OpenRecoveryDrill(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close(context.Background())
	if !restored.Ready() || restored.Instance.Marker().Restore == nil || restored.BackupManagement() != nil {
		t.Fatal("isolated drill is not ready or lost its recovery restrictions")
	}
	v, err := restored.Ledger.Version(ctx, version.AssetID, version.VersionID)
	if err != nil || v.ProjectID != project.ProjectID || v.ManifestDigest != version.ManifestDigest {
		t.Fatal("restored version differs", err)
	}
	data, err := restored.Storage.ReadManifest(ctx, v)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := manifest.Parse(data)
	extra, _ := doc.Content.Metadata["extra"].(map[string]any)
	if err != nil || doc.ManifestDigest != version.ManifestDigest || doc.AssetID != v.AssetID || doc.VersionID != v.VersionID ||
		extra["source_label"] != "cold recovery fixture" || len(doc.Content.Files) != 1 || doc.Content.Files[0].SHA256 != file.SHA256 {
		t.Fatal("restored manifest or metadata differs", err)
	}
	files, err := restored.Storage.ReadVersionFiles(ctx, v, file.Size)
	if err != nil || !bytes.Equal(files[file.Path], content) || backupDigest(files[file.Path]) != file.SHA256 {
		t.Fatal("restored asset bytes differ", err)
	}
	if after, err := os.ReadFile(saved); err != nil || !bytes.Equal(after, raw) {
		t.Fatal("cold restore modified the downloaded package", err)
	}
	t.Logf("verified HTTP package %d bytes sha256=%s, detached both roots, restored asset %d bytes sha256=%s manifest=%s", p.Size, p.SHA256, file.Size, file.SHA256, v.ManifestDigest)
}

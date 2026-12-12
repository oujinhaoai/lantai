// The offline rehearsal compiles just this additional test against the archived
// baseline too. It never changes the migrations or query code of either binary.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/application"
	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/clock"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/identity/totp/totptest"
	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/query"
	"github.com/oujinhaoai/lantai/internal/storage"
)

const indexTerm = "青瓷飞鸟"

type indexReceipt struct {
	Asset   catalog.VersionResult `json:"asset"`
	Admin   ids.ID                `json:"administrator"`
	Session ids.ID                `json:"session_id"` // Identifier only. Never persist a bearer token or factor.
}

func indexOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func indexEnroll(t *testing.T, home string, reset bool) (string, []byte) {
	t.Helper()
	pw := "Synthetic-" + string(ids.New())
	args := []string{"init", "-home", home, "-admin", "reader"}
	input := []string{pw, pw}
	if reset {
		args[0] = "recover-admin"
		input = append([]string{"RESET reader"}, input...)
	}
	code, out, _ := interact(t, args, input, true)
	m := secretLine.FindStringSubmatch(out)
	if code != exitOK || m == nil {
		t.Fatal("synthetic enrollment failed; private transcript excluded")
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(m[1])
	indexOK(t, err)
	return pw, secret
}

func indexApp(t *testing.T, home string, clk clock.Clock) *application.App {
	t.Helper()
	start := time.Now()
	a, err := application.Open(t.Context(), application.Options{Instance: operations.Options{Home: home, Clock: clk}})
	indexOK(t, err)
	t.Cleanup(func() { indexOK(t, a.Close(context.Background())) })
	if !a.Ready() {
		t.Fatal("application did not reach readiness")
	}
	fmt.Printf("app_ready_ms=%d\n", time.Since(start).Milliseconds())
	return a
}

func indexLogin(t *testing.T, a *application.App, clk *clock.Fake, pw string, secret []byte) authz.Context {
	t.Helper()
	s, err := a.Identity.Login(t.Context(), identity.LoginRequest{Name: "reader", Password: pw,
		Code: totptest.Fresh(t, clk, secret), Channel: identity.ChannelCLI, Source: "192.0.2.10"})
	indexOK(t, err)
	return s.Context
}

func seedIndex(t *testing.T, home string, clk *clock.Fake) indexReceipt {
	ctx := t.Context()
	indexOK(t, os.Mkdir(home, 0700))
	// Never inherit deployment listeners. Use ephemeral loopback addresses only.
	indexOK(t, os.WriteFile(filepath.Join(home, "config.yaml"), []byte(`contract: lantai.config/v1
storage:
  min_free_bytes: 1048576
listen:
  api: "127.0.0.1:0"
  transfer: "127.0.0.1:0"
  operations: "127.0.0.1:0"
`), 0600))
	pw, secret := indexEnroll(t, home, false)
	a := indexApp(t, home, clk)
	who := indexLogin(t, a, clk, pw, secret)
	project, err := a.Catalog.CreateProject(ctx, catalog.ProjectRequest{Who: who, Key: "index-test", Name: "合成索引", IdempotencyKey: "project"})
	indexOK(t, err)
	_, revision, err := a.Identity.Members(ctx, who, project.ProjectID)
	indexOK(t, err)
	role := &identity.SetProjectRole{ProjectID: project.ProjectID, ExpectedRevision: revision, PrincipalID: who.PrincipalID, Role: identity.RoleOwner, Grant: true}
	ch, err := a.Identity.CreateChallenge(ctx, who, role)
	indexOK(t, err)
	grant, err := a.Identity.VerifyChallenge(ctx, who, ch.ChallengeID, totptest.Fresh(t, clk, secret), "192.0.2.10")
	indexOK(t, err)
	_, err = a.Identity.Execute(ctx, who, grant.GrantID, "grant-owner", role)
	indexOK(t, err)

	var last catalog.VersionResult
	for i := 1; i <= 513; i++ {
		clk.Advance(time.Millisecond) // ULID order is part of this test.
		slug := fmt.Sprintf("synthetic-%04d", i)
		data := []byte(slug)
		sha, size := fmt.Sprintf("%x", sha256.Sum256(data)), int64(len(data))
		u, err := a.Storage.CreateUpload(ctx, storage.CreateUploadRequest{Who: who, ProjectID: project.ProjectID,
			IdempotencyKey: "upload-" + slug, Files: []storage.FileSpec{{SHA256: sha, Size: size}}})
		indexOK(t, err)
		_, err = a.Storage.PutPart(ctx, storage.PartRequest{Who: who, UploadID: u.UploadID, SHA256: sha,
			PartNumber: 1, PartSHA256: sha, Size: size, Body: bytes.NewReader(data)})
		indexOK(t, err)
		_, err = a.Storage.CompleteFile(ctx, who, u.UploadID, sha)
		indexOK(t, err)
		req := catalog.VersionRequest{Who: who, UploadID: u.UploadID, Slug: slug, IdempotencyKey: "commit-" + slug,
			Content: catalog.ContentInput{AssetType: manifest.TypeDoc, Rights: &manifest.Rights{Usage: "production", License: "CC0-1.0", Sensitivity: "normal"},
				Files: []manifest.InputFile{{Path: "sample.txt", Role: "primary", SHA256: sha, Size: size}}}}
		last, err = a.Catalog.CommitVersion(ctx, req)
		indexOK(t, err)
	}
	// One real pre-upgrade write will be replayed under the same key after migration.
	title := indexTerm
	_, err = a.Catalog.PatchAsset(ctx, who, "index-title", last.AssetID, 1, catalog.AssetPatch{Title: &title})
	indexOK(t, err)
	indexOK(t, a.Close(ctx))
	return indexReceipt{last, who.PrincipalID, who.SessionID}
}

func TestIndexUpgradeFixture(t *testing.T) {
	phase := os.Getenv("LANTAI_TEST_INDEX_PHASE")
	if phase == "" {
		t.Skip("run python3 scripts/test-index-upgrade.py for the two-build rehearsal")
	}
	ctx := t.Context()
	home, err := filepath.Abs("home")
	indexOK(t, err)
	clk := clock.NewFake(time.Now())
	var r indexReceipt
	if phase == "seed" {
		r = seedIndex(t, home, clk)
		raw, err := json.Marshal(r)
		indexOK(t, err)
		indexOK(t, os.WriteFile("receipt.json", raw, 0600))
	} else {
		raw, err := os.ReadFile("receipt.json")
		indexOK(t, err)
		indexOK(t, json.Unmarshal(raw, &r))
	}
	var a *application.App
	var who authz.Context
	switch phase {
	case "seed", "upgraded":
		var startupClock clock.Clock = clk
		if phase == "upgraded" {
			startupClock = clock.System{}
		}
		a = indexApp(t, home, startupClock)
		who, err = a.Identity.VerifySession(ctx, r.Session)
		indexOK(t, err)
	case "restored":
		args := []string{"restore-complete", "-home", home, "-review", "review.json", "-evidence", "review.txt"}
		if code, _, _ := runCLI(t, args...); code == exitOK {
			t.Fatal("restore completed without new factors")
		}
		pw, secret := indexEnroll(t, home, true)
		if code, _, stderr := runCLI(t, args...); code != exitOK {
			t.Fatalf("complete independent restore: %s", stderr)
		}
		a = indexApp(t, home, clk)
		if _, err := a.Identity.VerifySession(ctx, r.Session); err == nil {
			t.Fatal("old session survived recovery")
		}
		who = indexLogin(t, a, clk, pw, secret)
	default:
		t.Fatal("unknown fixture phase")
	}
	if who.PrincipalID != r.Admin || !a.Ready() {
		t.Fatal("administrator or readiness mismatch")
	}
	v := r.Asset
	version, err := a.Catalog.GetVersion(ctx, who, v.AssetID, v.VersionID)
	indexOK(t, err)
	data, err := os.ReadFile(a.Storage.Layout().BlobPath(version.Manifest.Content.Files[0].SHA256))
	indexOK(t, err)
	asset, err := a.Catalog.GetAsset(ctx, who, v.AssetID)
	indexOK(t, err)
	if string(data) != "synthetic-0513" || version.Version.ManifestDigest != v.ManifestDigest ||
		asset.Description.Revision != 2 || asset.Description.Title != indexTerm {
		t.Fatal("fixed version, bytes or description changed")
	}
	req := query.CandidateRequest{Who: who, Mode: "terms", Filter: query.Filter{ProjectID: v.ProjectID, Text: indexTerm}}
	page, err := a.Query.Candidates(ctx, req)
	indexOK(t, err)
	if phase != "upgraded" {
		if page.Complete || !page.Truncated || len(page.Items) != 0 {
			t.Fatal("baseline did not exhibit the old 512-identity cutoff")
		}
		return
	}
	if !page.Complete || page.Truncated || len(page.Items) != 1 || page.Items[0].AssetID != v.AssetID ||
		page.Items[0].VersionID != v.VersionID || page.Items[0].Title != indexTerm {
		t.Fatal("upgraded candidate mismatch")
	}
	patch := func(title string) (catalog.AssetDescription, error) {
		return a.Catalog.PatchAsset(ctx, who, "index-title", v.AssetID, 1, catalog.AssetPatch{Title: &title})
	}
	replayed, err := patch(indexTerm)
	indexOK(t, err)
	if replayed.Revision != 2 || replayed.Title != indexTerm {
		t.Fatal("pre-upgrade write did not replay the original revision")
	}
	if _, err := patch("不同请求"); errcode.CodeOf(err) != errcode.IdempotencyConflict {
		t.Fatalf("changed intent must conflict: %v", err)
	}
	fmt.Printf("candidate_generation=%d\n", page.State.Generation)
}

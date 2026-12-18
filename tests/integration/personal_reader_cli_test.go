package integration

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/oujinhaoai/lantai/internal/apiv1"
	"github.com/oujinhaoai/lantai/internal/cli"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
)

func TestPersonalReaderSelfViaCLI(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "empty"
		if existing {
			name = "preserve_existing"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, storage.Config{MinFreeBytes: 1 << 20}, transfer.Limits{})
			project := e.project.ProjectID
			actor := e.admin.Context.PrincipalID
			e.setRole(actor, identity.RoleOwner, true)
			other, otherSession := e.agent("existing@reader", identity.RoleContributor)
			readers := []ids.ID{}
			if existing {
				readers = append(readers, other.ID)
				raw, _ := json.Marshal(readers)
				e.sudo(&identity.SetPolicy{ProjectID: project, Key: "personal.readers", Value: raw})
			}
			r := *rightsOwned()
			r.Sensitivity = "personal"
			r.Usage = "restricted"
			r.RedistributeRaw = false
			blob := []byte("synthetic restricted material")
			version := e.ingest(e.login().Context, "private-fixture", blob, r)
			a := reopenApplication(t, e)
			s := remoteServers(t, a, true)
			if err := a.Sync(t.Context()); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			session := filepath.Join(dir, "session.json")
			input := filepath.Join(dir, "request.json")
			credentials := filepath.Join(dir, "credentials.json")
			call := func(wantErr string, args ...string) []byte {
				t.Helper()
				var out, stderr bytes.Buffer
				args = append(args, "--server", "http://"+s.Addresses.API, "--allow-http", "--session-file", session)
				code := cli.Run(t.Context(), args, &out, &stderr)
				if wantErr == "" && code != 0 || wantErr != "" && (code == 0 || !strings.Contains(stderr.String(), wantErr)) {
					t.Fatalf("%s: wanted %q, got %d %s", args[0], wantErr, code, stderr.String())
				}
				return out.Bytes()
			}
			login := func(scopes ...string) {
				writeJSON(t, credentials, map[string]string{"name": "ada", "password": adminPassword, "code": e.fresh()})
				writeJSON(t, input, map[string]any{"projects": []ids.ID{project}, "scopes": scopes})
				call("", "login", "--credentials-file", credentials, "--input", input)
			}
			change := func(op string) map[string]any {
				t.Helper()
				var page struct {
					Revision int64 `json:"revision"`
				}
				if err := json.Unmarshal(call("", "identity", "members", "--project", string(project)), &page); err != nil {
					t.Fatal(err)
				}
				return map[string]any{"project_id": project, "key": "personal.readers", "expected_project_revision": page.Revision, "change": op}
			}
			request := func(c map[string]any, grant ids.ID) {
				body := map[string]any{"action": "identity.set_project_policy", "command": c}
				if grant != "" {
					body["grant_id"] = grant
				}
				writeJSON(t, input, body)
			}
			approve := func(c map[string]any) ids.ID {
				t.Helper()
				request(c, "")
				var ch identity.Challenge
				if err := json.Unmarshal(call("", "identity", "challenge", "--input", input), &ch); err != nil {
					t.Fatal(err)
				}
				if ch.ProjectID != project || len(ch.Targets) != 2 || !strings.Contains(ch.Summary, string(actor)) ||
					!strings.Contains(ch.Summary, "ALL current and future") || !strings.Contains(ch.Summary, c["change"].(string)) ||
					strings.Contains(ch.Summary, string(other.ID)) {
					t.Fatalf("unexpected summary %s", ch.Summary)
				}
				writeJSON(t, credentials, map[string]string{"code": e.fresh()})
				var grant identity.Grant
				if err := json.Unmarshal(call("", "identity", "verify", "--id", string(ch.ChallengeID), "--credentials-file", credentials), &grant); err != nil {
					t.Fatal(err)
				}
				return grant.GrantID
			}
			execute := func(c map[string]any, g ids.ID, key, fail string) []byte {
				t.Helper()
				request(c, g)
				out := call(fail, "identity", "execute", "--input", input, "--idempotency-key", key)
				if bytes.Contains(out, []byte(other.ID)) {
					t.Fatal("leaked another reader in receipt")
				}
				return out
			}
			assertList := func(expected []ids.ID) {
				t.Helper()
				pol, err := e.id.ResolvePolicies(t.Context(), project)
				if err != nil {
					t.Fatal(err)
				}
				var got []ids.ID
				if json.Unmarshal(pol["personal.readers"].Value, &got) != nil || got == nil || !slices.Equal(got, expected) {
					t.Fatalf("got %v want %v", got, expected)
				}
			}
			visible := func(want bool) {
				t.Helper()
				var info apiv1.ProjectView
				detail := call("", "project", "show", "--name", e.project.Key)
				if json.Unmarshal(detail, &info) != nil || info.PersonalRead == nil || info.PersonalRead.Allowed != want || info.PersonalRead.Guidance == "" {
					t.Fatalf("unexpected personal read permission, want %t", want)
				}
				if bytes.Contains(detail, []byte(other.ID)) || bytes.Contains(detail, []byte(version.AssetID)) || bytes.Contains(detail, []byte(version.Slug)) {
					t.Fatal("project detail disclosed a reader or asset")
				}
				match := bytes.Contains(call("", "search", "--project", string(project)), []byte(version.AssetID))
				if match != want {
					t.Fatalf("search visibility %v want %v", match, want)
				}
				reason := "NOT_FOUND"
				if want {
					reason = ""
				}
				call(reason, "show", "--asset", string(version.AssetID), "--version", string(version.VersionID), "--view", "full")
				dest := t.TempDir()
				call(reason, "pull", "--asset", string(version.AssetID), "--version", string(version.VersionID), "--directory", dest, "--purpose", "archive_review")
				if want {
					data, err := os.ReadFile(filepath.Join(dest, "content.txt"))
					if err != nil || shaOf(data) != shaOf(blob) {
						t.Fatal("exact pull differs", err)
					}
				}
			}
			login("read", "self")
			request(change("add_self"), "")
			call("FORBIDDEN", "identity", "challenge", "--input", input)
			call("", "session", "end")
			login("read", "admin", "self")
			visible(false)
			for k, v := range map[string]any{
				"principal_id": other.ID, "actor": actor, "value": []ids.ID{actor},
				"key": "review.require_human", "expected_project_revision": 0, "change": "replace",
			} {
				c := change("add_self")
				c[k] = v
				request(c, "")
				call("SCHEMA_INVALID", "identity", "challenge", "--input", input)
			}
			add := change("add_self")
			execute(add, "", "missing-proof", "SCHEMA_INVALID")
			grant := approve(add)
			execute(change("remove_self"), grant, "changed-intent", "HUMAN_GRANT_MISMATCH")
			assertList(readers)
			e.setRole(other.ID, identity.RoleViewer, true)
			execute(add, grant, "stale-project", "PRECONDITION_FAILED")
			assertList(readers)
			add = change("add_self")
			grant = approve(add)
			execute(add, grant, "approve-self", "")
			if !bytes.Contains(execute(add, grant, "approve-self", ""), []byte(`"replayed":true`)) {
				t.Fatal("missing replay")
			}
			assertList(append(slices.Clone(readers), actor))
			visible(true)
			call("USE_RESTRICTED", "pull", "--ref", version.URI, "--directory", t.TempDir(), "--purpose", "production")
			var saved struct{ Token string }
			if err := client.LoadState(session, &saved); err != nil {
				t.Fatal(err)
			}
			var link client.DownloadLink
			raw := call("", "download-link", "--asset", string(version.AssetID), "--version", string(version.VersionID), "--path", "content.txt", "--purpose", "archive_review")
			if err := json.Unmarshal(raw, &link); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(downloadLinkBytes(t, link, saved.Token, "", 200), blob) {
				t.Fatal("signed download differs from the original")
			}
			request(change("add_self"), "")
			call("PRECONDITION_FAILED", "identity", "challenge", "--input", input)
			remove := change("remove_self")
			execute(remove, approve(remove), "revoke-self", "")
			assertList(readers)
			visible(false)
			if !e.clk.Now().Before(link.ExpiresAt) {
				t.Fatal("old link must still be unexpired when checking revocation")
			}
			for _, byteRange := range []string{"", "bytes=0-3"} {
				body := downloadLinkBytes(t, link, saved.Token, byteRange, 403)
				if !bytes.Contains(body, []byte(errcode.UseRestricted)) || bytes.Contains(body, blob[:4]) {
					t.Fatal("expected a policy denial without file bytes")
				}
			}
			if existing {
				checkDecision(t, e, otherSession.Context, version.Ref, authz.PurposeArchiveReview, "")
				checkDecision(t, e, otherSession.Context, version.Ref, authz.PurposeProduction, errcode.UseRestricted)
			}
		})
	}
}

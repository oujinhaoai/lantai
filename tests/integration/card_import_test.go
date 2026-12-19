//go:build lantai_test_hooks && (darwin || linux)

package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/oujinhaoai/lantai/internal/cli"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/mcpserver"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
	"github.com/oujinhaoai/lantai/internal/transport/httpapi"
)

type cardGateway struct {
	handler            http.Handler
	mu                 sync.Mutex
	creates, commits   []string
	mutations, lookups int
	interruptedCommit  string
	onVerified         func() error
	onManifest         func() error
}

func (g *cardGateway) RoundTrip(req *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if req.Body != nil {
		defer req.Body.Close()
	}
	p := req.URL.Path
	if strings.HasSuffix(p, "/commit") && len(g.commits) == 3 && g.interruptedCommit == "" {
		g.interruptedCommit = req.Header.Get("Idempotency-Key")
		return nil, errors.New("synthetic interruption before sending commit")
	}
	w := httptest.NewRecorder()
	g.handler.ServeHTTP(w, req)
	if req.Method != "GET" {
		g.mutations++
	}
	if strings.HasPrefix(p, "/api/v1/operations/") {
		g.lookups++
	}
	if w.Code >= 200 && w.Code < 300 {
		key := req.Header.Get("Idempotency-Key")
		switch {
		case req.Method == "GET" && strings.Contains(p, "/versions/") && g.onManifest != nil:
			if err := g.onManifest(); err != nil {
				return nil, err
			}
			g.onManifest = nil
		case strings.HasSuffix(p, "/complete") && g.onVerified != nil:
			if err := g.onVerified(); err != nil {
				return nil, err
			}
			g.onVerified = nil
		case p == "/api/v1/uploads" && req.Method == "POST":
			g.creates = append(g.creates, key)
			if len(g.creates) == 2 {
				return nil, errors.New("synthetic lost create response")
			}
		case strings.HasSuffix(p, "/commit"):
			g.commits = append(g.commits, key)
			if len(g.commits) == 2 {
				return nil, errors.New("synthetic lost committed response")
			}
		}
	}
	return w.Result(), nil
}

// Recreate both clients between attempts. Only TCP is replaced. The original
// identity guard, five databases, storage, operations and mcp tools are real.
func TestCardImportAgentResume(t *testing.T) {
	e := newCoreEnv(t, storage.Config{})
	_, session := e.agent("card@synthetic", identity.RoleOwner)
	_, other := e.agent("other@synthetic", identity.RoleOwner)
	app := reopenApplication(t, e)
	h, err := httpapi.New(httpapi.Deps{Identity: app.Identity, Catalog: app.Catalog, Storage: app.Storage, Query: app.Query, Operations: app}, httpapi.Config{InstanceID: app.Instance.InstanceID()})
	if err != nil {
		t.Fatal(err)
	}
	g := &cardGateway{handler: h.Merged(h.Transfer(app.Storage, transfer.New(transfer.Limits{})))}
	root := assetRealTempDir(t)
	local := func(name string) string { return filepath.Join(root, name) }
	fixture := map[string]string{
		"DCIM/100CAM/A.NEF": "synthetic raw", "DCIM/100CAM/A.JPG": "same jpeg",
		"DCIM/100CAM/A.WAV": "synthetic memo", "DCIM/101CAM/A.JPG": "same jpeg",
		"DCIM/101CAM/A.WAV": "second memo", "DCIM/101CAM/B.DNG": "unpaired",
	}
	for name, content := range fixture {
		p := local("card/" + name)
		if err = os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(t, local("selection.json"), client.ImportInput{Schema: client.ImportInputSchema, Card: &client.CardSelection{ProjectID: e.project.ProjectID, BatchID: "card01", Rights: *rightsOwned()}})
	t.Setenv("LANTAI_SESSION_TOKEN", session.Token)
	t.Setenv("LANTAI_CA_FILE", "")
	t.Setenv("LANTAI_SESSION", "")
	invoke := func(fail bool, args ...string) []byte {
		t.Helper()
		var out, diagnostic bytes.Buffer
		code := cli.Run(t.Context(), append([]string{"asset", "import"}, args...), &out, &diagnostic)
		if (code != 0) != fail || strings.Contains(out.String()+diagnostic.String(), session.Token) {
			t.Fatalf("CLI %s: exit %d, %s", args[0], code, diagnostic.String())
		}
		return out.Bytes()
	}
	preArgs := []string{"preflight", "--input", local("selection.json"), "--directory", local("card")}
	invoke(true, append(preArgs, "--output", local("card/unsafe.json"))...)
	checklist := invoke(false, append(preArgs, "--output", local("inventory.json"))...)
	var preview client.CardPreflight
	if json.Unmarshal(checklist, &preview) != nil || preview.Blocked || len(preview.Entries) != len(fixture) {
		t.Fatal("wrong preflight")
	}
	invoke(true, "plan", "--input", local("inventory.json"), "--directory", local("card"), "--output", local("rejected.json"))
	planArgs := []string{"plan", "--input", local("selection.json"), "--directory", local("card"), "--output", local("plan.json")}
	original := invoke(false, planArgs...)
	if !bytes.Equal(original, invoke(false, planArgs...)) {
		t.Fatal("unstable offline plan")
	}
	var plan client.ImportPlan
	if json.Unmarshal(original, &plan) != nil || plan.SelectedFiles != len(fixture) {
		t.Fatal("missing occurrences")
	}
	a := plan.Input.Assets
	for i, row := range preview.Entries {
		if row.PairID != a[i].Source.PairID || row.Path != a[i].Source.Path {
			t.Fatal("different grouping in plan")
		}
	}
	if !bytes.Equal(checklist, invoke(false, preArgs...)) || !bytes.Equal(original, invoke(false, planArgs...)) {
		t.Fatal("preflight affected replay")
	}
	if a[0].Source.PairID == "" || a[0].Source.PairID != a[1].Source.PairID || a[0].Source.PairID != a[2].Source.PairID ||
		a[3].Source.PairID == a[0].Source.PairID || a[3].Source.PairID == "" || a[3].Source.PairID != a[4].Source.PairID ||
		a[5].Source.PairID != "" || a[0].Source.SHA256 != a[3].Source.SHA256 || a[0].Key == a[3].Key {
		t.Fatal("card pair or occurrence identity differs")
	}
	apply := []string{"apply", "--server", "https://synthetic.invalid", "--input", local("plan.json"), "--directory", local("card"), "--state", local("state"), "--output", local("cli.json")}
	invoke(true, apply...)
	invoke(true, append(apply, "--approved-digest", strings.Repeat("0", 64))...)
	if _, err := os.Stat(local("state")); !os.IsNotExist(err) {
		t.Fatal("unapproved apply created state")
	}

	call := func(token, name string, args map[string]any, wantErr bool) map[string]any {
		t.Helper()
		c, err := client.NewInProcessTestClient(token, g)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		server, err := mcpserver.New(t.Context(), mcpserver.Config{Client: c, Workspace: root})
		if err != nil {
			t.Fatal(err)
		}
		ct, st := mcp.NewInMemoryTransports()
		ss, err := server.Connect(t.Context(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer ss.Close()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "card", Version: "1"}, nil).Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		out, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		data := mustJSON(out.StructuredContent)
		if bytes.Contains(data, []byte(token)) || bytes.Contains(data, []byte(root)) {
			t.Fatal("private data in tool output")
		}
		if out.IsError != wantErr {
			t.Fatalf("%s: unexpected response %s", name, data)
		}
		return consistencyJSON(t, data)
	}
	summary := call(session.Token, "import_plan", map[string]any{"input_file": "selection.json", "directory": "card", "output_file": "tool-plan.json"}, false)
	if summary["plan_digest"] != plan.Digest {
		t.Fatal("MCP and CLI digests differ")
	}
	page := call(session.Token, "batch_report_page", map[string]any{"file": "plan.json"}, false)
	if !bytes.Contains(mustJSON(page), []byte(a[0].Source.PairID)) || g.mutations != 0 {
		t.Fatal("missing local pairing or preflight wrote")
	}
	args := map[string]any{"directory": "card", "input_file": "plan.json", "state_directory": "state", "output_file": "first.json"}
	call(session.Token, "import_apply", args, true)
	if g.mutations != 0 {
		t.Fatal("missing digest authorized a write")
	}
	args["approved_digest"] = plan.Digest
	call(session.Token, "import_apply", args, true)
	load := func(name string) client.ImportReport {
		t.Helper()
		var report client.ImportReport
		if err := client.LoadState(local(name), &report); err != nil {
			t.Fatal(err)
		}
		if report.ProjectID != string(e.project.ProjectID) || report.BatchID != "card01" || report.CurrentRemoteVerified || len(report.Results) != len(fixture) {
			t.Fatal("batch scope or count changed")
		}
		return report
	}
	first := load("first.json")
	if first.Complete || first.Results[0].Status != "committed" || first.Results[1].Status != "unknown" || first.Results[2].Status != "not_attempted" {
		t.Fatalf("lost create %s", mustJSON(first))
	}
	t.Log("lost create: one committed, one unknown, four untouched")
	call(session.Token, "import_apply", args, true)
	if len(g.creates) != 2 || !reflect.DeepEqual(load("first.json"), first) {
		t.Fatal("existing partial export overwritten or conflict detected too late")
	}
	args["output_file"] = "lost.json"
	call(other.Token, "import_apply", args, true)
	if len(g.creates) != 2 {
		t.Fatal("actor substitution")
	}
	call(session.Token, "import_apply", args, true)
	lost := load("lost.json")
	if lost.Complete || lost.Results[1].Status != "unknown" || lost.Results[1].OperationID == "" || lost.Results[1].VersionID != "" || len(g.creates) != 3 || g.creates[1] != g.creates[2] {
		t.Fatal("lost commit was reported as archived or create key changed")
	}
	t.Log("lost accepted commit: original operation retained, no speculative version")
	args["output_file"] = "interrupted.json"
	call(session.Token, "import_apply", args, true)
	interrupted := load("interrupted.json")
	if g.interruptedCommit == "" || interrupted.Results[1].Status != "committed" || interrupted.Results[2].Status != "unknown" ||
		interrupted.Results[2].OperationID == "" || interrupted.Results[2].VersionID != "" || interrupted.Results[3].Status != "not_attempted" {
		t.Fatal("verified upload alone became a version receipt")
	}
	t.Log("interrupted before commit: verified bytes remain unarchived")
	args["output_file"] = "done.json"
	call(session.Token, "import_apply", args, false)
	report := load("done.json")
	if !report.Complete || report.Results[1].OperationID != lost.Results[1].OperationID || !reflect.DeepEqual(report.Results[0], first.Results[0]) ||
		len(g.creates) != len(fixture)+1 || len(g.commits) != len(fixture)+1 || g.commits[1] != g.commits[2] || g.lookups != 2 ||
		g.commits[3] != g.interruptedCommit || report.Results[2].OperationID != interrupted.Results[2].OperationID {
		t.Fatal("replay did not reconcile original operation")
	}
	before := g.mutations
	// A crash between durable Push success and updating import.json leaves
	// an older batch row alongside the entry's accepted receipt.
	if err := client.SaveState(local("state/import.json"), interrupted); err != nil {
		t.Fatal(err)
	}
	args["output_file"] = "restored.json"
	call(session.Token, "import_apply", args, false)
	if !reflect.DeepEqual(report, load("restored.json")) || g.mutations != before {
		t.Fatal("durable entry receipts were not reused after interruption")
	}
	t.Log("recovered batch from original entry receipts with zero additional writes")
	call(session.Token, "import_apply", args, false)
	invoke(false, append(apply, "--approved-digest", plan.Digest)...)
	if g.mutations != before || !reflect.DeepEqual(report, load("cli.json")) {
		t.Fatal("repeat caused a write or changed receipts")
	}
	// Even a second process with an independent state root must address
	// the same six operations. This is not the normal recovery procedure.
	call(session.Token, "import_apply", map[string]any{
		"directory": "card", "input_file": "plan.json", "state_directory": "second-state", "output_file": "second.json", "approved_digest": plan.Digest,
	}, false)
	if !reflect.DeepEqual(report, load("second.json")) {
		t.Fatal("second process archived a duplicate version")
	}
	t.Log("independent replay returned the same six asset, version and operation IDs")
	before = g.mutations
	verify := map[string]any{"directory": "card", "input_file": "plan.json", "state_directory": "state", "report_file": "done.json", "destination": "verify", "purpose": "archive_review", "output_file": "verified.json"}
	if call(session.Token, "import_verify", verify, false)["current_remote_verified"] != true {
		t.Fatal("missing current verification")
	}
	// The normal verify protocol issues an authorized POST read grant per file.
	if g.mutations != before+len(fixture) {
		t.Fatal("unexpected writes while verifying")
	}
	before = g.mutations
	g.onManifest = func() error {
		if err := os.Rename(local("swapped"), local("pinned")); err != nil {
			return err
		}
		return os.Mkdir(local("swapped"), 0700)
	}
	verify["destination"], verify["output_file"] = "swapped", "swapped.json"
	call(session.Token, "import_verify", verify, true)
	if entries, err := os.ReadDir(local("swapped")); err != nil || len(entries) != 0 || g.onManifest != nil || g.mutations != before {
		t.Fatal("replacement directory received a file or a read grant", err)
	}
	t.Log("verification root replaced during manifest lookup: no grant, no redirected file")
	var verified client.ImportVerifyReport
	if err := client.LoadState(local("verified.json"), &verified); err != nil {
		t.Fatal(err)
	}
	assets := map[string]bool{}
	for i, row := range report.Results {
		src := row.Source
		b := []byte(fixture[src.Path])
		got, err := os.ReadFile(local("verify/" + row.Key + "/" + src.Path))
		if err != nil || !bytes.Equal(got, b) || int64(len(b)) != src.Size || fmt.Sprintf("%x", sha256.Sum256(b)) != src.SHA256 ||
			assets[row.AssetID] || !reflect.DeepEqual(src, verified.Results[i].Source) || !reflect.DeepEqual(src, a[i].Source) {
			t.Fatal("source occurrence not preserved", i, err)
		}
		assets[row.AssetID] = true
		untouched, err := os.ReadFile(local("card/" + src.Path))
		if err != nil || !bytes.Equal(untouched, b) {
			t.Fatal("source modified")
		}
		t.Logf("%s %d bytes %s pair=%s", src.Path, src.Size, src.SHA256, src.PairID)
	}
	if err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if bytes.Contains(b, []byte(session.Token)) || bytes.Contains(b, []byte("/xfer/")) || bytes.Contains(b, []byte("Bearer ")) {
			t.Fatal("authentication material persisted")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local("card/unfamiliar.XMP"), []byte("unknown synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	blocked := invoke(true, append(preArgs, "--output", local("blocked.json"))...)
	if !bytes.Contains(blocked, []byte("unknown_format")) {
		t.Fatal("missing actionable blocker")
	}
	invoke(true, planArgs...)
	if err := os.Rename(local("card/unfamiliar.XMP"), local("outside.XMP")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local("card/"+a[1].Source.Path), []byte("new bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	invoke(true, append(apply, "--approved-digest", plan.Digest)...)
	call(session.Token, "import_apply", args, true)
	if g.mutations != before {
		t.Fatal("changed source caused mutation")
	}
	// Change the original after transferring a checked snapshot but before
	// sending the commit. No version may be created from a stale selection.
	testSource := local("inflight/shot.jpg")
	if err := os.MkdirAll(filepath.Dir(testSource), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(testSource, []byte("before"), 0600); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, local("inflight.json"), client.ImportInput{Schema: client.ImportInputSchema, Card: &client.CardSelection{ProjectID: e.project.ProjectID, BatchID: "inflight", Rights: *rightsOwned()}})
	prepared := call(session.Token, "import_plan", map[string]any{"input_file": "inflight.json", "directory": "inflight", "output_file": "inflight-plan.json"}, false)
	g.onVerified = func() error { return os.WriteFile(testSource, []byte("edited"), 0600) }
	commits := len(g.commits)
	call(session.Token, "import_apply", map[string]any{"input_file": "inflight-plan.json", "directory": "inflight", "state_directory": "inflight-state", "approved_digest": prepared["plan_digest"], "output_file": "inflight-result.json"}, true)
	if b, err := os.ReadFile(testSource); err != nil || string(b) != "edited" || len(g.commits) != commits || g.onVerified != nil {
		t.Fatal("in-flight source change went unnoticed or was overwritten")
	}
	t.Log("source changed after transfer: no commit and new source retained")
}

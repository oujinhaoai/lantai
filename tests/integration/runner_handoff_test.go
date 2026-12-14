//go:build lantai_test_hooks

package integration

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/commands"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	tc "github.com/oujinhaoai/lantai/internal/contract/tasks"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
	"github.com/oujinhaoai/lantai/internal/tasks"
	"github.com/oujinhaoai/lantai/internal/transport/httpapi"
)

type runnerInspectionGateway struct {
	handler    http.Handler
	inspecting bool
}

func (g *runnerInspectionGateway) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	if g.inspecting && (req.Method != http.MethodGet || req.Header.Get("Idempotency-Key") != "" || req.ContentLength != 0) {
		return nil, errors.New("inspection issued a command")
	}
	w := httptest.NewRecorder()
	g.handler.ServeHTTP(w, req)
	return w.Result(), nil
}

func TestRunnerHandoffOriginalJournal(t *testing.T) {
	ctx := t.Context()
	e := newCoreEnv(t, storage.Config{})
	principal, _ := e.agent("writer@synthetic", identity.RoleOwner)
	e.setRole(principal.ID, identity.RoleContributor, true)
	p, err := e.id.GetPrincipal(ctx, e.login().Context, principal.ID)
	if err != nil {
		t.Fatal(err)
	}
	issued := e.sudo(&identity.IssueCredential{PrincipalID: p.ID, ExpectedRevision: p.Revision, Scopes: []identity.Scope{identity.ScopeRead, identity.ScopeTask, identity.ScopeOrganize, identity.ScopeIngest}})
	_, viewer := e.agent("observer@synthetic", identity.RoleViewer)
	app := reopenApplication(t, e)
	h, err := httpapi.New(httpapi.Deps{Identity: app.Identity, Catalog: app.Catalog, Storage: app.Storage, Query: app.Query, Operations: app, Tasks: app.Tasks, Execution: app.Execution, Jobs: app.Jobs}, httpapi.Config{InstanceID: app.Instance.InstanceID(), Clock: e.clk})
	if err != nil {
		t.Fatal(err)
	}
	g := &runnerInspectionGateway{handler: h.Merged(h.Transfer(app.Storage, transfer.New(transfer.Limits{})))}
	actor := func() (*client.Client, identity.IssuedSession) {
		t.Helper()
		session, err := e.id.ExchangeToken(ctx, issued.Secret, identity.SessionRequest{Channel: identity.ChannelCLI})
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.NewInProcessTestClient(session.Token, g)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(c.Close)
		return c, session
	}
	c, session := actor()
	other, err := client.NewInProcessTestClient(viewer.Token, g)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	rights, _ := json.Marshal(rightsOwned())
	var submitted string
	for _, mode := range []string{"submitted", "dispatched", "checkpointed"} {
		g.inspecting = false
		slug := "synthetic-" + mode
		task, err := app.Tasks.Create(ctx, session.Context, e.key(), tasks.CreateRequest{ProjectID: e.project.ProjectID, Type: "produce", Title: "synthetic", Role: identity.RoleContributor,
			ExpectedOutputs: []tc.OutputRequirement{{Slug: slug, AssetType: "doc", CandidateCount: 1}}, AcceptanceCriteria: []string{"draft"}})
		if err != nil {
			t.Fatal(err)
		}
		backend := &fakeTextProducer{uncertain: mode == "dispatched", failOnce: mode == "checkpointed"}
		plan := client.TextProductionPlan{ProjectID: e.project.ProjectID, TaskID: task.TaskID, TaskRevision: task.Revision, Slug: slug, Brief: "private synthetic draft", Rights: rights, BackendDigest: backend.Identity(), WallTimeMS: 30000, MaxBytes: 4096, MaxCalls: 2}
		dir := filepath.Join(t.TempDir(), "runner")
		_, err = c.RunTextProduction(ctx, plan, dir, backend)
		if (err == nil) != (mode == "submitted") || backend.calls != 1 {
			t.Fatalf("fixture %s: %v", mode, err)
		}
		g.inspecting = true
		path := filepath.Join(dir, "runner.json")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		status, err := c.InspectTextRunner(ctx, dir)
		if err != nil || !status.ReadOnly || status.LocalPhase != mode || !status.InputDigest.Valid() {
			t.Fatalf("read %s: %v %+v", mode, err, status)
		}
		switch mode {
		case "submitted":
			submitted = dir
			if status.Handoff != "verify_artifacts" || status.Guidance != "await_human_review" || status.ReceiptStatus != "matched" || !status.SubmitOperationID.Valid() {
				t.Fatalf("receipt: %+v", status)
			}
			for _, path := range []string{
				"/api/v1/tasks/" + string(status.TaskID) + "/attempts?limit=20",
				"/api/v1/task-runs/" + string(status.RunID) + "?limit=20",
				"/api/v1/jobs?project_id=" + string(status.ProjectID) + "&limit=20",
				"/api/v1/operations/" + string(status.SubmitOperationID),
			} {
				if _, err := c.Do(ctx, http.MethodGet, path, nil, client.Options{}); err != nil {
					t.Fatalf("read-only lookup %s: %v", path, err)
				}
			}
			changed := bytes.ReplaceAll(before, []byte(status.InputDigest), []byte(digest.Of([]byte("different input"))))
			changedDir := filepath.Join(t.TempDir(), "changed")
			if err := client.WritePrivate(filepath.Join(changedDir, "runner.json"), changed); err != nil {
				t.Fatal(err)
			}
			if _, err := c.InspectTextRunner(ctx, changedDir); err == nil {
				t.Fatal("substituted input acquired a handoff")
			}
			hidden, err := other.InspectTextRunner(ctx, dir)
			if err != nil || hidden.Handoff != "" || hidden.SubmitOperationID != "" || hidden.ReceiptStatus != "unobserved" || hidden.Guidance == "await_human_review" {
				t.Fatal("foreign receipt leaked", err)
			}
		case "dispatched":
			if status.Handoff != "execution_unknown" || status.Guidance != "reconciliation_required_no_automatic_redispatch" {
				t.Fatal("lost execution uncertainty")
			}
		case "checkpointed":
			if status.Handoff != "" || status.Guidance != "operator_review_original_checkpoint_and_budget" {
				t.Fatal("checkpoint mistaken for a pending request")
			}
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) || backend.calls != 1 {
			t.Fatal("inspection mutated runner or dispatched")
		}
	}
	e.clk.Advance(commands.ResponseTTL)
	c, _ = actor()
	stale, err := c.InspectTextRunner(ctx, submitted)
	if err != nil || stale.ReceiptStatus != "stale" || stale.SubmitOperationID != "" || stale.Handoff != "" {
		t.Fatalf("expired receipt: %v %+v", err, stale)
	}
}

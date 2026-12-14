package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	ax "github.com/oujinhaoai/lantai/internal/agent_execution"
	"github.com/oujinhaoai/lantai/internal/commands"
	ae "github.com/oujinhaoai/lantai/internal/contract/agentexec"
	"github.com/oujinhaoai/lantai/internal/contract/clock"
	dc "github.com/oujinhaoai/lantai/internal/contract/device"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/execution"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	tc "github.com/oujinhaoai/lantai/internal/contract/tasks"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/identity/httpauth"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/tasks"
	"github.com/oujinhaoai/lantai/internal/transport/httpapi"
	"github.com/oujinhaoai/lantai/internal/transport/runnerview"
)

// Use the real owners and browser guard in process. Only fixture setup changes
// domain state. No listener, provider, CLI journal or device worker is needed.
func TestRunnerReadOnlyViews(t *testing.T) {
	ctx := t.Context()
	e := newCoreEnv(t, storage.Config{})
	project := e.project.ProjectID
	e.setRole(e.admin.Context.PrincipalID, identity.RoleOwner, true)
	agent, viewer := e.agent("observer@synthetic", identity.RoleViewer)
	app := reopenApplication(t, e)
	h, err := httpapi.New(httpapi.Deps{
		Identity: app.Identity, Catalog: app.Catalog, Storage: app.Storage, Query: app.Query,
		Tasks: app.Tasks, Execution: app.Execution, Operations: app,
	}, httpapi.Config{InstanceID: app.Instance.InstanceID(), Clock: e.clk})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.API().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/meta", nil))
	var meta struct{ Capabilities, Unsupported []string }
	if err = json.Unmarshal(w.Body.Bytes(), &meta); err != nil || !slices.Contains(meta.Capabilities, "runner_read") ||
		!slices.Contains(meta.Capabilities, "runner_nodes") || !slices.Contains(meta.Unsupported, "managed_runner") {
		t.Fatal("unexpected runner capabilities", err)
	}
	login := func(channel string, scopes ...identity.Scope) identity.IssuedSession {
		t.Helper()
		session, err := e.id.Login(ctx, identity.LoginRequest{Name: "ada", Password: adminPassword, Code: e.fresh(),
			Channel: channel, Scopes: scopes, Projects: []ids.ID{project}, TTL: 10 * time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	browser := login(identity.ChannelBrowser, identity.ScopeRead)
	request := func(session identity.IssuedSession, method, path string, want int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1/runner/"+path, nil)
		if session.Session.Channel == identity.ChannelBrowser {
			req.AddCookie(&http.Cookie{Name: httpauth.CookieName, Value: session.Token})
		} else if session.Token != "" {
			req.Header.Set("Authorization", "Bearer "+session.Token)
		}
		w := httptest.NewRecorder()
		h.API().ServeHTTP(w, req)
		if w.Code != want || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, want)
		}
		for _, private := range []string{"fixture-private", "workspace_binding", "session_id", "execution_key", "lease_fence", "request_hash", "limitations", "claim_code"} {
			if bytes.Contains(w.Body.Bytes(), []byte(private)) {
				t.Fatalf("%s disclosed %s", path, private)
			}
		}
		return w.Body.Bytes()
	}
	read := func(path, schema string) []byte {
		t.Helper()
		body := request(browser, "GET", path, 200)
		validatePublic(t, schema, body)
		if !bytes.Equal(body, request(browser, "GET", path, 200)) {
			t.Fatal("refresh changed observations")
		}
		return body
	}
	queue := "queue?project_id=" + string(project) + "&limit=1"
	nodes := "nodes?project_id=" + string(project)
	for _, path := range []string{"queue", queue + "&limit=2", queue + "00", queue + "&after=invalid", queue + "&project_id=" + string(project), "status?project_id=" + string(project), nodes + "&limit=0", nodes + "&detail=full"} {
		request(browser, "GET", path, 422)
	}
	request(identity.IssuedSession{}, "GET", queue, 401)
	request(login(identity.ChannelBrowser, identity.ScopeSelf), "GET", queue, 403)
	request(viewer, "GET", nodes, 403)
	request(browser, "GET", "queue?project_id="+string(ids.New()), 404)
	// A separate synthetic session supplies a registration. No job or live probe.
	deviceSession := login(identity.ChannelCLI, identity.ScopeRead, identity.ScopeOrganize)
	claim, err := app.DeviceClaim(ctx, deviceSession.Context, e.key(), dc.Claim{ProjectID: project, Alias: "fixture-node", WorkspaceAlias: "fixture-private", WorkspaceBinding: strings.Repeat("b", 64), Actions: []string{"import.plan"}})
	if err != nil {
		t.Fatal(err)
	}
	request(deviceSession, "GET", nodes, 404)
	var devices runnerview.Nodes
	if err = json.Unmarshal(read(nodes, "RunnerNodes"), &devices); err != nil || devices.LiveProbe || len(devices.Items) != 1 || devices.Items[0].ID != claim.Device.ID || devices.Items[0].State != "pending" {
		t.Fatal("invalid registration observation", err)
	}

	owner := e.login().Context
	f := &flowEnv{env: e, tasks: app.Tasks, owner: owner}
	create := func(slug string) ids.ID {
		t.Helper()
		task, err := app.Tasks.Create(ctx, owner, e.key(), tasks.CreateRequest{
			ProjectID: project, Type: "produce", Title: "fixture-private", Role: identity.RoleOwner, AcceptanceCriteria: []string{"fixture-private"},
			ExpectedOutputs: []tc.OutputRequirement{{Slug: slug, AssetType: "doc", CandidateCount: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return task.TaskID
	}
	task := create("draft")
	status := "status?project_id=" + string(project) + "&task_id=" + string(task)
	for _, path := range []string{queue, status, nodes} {
		request(browser, "POST", path, 404)
		request(browser, "HEAD", path, 422)
	}
	request(browser, "GET", "status?project_id="+string(ids.New())+"&task_id="+string(task), 404)
	before := f.task(task)
	var candidates runnerview.Queue
	if err = json.Unmarshal(read(queue, "RunnerQueue"), &candidates); err != nil || len(candidates.Items) != 1 || candidates.Items[0].Selection != "manual_selection_candidate" || candidates.NextCursor != task || candidates.Complete {
		t.Fatal("queue preview or cursor", err)
	}
	read(queue+"&after="+string(task), "RunnerQueue")
	observe := func(path string, values ...string) {
		t.Helper()
		body := read(path, "RunnerStatus")
		for _, value := range values {
			if !bytes.Contains(body, []byte(value)) {
				t.Fatalf("missing %q from %s", value, body)
			}
		}
	}
	observe(status, `"receipt_status":"unobserved"`, `"items":[]`)
	if !reflect.DeepEqual(before, f.task(task)) {
		t.Fatal("preview claimed or changed task")
	}

	start := func(id ids.ID) (ae.StartRequest, ax.Record) {
		t.Helper()
		a := f.claim(owner, id)
		in := ae.StartRequest{
			Header:    ae.Header{Action: execution.ActStart, Protocol: execution.AgentExecution, OperationID: ids.New(), Fence: a.Fence},
			TaskRunID: ids.New(), BudgetID: ids.New(), Input: f.task(id).Task.Input,
			Profile: ae.ExecutionProfile{Contract: "lantai.execution-profile/v1", ID: ids.New(), Revision: 1, AdapterKind: "manual_cli", AdapterVersion: "1.0.0",
				PlaybookRefs: []ids.PermanentRef{}, SkillDigests: []digest.Digest{}, RequiredCapabilities: []string{"manual_session"}, AllowedTools: []string{},
				NetworkPolicy: "none", NetworkAllowlist: []string{}, ResultSchema: "lantai.agent-result/v1",
				BudgetLimits: ae.BudgetLimits{WallTimeMS: 1000, ModelCalls: 3, Concurrency: 1, ArtifactBytes: 4096}},
		}
		in.ExecutionKey, _ = ae.ExecutionKey(in.TaskRunID, a.ID)
		in.RequestHash, _ = ae.RequestHash(in)
		record, err := app.Execution.Start(ctx, owner, e.key(), in)
		if err != nil {
			t.Fatal(err)
		}
		return in, record
	}
	in, r := start(task)
	r, err = app.Execution.Progress(ctx, owner, e.key(), ax.ProgressRequest{Mutation: mut(r, in.Fence), Usage: ae.BudgetUsage{ModelCalls: 1}})
	if err != nil {
		t.Fatal(err)
	}
	observe(status, `"run_state":"running"`, `"termination_confirmed":false`, `"model_calls":1`)
	r, err = app.Execution.Checkpoint(ctx, owner, e.key(), ax.CheckpointRequest{Mutation: mut(r, in.Fence), Checkpoint: manualCheckpoint(f, r), Stopped: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = app.Tasks.Release(ctx, owner, e.key(), tasks.ReleaseRequest{AttemptRef: attemptRef(f, task, *f.task(task).Attempt), Reason: "fixture-private", Stopped: true}); err != nil {
		t.Fatal(err)
	}
	observe(status, `"run_state":"paused"`, `"checkpoints":1`, `"selection":"inspect_original_runner_or_manual_state"`)
	a := f.claim(owner, task)
	in.Action, in.Fence, in.ResumeFrom = execution.ActResume, a.Fence, &r.Checkpoints[0]
	in.ExecutionKey, _ = ae.ExecutionKey(r.Run.ID, a.ID)
	in.RequestHash, _ = ae.RequestHash(in)
	r, err = app.Execution.Start(ctx, owner, e.key(), in)
	if err != nil {
		t.Fatal(err)
	}
	observe(status, `"run_state":"running"`, `"model_calls":1`, `"checkpoints":1`, string(a.ID))
	version, err := e.commitDoc(owner, "draft", "", "", []byte("fixture-private"), bindTo(task, a))
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("fixture-private")
	candidate := ae.ArtifactCandidate{
		Contract: "lantai.artifact-candidate/v1", ID: ids.New(), TaskRunID: r.Run.ID, AttemptID: a.ID, ManifestDigest: version.ManifestDigest,
		Files: []ae.ArtifactFile{{Path: "content.txt", SHA256: shaOf(content), Size: int64(len(content))}}, Purpose: "fixture-private",
		ProvenanceRefs: []ids.ID{}, LicenseEvidenceRefs: []ids.ID{}, ValidationState: "pending",
	}
	r, err = app.Execution.Candidate(ctx, owner, e.key(), ax.CandidateRequest{Mutation: mut(r, in.Fence), Candidate: candidate, Ref: version.Ref})
	if err != nil {
		t.Fatal(err)
	}
	seal := ax.SealRequest{Mutation: mut(r, in.Fence), Outcome: execution.RunExecutionSucceeded, Stopped: true, CandidateIDs: []ids.ID{candidate.ID}, Limitations: []string{"fixture-private"}}
	key := e.key()
	r, err = app.Execution.Seal(ctx, owner, key, seal)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = app.Execution.Seal(ctx, owner, key, seal); err != nil {
		t.Fatal(err)
	}
	observe(status, `"run_state":"execution_succeeded"`, `"state":"claimed"`, `"receipt_status":"unobserved"`, string(r.Result.ResultDigest), `"handoff":"verify_artifacts"`)
	missing := r
	missing.CandidateRefs = nil
	if row, err := runnerview.Observe(missing, f.task(task), r.Run.ID, e.clk.Now()); err != nil || row.Handoff != "" {
		t.Fatal("unbound candidate triggered a handoff", err)
	}
	submitted, err := app.Tasks.Submit(ctx, owner, e.key(), tasks.SubmitRequest{AttemptRef: attemptRef(f, task, a), OutputRefs: []ids.PermanentRef{version.Ref}})
	if err != nil {
		t.Fatal(err)
	}
	current := f.task(task)
	observe(status, `"selection":"await_human_review"`, `"receipt_status":"matched"`, string(submitted.OperationID), `"handoff":"verify_artifacts"`)
	changed := current
	changed.Task.Revision++
	if state, err := app.Tasks.SubmissionStatus(ctx, browser.Context, changed); err != nil || state != "stale" {
		t.Fatal("a prior revision cannot prove the current submission", state, err)
	}
	observe(status+"&limit=1", `"complete":false`, `"next_cursor":"`+string(r.Run.ID)+`"`)
	observe(status+"&limit=1&after="+string(r.Run.ID), `"items":[]`, `"complete":true`)
	other := request(viewer, "GET", status, 200)
	if bytes.Contains(other, []byte(submitted.OperationID)) || bytes.Contains(other, []byte("verify_artifacts")) || !bytes.Contains(other, []byte(`"receipt_status":"unobserved"`)) {
		t.Fatal("receipt escaped its owner")
	}
	runs, err := app.Execution.List(ctx, owner, task, "", 20)
	if err != nil || len(runs) != 1 || runs[0].Revision != r.Run.Revision || !reflect.DeepEqual(current, f.task(task)) {
		t.Fatal("duplicate result or read changed task/run", err)
	}

	failed := create("failed")
	failure, record := start(failed)
	if _, err = app.Execution.Seal(ctx, owner, e.key(), ax.SealRequest{Mutation: mut(record, failure.Fence), Outcome: execution.RunFailed, Stopped: true, CandidateIDs: []ids.ID{}, Limitations: []string{"fixture-private"}}); err != nil {
		t.Fatal(err)
	}
	observe("status?project_id="+string(project)+"&task_id="+string(failed), `"run_state":"failed"`, `"receipt_status":"unobserved"`)
	interrupted := create("interrupted")
	attempt := f.claim(owner, interrupted)
	if _, err = app.Tasks.Release(ctx, owner, e.key(), tasks.ReleaseRequest{
		AttemptRef: attemptRef(f, interrupted, attempt), Reason: "fixture-private", UnresolvedEffects: 1,
	}); err != nil {
		t.Fatal(err)
	}
	observe("status?project_id="+string(project)+"&task_id="+string(interrupted), `"state":"reconciling"`, `"unresolved_effects":1`, `"selection":"reconciliation_or_cancel_review"`)
	for _, tc := range []struct{ kind, hint string }{
		{"external_action_approval", "awaiting_authorization"}, {"clarification", "input_required"},
	} {
		id := create(tc.kind)
		input, run := start(id)
		run, err = app.Execution.Ask(ctx, owner, e.key(), ax.InputRequest{
			CheckpointRequest: ax.CheckpointRequest{Mutation: mut(run, input.Fence), Stopped: true, Checkpoint: manualCheckpoint(f, run)},
			Input:             ax.HumanInput{ID: ids.New(), Kind: tc.kind, Question: "fixture-private", ExpiresAt: clock.Format(e.clk.Now().Add(time.Second))},
		})
		if err != nil {
			t.Fatal(err)
		}
		path := "status?project_id=" + string(project) + "&task_id=" + string(id)
		before := f.task(id)
		observe(path, `"handoff":"`+tc.hint+`"`, `"input_snapshot_digest":"`+string(input.Input.Digest)+`"`)
		unbound := run
		unbound.Inputs = slices.Clone(run.Inputs)
		unbound.Inputs[0].Question = "different target"
		if row, err := runnerview.Observe(unbound, before, run.Run.ID, e.clk.Now()); err != nil || row.Handoff != "" {
			t.Fatal("input changed without changing its target digest", err)
		}
		previous := before
		previous.Meta.Round++
		if row, err := runnerview.Observe(run, previous, run.Run.ID, e.clk.Now()); err != nil || row.Handoff != "" {
			t.Fatal("previous round triggered a current handoff", err)
		}
		expiry, err := clock.Parse(before.Attempt.ExpiresAt)
		if err != nil {
			t.Fatal(err)
		}
		if row, err := runnerview.Observe(run, before, run.Run.ID, expiry); err != nil || row.Handoff != "attempt_expired" {
			t.Fatal("expired attempt was actionable", err)
		}
		request(browser, "POST", path, 404)
		e.clk.Advance(time.Second)
		observe(path, `"handoff":"input_expired"`)
		after, err := app.Execution.Read(ctx, owner, run.Run.ID)
		if err != nil || !reflect.DeepEqual(run, after) || !reflect.DeepEqual(before, f.task(id)) {
			t.Fatal("handoff changed original input, attempt or execution", err)
		}
	}
	e.setRole(agent.ID, identity.RoleViewer, false)
	request(viewer, "GET", status, 404)
	e.clk.Advance(commands.ResponseTTL)
	request(browser, "GET", status, 401)
	browser = login(identity.ChannelBrowser, identity.ScopeRead)
	observe(status, `"state":"submitted"`, `"receipt_status":"stale"`)
	if body := request(browser, "GET", status, 200); bytes.Contains(body, []byte(submitted.OperationID)) || bytes.Contains(body, []byte("verify_artifacts")) {
		t.Fatal("expired receipt shown as current")
	}
}

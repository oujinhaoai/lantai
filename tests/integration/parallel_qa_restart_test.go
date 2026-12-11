package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/cli"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/commands"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	tc "github.com/oujinhaoai/lantai/internal/contract/tasks"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/jobs"
	"github.com/oujinhaoai/lantai/internal/ledger"
	"github.com/oujinhaoai/lantai/internal/node"
	"github.com/oujinhaoai/lantai/internal/tasks"
	"github.com/oujinhaoai/lantai/internal/workflow"
)

func TestParallelQAFourSeatsRestartReplayAndExplicitPublication(t *testing.T) {
	f := newAppFlow(t)
	ctx := t.Context()
	producer, err := f.app.Extensions.Producer(ctx, "org.lantai.corecheck.manifest")
	if err != nil {
		t.Fatal(err)
	}
	bootstrap := f.approvedProfile("parallel/bootstrap", profileDocument("parallel-bootstrap", producer), ids.PermanentRef{})
	profile := profileDocument("parallel-draft", producer)
	profile.QARequired = true
	f.flowEnv.profile = f.approvedProfile("parallel/profile", profile, bootstrap.Ref)
	checkers := []authz.Context{f.checker,
		f.taskAgent("outline-checker@synthetic", identity.RoleChecker),
		f.taskAgent("consistency-checker@synthetic", identity.RoleChecker),
		f.taskAgent("readability-checker@synthetic", identity.RoleChecker)}
	def, err := workflow.BuiltinDefinition("create")
	if err != nil {
		t.Fatal(err)
	}
	def.Version, def.ParallelQA = 2, true
	def.Steps[2].Task.Criteria = []string{"Check all fictional names against the draft glossary"}
	for i, branch := range []struct{ key, criterion string }{
		{"qa_outline", "Check section headings against the outline"},
		{"qa_consistency", "Check units and fictional dates for consistency"},
		{"qa_readability", "Check readability of each short paragraph"},
	} {
		def.Steps = slices.Insert(def.Steps, 3+i, workflow.StepDef{Key: branch.key, Kind: "task", Task: &workflow.TaskStepDef{Type: "qa", Role: identity.RoleChecker, DistinctFrom: "produce", Criteria: []string{branch.criterion}}})
	}
	definition := f.config(f.owner, "parallel/flow", map[string]any{"flow_definition": def})
	request := workflow.StartRequest{ProjectID: f.project.ProjectID, DefinitionRef: definition.Ref, ProfileRef: f.flowEnv.profile.Ref, Title: "Fictional reading-room guide", AcceptanceCriteria: []string{"deliver a short fictional guide"}, ExpectedOutputs: []tc.OutputRequirement{{Slug: "parallel-draft", AssetType: "doc", CandidateCount: 1}}}
	startKey := f.key()
	started, err := f.flows.Start(ctx, f.owner, startKey, request)
	if err != nil {
		t.Fatal(err)
	}
	flow := started.FlowID
	view := f.flow(flow)
	if view.ParallelQA == nil || view.ParallelQA.State != "awaiting_candidate" || len(view.ParallelQA.Branches) != 4 {
		t.Fatalf("no fixed branch definitions before production: %+v", view.ParallelQA)
	}
	f.dispatch()
	makeTask := f.latest(f.flow(flow), "produce").StepRun.TaskIDs[0]
	taskRef := func(id ids.ID) tasks.TaskRef {
		return tasks.TaskRef{ProjectID: f.project.ProjectID, TaskID: id, ExpectedRevision: f.task(id).Task.Revision}
	}
	deliver := func(asset, base ids.ID, text string) catalog.VersionResult {
		t.Helper()
		a := f.claim(f.maker, makeTask)
		v, err := f.commitDoc(f.maker, request.ExpectedOutputs[0].Slug, asset, base, []byte(text), &catalog.TaskBinding{TaskID: makeTask, AttemptID: a.ID, LeaseFence: a.Fence.LeaseFence})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.tasks.Submit(ctx, f.maker, f.key(), tasks.SubmitRequest{AttemptRef: attemptRef(f.flowEnv, makeTask, a), OutputRefs: []ids.PermanentRef{v.Ref}}); err != nil {
			t.Fatal(err)
		}
		return v
	}
	openQA := func(v catalog.VersionResult) []workflow.QABranchView {
		t.Helper()
		f.sync()
		f.dispatch()
		check := f.latest(f.flow(flow), "check").StepRun
		if len(check.JobIDs) != 1 || len(check.Input.Refs) != 1 || check.Input.Refs[0] != v.Ref {
			t.Fatal("check not pinned to candidate", check)
		}
		job, err := f.app.Jobs.Read(ctx, f.worker, check.JobIDs[0])
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.app.Nodes.Observe(ctx, f.worker, f.key(), node.Observation{ProjectID: f.project.ProjectID, Capabilities: []string{"org.lantai.corecheck.manifest"}, Slots: 1}); err != nil {
			t.Fatal(err)
		}
		job, err = f.app.Jobs.Run(ctx, f.worker, f.key(), jobs.Control{JobID: job.ID, ExpectedRevision: job.Revision})
		if err != nil || job.State != "succeeded" || len(job.Evidence) != 4 {
			t.Fatal("actual local corecheck did not complete", job.State, job.Failure, err)
		}
		if n, err := f.flows.SyncJobs(ctx, f.owner, 10); err != nil || n != 1 {
			t.Fatal("check not consumed", n, err)
		}
		f.dispatch()
		vqa := f.flow(flow).ParallelQA
		if vqa.Candidate != v.Ref || vqa.State != "collecting" || len(vqa.Branches) != len(checkers) {
			t.Fatalf("incorrect candidates or branches: %+v", vqa)
		}
		taskIDs, seatIDs := map[ids.ID]bool{}, map[ids.ID]bool{}
		for i, b := range vqa.Branches {
			criteria := def.Steps[i+2].Task.Criteria
			if taskIDs[b.TaskID] || seatIDs[b.SeatID] || !b.TaskID.Valid() || !b.SeatID.Valid() || b.State != "ready" || b.CriteriaCount != len(criteria) || !slices.Equal(f.task(b.TaskID).Task.AcceptanceCriteria, criteria) {
				t.Fatalf("not an independent fixed seat: %+v", b)
			}
			taskIDs[b.TaskID], seatIDs[b.SeatID] = true, true
			if _, err = f.tasks.Assign(ctx, f.owner, f.key(), tasks.AssignRequest{TaskRef: taskRef(b.TaskID), AssigneeID: checkers[i].PrincipalID}); err != nil {
				t.Fatal(err)
			}
		}
		return vqa.Branches
	}
	reportInput := func(v catalog.VersionResult, verdict, note string) ledger.ReviewEvidenceInput {
		return ledger.ReviewEvidenceInput{ProjectID: f.project.ProjectID, Ref: v.Ref, ManifestDigest: f.versionOf(v.Ref).ManifestDigest, Flow: f.flow(flow).Meta.Subject.Flow, Kind: "qa_report", QA: &ledger.QAReport{Tool: "synthetic-draft-fixture", ToolVersion: "1", Observations: note, Verdict: verdict}}
	}
	appendReport := func(who authz.Context, key string, in ledger.ReviewEvidenceInput, a tasks.Attempt) (ledger.AcceptedEvidence, ids.ID) {
		t.Helper()
		e, err := f.source.AppendEvidence(ctx, who, key, in)
		if err != nil {
			t.Fatal(err)
		}
		op, err := f.ledger.EvidenceOperation(ctx, e.ID)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := f.source.EvidenceByOperation(ctx, who, op)
		if err != nil || stored.QAAttemptID != a.ID || stored.Flow != in.Flow || stored.Ref != in.Ref || stored.ManifestDigest != in.ManifestDigest || stored.QAVerdict != in.QA.Verdict || stored.ActorID != who.PrincipalID {
			t.Fatalf("report is not bound to both the attempt and fixed candidate: %+v %v", stored, err)
		}
		return e, op
	}
	complete := func(who authz.Context, task, op ids.ID) error {
		_, err := f.tasks.Complete(ctx, who, f.key(), tasks.CompleteRequest{TaskRef: taskRef(task), AuthorityOperationID: op})
		return err
	}
	submit := func(who authz.Context, task ids.ID, a tasks.Attempt) {
		t.Helper()
		if _, err := f.tasks.Submit(ctx, who, f.key(), tasks.SubmitRequest{AttemptRef: attemptRef(f.flowEnv, task, a)}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(v catalog.VersionResult, b workflow.QABranchView, who authz.Context, verdict string) ids.ID {
		t.Helper()
		a := f.claim(who, b.TaskID)
		_, op := appendReport(who, f.key(), reportInput(v, verdict, f.task(b.TaskID).Task.AcceptanceCriteria[0]), a)
		submit(who, b.TaskID, a)
		if err := complete(who, b.TaskID, op); err != nil {
			t.Fatal(err)
		}
		return op
	}
	old := deliver("", "", "# Fictional reading room\n\nAsk Ada about the Green Room. The glossary names the Blue Room.\n")
	first := openQA(old)
	failOp := finish(old, first[0], checkers[0], "fail")
	f.sync()
	if _, err = f.tasks.Rework(ctx, f.owner, f.key(), tasks.ReworkRequest{TaskRef: taskRef(makeTask), AuthorityOperationID: failOp, Reason: "early direct rework"}); errcode.CodeOf(err) != errcode.ChecksNotSatisfied {
		t.Fatal("coordinator bypassed open join", err)
	}
	b, checker := first[1], checkers[1]
	a := f.claim(checker, b.TaskID)
	unknown := reportInput(old, "unknown", "Outline comparison could not be confirmed")
	unknownKey := f.key()
	unknownRecord, unknownOp := appendReport(checker, unknownKey, unknown, a)
	staleKey := f.key()
	stale := reportInput(old, "pass", "Earlier tentative local result")
	staleRecord, staleOp := appendReport(checker, staleKey, stale, a)
	if err := complete(checker, b.TaskID, unknownOp); errcode.CodeOf(err) != errcode.OperationNeedsReconciliation {
		t.Fatal("unknown marked terminal", err)
	}
	if _, err = f.tasks.Release(ctx, checker, f.key(), tasks.ReleaseRequest{AttemptRef: attemptRef(f.flowEnv, b.TaskID, a), Reason: "stop not known", Stopped: false, UnresolvedEffects: 1}); err != nil {
		t.Fatal(err)
	}
	finish(old, first[2], checkers[2], "pass")
	finish(old, first[3], checkers[3], "pass")
	f.sync()
	f.dispatch()
	view = f.flow(flow)
	if view.ParallelQA.State != "pending_reconciliation" || view.ParallelQA.Branches[1].State != "reconciling" || view.Meta.ProductionRound != 1 || view.Meta.ReviewTargetID != "" || len(view.Meta.Rounds) != 0 {
		t.Fatalf("unknown released the join: %+v", view.ParallelQA)
	}
	t.Logf("round 1 candidate=%s, first failure operation=%s, unknown report=%s, seat=%s stays reconciling", old.VersionID, failOp, unknownRecord.ID, b.SeatID)
	reconcile := tasks.ReconcileRequest{ProjectID: f.project.ProjectID, TaskID: b.TaskID, AttemptID: a.ID, ExpectedRevision: f.task(b.TaskID).Attempt.Revision, UnresolvedEffects: 1, Reason: "synthetic observation remains unknown", EvidenceRefs: []ids.ID{unknownRecord.ID}}
	if _, err = f.tasks.Reconcile(ctx, f.owner, f.key(), reconcile); err != nil {
		t.Fatal(err)
	}
	if v := f.flow(flow).ParallelQA; v.State != "pending_reconciliation" {
		t.Fatalf("unknown reconciliation became known: %+v", v)
	}
	reconcile.TerminationConfirmed, reconcile.UnresolvedEffects = true, 0
	reconcile.ExpectedRevision, reconcile.Reason = f.task(b.TaskID).Attempt.Revision, "fixture confirms local evaluator stopped"
	if _, err = f.tasks.Reconcile(ctx, f.owner, f.key(), reconcile); err != nil {
		t.Fatal(err)
	}
	newAttempt := f.claim(checker, b.TaskID)
	if newAttempt.ID == a.ID || newAttempt.Fence.LeaseFence <= a.Fence.LeaseFence {
		t.Fatal("reconciled seat did not issue a new fence")
	}
	newResultKey := f.key()
	newResult := reportInput(old, "pass", "Outline confirmed by the replacement attempt")
	newRecord, newOp := appendReport(checker, newResultKey, newResult, newAttempt)
	submit(checker, b.TaskID, newAttempt)
	if err := complete(checker, b.TaskID, staleOp); errcode.CodeOf(err) != errcode.ChecksNotSatisfied {
		t.Fatal("old attempt's accepted report attached to the replacement attempt", err)
	}
	view = f.flow(flow)
	ref := workflow.FlowRef{ProjectID: f.project.ProjectID, FlowID: flow, ExpectedRevision: view.Flow.Revision, Reason: "pause across final QA verdict"}
	if _, err = f.flows.Pause(ctx, f.owner, f.key(), ref); err != nil {
		t.Fatal(err)
	}
	if err := complete(checker, b.TaskID, newOp); err != nil {
		t.Fatal(err)
	}
	f.sync()
	view = f.flow(flow)
	if view.Flow.State != "paused" || view.ParallelQA.State != "rework_required" || len(view.Meta.Rounds) != 0 || len(view.Flow.PendingOperationIDs) != 0 {
		t.Fatalf("pause issued rework: %+v", view)
	}
	ref.ExpectedRevision, ref.Reason = view.Flow.Revision, "resume fixed candidate join"
	if _, err = f.flows.Resume(ctx, f.owner, f.key(), ref); err != nil {
		t.Fatal(err)
	}
	if n, err := f.flows.Dispatch(ctx, f.owner, 100); err != nil || n != 1 {
		t.Fatal("expected exactly one rework dispatch", n, err)
	}
	// Deliberately submit v2 before the Flow consumes the intermediate rework
	// event. A restart sees the latest task snapshot, not the transient state.
	second := deliver(old.AssetID, old.VersionID, "# Fictional reading room\n\nAsk Ada about the Blue Room. The glossary also names the Blue Room.\n")
	if f.flow(flow).Meta.ProductionRound != 1 {
		t.Fatal("the rework event was consumed before the restart barrier")
	}
	if err := f.app.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.app = reopenApplication(t, f.env)
	f.tasks, f.flows, f.reviews, f.source, f.log = f.app.Tasks, f.app.Flows, f.app.Reviews, f.app.Evidence, f.app.Events
	if repeated, err := f.flows.Start(ctx, f.owner, startKey, request); err != nil || repeated != started {
		t.Fatal("start replay after reopen changed receipt", repeated, err)
	}
	for _, replay := range []struct {
		key   string
		input ledger.ReviewEvidenceInput
		id    ids.ID
	}{{unknownKey, unknown, unknownRecord.ID}, {staleKey, stale, staleRecord.ID}, {newResultKey, newResult, newRecord.ID}} {
		if e, err := f.source.AppendEvidence(ctx, checker, replay.key, replay.input); err != nil || e.ID != replay.id {
			t.Fatal("report replay after reopen changed receipt", e.ID, replay.id, err)
		}
	}
	changed := newResult
	changed.QA = &ledger.QAReport{Tool: "synthetic-draft-fixture", ToolVersion: "1", Observations: "changed receipt payload", Verdict: "fail"}
	if _, err = f.source.AppendEvidence(ctx, checker, newResultKey, changed); errcode.CodeOf(err) != errcode.IdempotencyConflict {
		t.Fatal("same evidence key accepted different payload", err)
	}
	secondQA := openQA(second)
	view = f.flow(flow)
	if view.Meta.ProductionRound != 2 || view.Meta.Reworks != 1 || len(view.Meta.Rounds) != 1 || view.Meta.Rounds[0].Authority != failOp || view.Meta.Rounds[0].Subject.Ref != old.Ref || len(view.Meta.Rounds[0].Evidence) != 8 {
		t.Fatalf("original returned round not preserved: %+v", view.Meta.Rounds)
	}
	for i, b := range secondQA {
		if b.TaskID == first[i].TaskID || b.SeatID == first[i].SeatID {
			t.Fatal("next candidate reused old QA seats")
		}
	}
	// All reports use the same candidate for this round and distinct checkers,
	// seats, attempts, evidence IDs, and authority operations.
	for i := len(secondQA) - 1; i >= 0; i-- {
		finish(second, secondQA[i], checkers[i], "pass")
	}
	f.sync()
	replayParallelTaskMessages(t, f, flow)
	f.dispatch()
	view = f.flow(flow)
	if view.ParallelQA.State != "all_passed" || view.ParallelQA.Candidate != second.Ref || view.Meta.ReviewTargetID == "" || len(view.Meta.QAEvidenceIDs) != 4 {
		t.Fatalf("review join incomplete: %+v", view.ParallelQA)
	}
	for i, b := range view.ParallelQA.Branches {
		if b.State != "pass" || b.CheckerID != checkers[i].PrincipalID || !b.AttemptID.Valid() || !b.AuthorityOperationID.Valid() || b.EvidenceID != view.Meta.QAEvidenceIDs[i] {
			t.Fatalf("missing independent branch receipt: %+v", b)
		}
		t.Logf("round 2 candidate=%s branch=%s task=%s seat=%s attempt=%s evidence=%s accepted_operation=%s", second.VersionID, b.StepKey, b.TaskID, b.SeatID, b.AttemptID, b.EvidenceID, b.AuthorityOperationID)
	}
	target, err := f.reviews.Target(ctx, f.owner, view.Meta.ReviewTargetID)
	if err != nil || target.VersionID != second.VersionID || len(target.EvidenceIDs) != 8 {
		t.Fatal("human review target did not freeze the current full evidence set", target, err)
	}
	decision := ledger.ReviewDecision{Action: identity.ActRecordReview, TargetID: target.ID, ExpectedRevision: target.Revision, Verdict: "approve", Reason: "synthetic human-only gate", Waivers: []ledger.ReviewWaiver{}}
	humanAction, err := f.reviews.HumanAction(ctx, decision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.id.CreateDomainChallenge(ctx, checker, []identity.HumanAction{humanAction}, f.reviews); err == nil {
		t.Fatal("checker could grant their own human approval")
	}
	f.decide(view.Meta.ReviewTargetID, "approve")
	f.sync()
	f.dispatch()
	control, err := f.ledger.AssetControl(ctx, second.AssetID)
	if err != nil || control.PublishedVersionID != "" || f.task(makeTask).Task.State != "submitted" {
		t.Fatal("approved candidate published without the manual action", control, err)
	}
	current := f.flow(flow)
	if _, err = f.reviews.Publish(ctx, f.owner, f.key(), ledger.PublishRequest{ProjectID: f.project.ProjectID, VersionID: second.VersionID, ReviewID: current.Meta.ReviewID, ExpectedRevision: control.PublicationRevision, Action: "publish", Reason: "explicit publication of revised synthetic draft"}); err != nil {
		t.Fatal(err)
	}
	f.sync()
	f.dispatch()
	view = f.flow(flow)
	control, err = f.ledger.AssetControl(ctx, second.AssetID)
	if err != nil || view.Flow.State != "completed" || control.PublishedVersionID != second.VersionID || f.task(makeTask).Task.State != "done" {
		t.Fatal("explicit publish did not complete the right version", view.Flow.State, control, err)
	}
	verifyParallelQAClients(t, f, flow, view.ParallelQA)
	t.Logf("four independent seats, two fixed versions, one QA rework, %d accepted QA receipts on the published round; explicit publication checked", len(view.Meta.QAEvidenceIDs))
}

func replayParallelTaskMessages(t *testing.T, f *appFlow, flow ids.ID) {
	t.Helper()
	ctx := t.Context()
	view := f.flow(flow)
	page, err := f.log.Read(ctx, 0, 1000)
	if err != nil || len(page.Entries) == 1000 {
		t.Fatal("cannot select bounded replay fixture", err)
	}
	var exact, copies []commands.OutboxRecord
	for i := len(page.Entries) - 1; i >= 0; i-- {
		e := page.Entries[i]
		if e.Envelope.EventType != "task.completed" && e.Envelope.EventType != "task.rework" {
			continue
		}
		r := commands.OutboxRecord{EventID: e.Envelope.EventID, OperationID: e.Envelope.OperationID, Envelope: e.Canonical}
		copy, err := eventCopy(r)
		if err != nil {
			t.Fatal(err)
		}
		exact, copies = append(exact, r), append(copies, copy)
	}
	if len(exact) < 9 {
		t.Fatal("missing both rounds' completion and rework events", len(exact))
	}
	if n, err := f.log.Collect(ctx, exact); err != nil || n != 0 {
		t.Fatal("exact duplicate accepted", n, err)
	}
	if n, err := f.log.Collect(ctx, copies); err != nil || n != len(copies) {
		t.Fatal("reordered semantic duplicates not injected", n, err)
	}
	f.sync()
	if now := f.flow(flow); !reflect.DeepEqual(now, view) {
		t.Fatalf("duplicate messages changed the flow, steps or command set: before rev %d, after rev %d", view.Flow.Revision, now.Flow.Revision)
	}
	t.Logf("verified %d exact duplicates and %d reverse-order semantic copies did not change the flow", len(exact), len(copies))
}

func verifyParallelQAClients(t *testing.T, f *appFlow, flow ids.ID, expected *workflow.ParallelQAView) {
	t.Helper()
	servers := assetRemoteServers(t, f.app)
	origin := "http://" + servers.Addresses.API
	session := f.login()
	c, err := client.New(client.Config{BaseURL: origin, SessionToken: session.Token, AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var mcpView workflow.ParallelQAView
	orchestrationCaller(t, c)("flow_qa_read", map[string]any{"flow_id": flow}, &mcpView, false)
	if !reflect.DeepEqual(&mcpView, expected) {
		t.Fatalf("MCP did not return the parallel view: %+v", mcpView)
	}
	var stdout, stderr bytes.Buffer
	sessionFile := filepath.Join(t.TempDir(), "session.json")
	writeJSON(t, sessionFile, map[string]string{"schema": "lantai.client-session/v1", "origin": origin, "token": session.Token})
	if code := cli.Run(t.Context(), []string{"flow", "qa", "--id", string(flow), "--server", origin, "--allow-http", "--session-file", sessionFile}, &stdout, &stderr); code != 0 {
		t.Fatalf("flow qa exit %d: %s", code, stderr.String())
	}
	validatePublic(t, "M2WorkflowParallelQAView", stdout.Bytes())
	var cliView workflow.ParallelQAView
	if err := json.Unmarshal(stdout.Bytes(), &cliView); err != nil || !reflect.DeepEqual(&cliView, expected) {
		t.Fatalf("CLI did not return the parallel view: %+v %v", cliView, err)
	}
	_, outsider := f.agent("parallel-outsider@synthetic", "")
	unprivileged, err := client.New(client.Config{BaseURL: origin, SessionToken: outsider.Token, AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer unprivileged.Close()
	_, err = unprivileged.Do(t.Context(), http.MethodGet, "/api/v1/flows/"+string(flow)+"/parallel-qa", nil, client.Options{})
	if code := assetAPIErrorCode(err); code != errcode.Forbidden && code != errcode.NotFound {
		t.Fatal("summary bypassed workflow.read", err)
	}
}

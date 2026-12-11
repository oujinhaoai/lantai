package integration

import (
	"testing"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	tc "github.com/oujinhaoai/lantai/internal/contract/tasks"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/ledger"
	"github.com/oujinhaoai/lantai/internal/tasks"
	"github.com/oujinhaoai/lantai/internal/workflow"
)

func TestParallelQAJoinReworkAndHumanReview(t *testing.T) {
	f := newFlowEnv(t)
	ctx := t.Context()
	second := f.taskAgent("second-checker@synthetic", identity.RoleChecker)
	def, err := workflow.BuiltinDefinition("create")
	if err != nil {
		t.Fatal(err)
	}
	def.Version, def.ParallelQA = 2, true
	def.Steps[2].Task.Criteria = []string{"inspect silhouette"}
	extra := workflow.StepDef{Key: "qa_palette", Kind: "task", Task: &workflow.TaskStepDef{Type: "qa", Role: identity.RoleChecker, DistinctFrom: "produce", Criteria: []string{"inspect palette"}}}
	def.Steps = append(def.Steps[:3], extra, def.Steps[3], def.Steps[4])
	definition := f.config(f.owner, "flows/parallel-qa", map[string]any{"flow_definition": def})
	started, err := f.flows.Start(ctx, f.owner, f.key(), workflow.StartRequest{ProjectID: f.project.ProjectID, DefinitionRef: definition.Ref, ProfileRef: f.profile.Ref, Title: "Synthetic parallel production", AcceptanceCriteria: []string{"draft"}, ExpectedOutputs: []tc.OutputRequirement{{Slug: "parallel-output", AssetType: "doc", CandidateCount: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	f.dispatch()
	taskID := f.latest(f.flow(started.FlowID), "produce").StepRun.TaskIDs[0]
	produce := func(asset, base ids.ID) catalog.VersionResult {
		a := f.claim(f.maker, taskID)
		v, err := f.commitDoc(f.maker, "parallel-output", asset, base, []byte("Synthetic round "+string(a.ID)), &catalog.TaskBinding{TaskID: taskID, AttemptID: a.ID, LeaseFence: a.Fence.LeaseFence})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.tasks.Submit(ctx, f.maker, f.key(), tasks.SubmitRequest{AttemptRef: attemptRef(f, taskID, a), OutputRefs: []ids.PermanentRef{v.Ref}}); err != nil {
			t.Fatal(err)
		}
		f.sync()
		f.dispatch()
		if n, err := f.flows.SyncJobs(ctx, f.owner, 10); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		f.dispatch()
		view := f.flow(started.FlowID)
		aqa, bqa := f.latest(view, "qa"), f.latest(view, "qa_palette")
		if aqa.StepRun.State != "running" || bqa.StepRun.State != "running" || aqa.StepRun.TaskIDs[0] == bqa.StepRun.TaskIDs[0] {
			t.Fatal("QA branches not independent")
		}
		if f.task(aqa.StepRun.TaskIDs[0]).Task.AcceptanceCriteria[0] != "inspect silhouette" || f.task(bqa.StepRun.TaskIDs[0]).Task.AcceptanceCriteria[0] != "inspect palette" {
			t.Fatal("branch criteria not fixed")
		}
		return v
	}
	// First legitimate failure does not rework while the peer is still open.
	old := produce("", "")
	f.qaByKey(started.FlowID, "qa", f.checker, "fail")
	f.sync()
	f.dispatch()
	view := f.flow(started.FlowID)
	if view.Meta.ProductionRound != 1 || f.task(taskID).Task.State != "submitted" || f.latest(view, "qa_palette").StepRun.State != "running" {
		t.Fatal("join advanced before peer finished")
	}
	ctl, err := f.ledger.VersionControl(ctx, old.VersionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.reviews.Submit(ctx, f.owner, f.key(), ledger.SubmitReview{ProjectID: f.project.ProjectID, VersionID: old.VersionID, ExpectedRevision: ctl.Revision, ProfileRef: f.profile.Ref, EvidenceIDs: view.Meta.CheckEvidence, Flow: view.Meta.Subject.Flow}); errcode.CodeOf(err) != errcode.ChecksNotSatisfied {
		t.Fatal("direct review bypassed join", err)
	}
	f.qaByKey(started.FlowID, "qa_palette", second, "pass")
	f.sync()
	f.dispatch()
	view = f.flow(started.FlowID)
	if view.Meta.ProductionRound != 2 || view.Meta.Reworks != 1 || len(view.Meta.Rounds) != 1 || view.Meta.Rounds[0].Outcome != "qa_parallel_returned" || len(view.Meta.Rounds[0].Evidence) != 6 {
		t.Fatalf("join did not preserve failed round: %+v", view.Meta)
	}
	latest := produce(old.AssetID, old.VersionID)
	f.qaByKey(started.FlowID, "qa_palette", second, "pass")
	f.sync()
	f.dispatch()
	view = f.flow(started.FlowID)
	if view.Meta.ReviewTargetID != "" || f.latest(view, "qa").StepRun.State != "running" {
		t.Fatal("first passing branch advanced review")
	}
	f.qaByKey(started.FlowID, "qa", f.checker, "pass")
	f.sync()
	view = f.flow(started.FlowID)
	if len(view.Meta.QAEvidenceIDs) != 2 {
		t.Fatal("join did not freeze both branch records")
	}
	ctl, err = f.ledger.VersionControl(ctx, latest.VersionID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.reviews.Submit(ctx, f.owner, f.key(), ledger.SubmitReview{ProjectID: f.project.ProjectID, VersionID: latest.VersionID, ExpectedRevision: ctl.Revision, ProfileRef: f.profile.Ref, EvidenceIDs: append(view.Meta.CheckEvidence, view.Meta.QAEvidenceIDs[0]), Flow: view.Meta.Subject.Flow}); errcode.CodeOf(err) != errcode.ChecksNotSatisfied {
		t.Fatal("direct review omitted branch evidence", err)
	}
	f.dispatch()
	view = f.flow(started.FlowID)
	if view.Meta.ReviewTargetID == "" || f.latest(view, "review").StepRun.State != "waiting" {
		t.Fatal("all pass did not submit human review")
	}
	// No Agent approval; human challenge/Grant is the original authority.
	f.decide(view.Meta.ReviewTargetID, "approve")
	f.sync()
	f.dispatch()
	f.sync()
	f.dispatch()
	view = f.flow(started.FlowID)
	if view.Flow.State != "completed" || f.latest(view, "publish").StepRun.State != "completed" {
		t.Fatalf("human reviewed flow did not complete: %+v", view.Flow)
	}
	c, err := f.ledger.AssetControl(ctx, latest.AssetID)
	if err != nil || c.PublishedVersionID != latest.VersionID {
		t.Fatal("published incorrect version", err)
	}
}

func TestParallelQARejectsDuplicateActorAndPreservesUnknownStop(t *testing.T) {
	f := newFlowEnv(t)
	ctx := t.Context()
	def, _ := workflow.BuiltinDefinition("create")
	def.Version, def.ParallelQA = 2, true
	def.Steps[2].Task.Criteria = []string{"first check"}
	extra := workflow.StepDef{Key: "qa_second", Kind: "task", Task: &workflow.TaskStepDef{Type: "qa", Role: identity.RoleChecker, DistinctFrom: "produce", Criteria: []string{"second check"}}}
	def.Steps = append(def.Steps[:3], extra, def.Steps[3], def.Steps[4])
	definition := f.config(f.owner, "flows/parallel-negative", map[string]any{"flow_definition": def})
	run := func(slug string) ids.ID {
		started, err := f.flows.Start(ctx, f.owner, f.key(), workflow.StartRequest{ProjectID: f.project.ProjectID, DefinitionRef: definition.Ref, ProfileRef: f.profile.Ref, Title: "parallel negative", AcceptanceCriteria: []string{"draft"}, ExpectedOutputs: []tc.OutputRequirement{{Slug: slug, AssetType: "doc", CandidateCount: 1}}})
		if err != nil {
			t.Fatal(err)
		}
		f.dispatch()
		task := f.latest(f.flow(started.FlowID), "produce").StepRun.TaskIDs[0]
		a := f.claim(f.maker, task)
		v, err := f.commitDoc(f.maker, slug, "", "", []byte("synthetic"), &catalog.TaskBinding{TaskID: task, AttemptID: a.ID, LeaseFence: a.Fence.LeaseFence})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.tasks.Submit(ctx, f.maker, f.key(), tasks.SubmitRequest{AttemptRef: attemptRef(f, task, a), OutputRefs: []ids.PermanentRef{v.Ref}}); err != nil {
			t.Fatal(err)
		}
		f.sync()
		f.dispatch()
		if _, err = f.flows.SyncJobs(ctx, f.owner, 10); err != nil {
			t.Fatal(err)
		}
		f.dispatch()
		return started.FlowID
	}
	duplicate := run("qa-duplicate")
	f.qaByKey(duplicate, "qa", f.checker, "pass")
	f.sync()
	view := f.flow(duplicate)
	firstOp := f.latest(view, "qa").StepRun.AuthorityOperationID
	secondTask := f.latest(view, "qa_second").StepRun.TaskIDs[0]
	secondAttempt := f.claim(f.checker, secondTask)
	subject := view.Meta.Subject
	evidence, err := f.source.AppendEvidence(ctx, f.checker, f.key(), ledger.ReviewEvidenceInput{ProjectID: f.project.ProjectID, Ref: subject.Ref, Flow: subject.Flow, ManifestDigest: f.versionOf(subject.Ref).ManifestDigest, Kind: "qa_report", QA: &ledger.QAReport{Tool: "synthetic-viewer", ToolVersion: "1", Observations: "second criterion checked", Verdict: "pass"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.tasks.Submit(ctx, f.checker, f.key(), tasks.SubmitRequest{AttemptRef: attemptRef(f, secondTask, secondAttempt)}); err != nil {
		t.Fatal(err)
	}
	completion := tasks.CompleteRequest{TaskRef: tasks.TaskRef{ProjectID: f.project.ProjectID, TaskID: secondTask, ExpectedRevision: f.task(secondTask).Task.Revision}, AuthorityOperationID: firstOp}
	if _, err = f.tasks.Complete(ctx, f.checker, f.key(), completion); errcode.CodeOf(err) != errcode.ChecksNotSatisfied {
		t.Fatal("same checker reused the first seat's report for the second seat", err)
	}
	completion.AuthorityOperationID, err = f.ledger.EvidenceOperation(ctx, evidence.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.tasks.Complete(ctx, f.checker, f.key(), completion); err != nil {
		t.Fatal(err)
	}
	f.sync()
	f.dispatch()
	view = f.flow(duplicate)
	if view.Flow.State != "failed" || view.Meta.ReviewTargetID != "" || view.Meta.Failure != "parallel_qa_requires_distinct_actors_and_evidence" {
		t.Fatal("duplicate checker advanced join", view.Meta)
	}
	cancel := run("qa-cancel")
	view = f.flow(cancel)
	active := f.latest(view, "qa").StepRun.TaskIDs[0]
	idle := f.latest(view, "qa_second").StepRun.TaskIDs[0]
	f.claim(f.checker, active)
	f.sync()
	view = f.flow(cancel)
	if _, err := f.flows.Cancel(ctx, f.owner, f.key(), workflow.FlowRef{ProjectID: f.project.ProjectID, FlowID: cancel, ExpectedRevision: view.Flow.Revision, Reason: "synthetic cancellation"}); err != nil {
		t.Fatal(err)
	}
	f.dispatch()
	if f.task(active).Task.State != "reconciling" || f.task(idle).Task.State != "cancelled" || f.flow(cancel).Flow.State != "cancelled" {
		t.Fatal("cancel fabricated active execution stop")
	}
	if v := f.flow(cancel).ParallelQA; v.State != "pending_reconciliation" || v.Branches[0].State != "reconciling" || v.Branches[1].State != "cancelled" {
		t.Fatalf("flow summary hid the unsettled cancelled attempt: %+v", v)
	}
	a := f.task(active).Attempt
	if _, err := f.tasks.Reconcile(ctx, f.owner, f.key(), tasks.ReconcileRequest{ProjectID: f.project.ProjectID, TaskID: active, AttemptID: a.ID, ExpectedRevision: a.Revision, TerminationConfirmed: true, Reason: "fixture stop confirmed"}); err != nil {
		t.Fatal(err)
	}
	f.sync()
	if v := f.flow(cancel).ParallelQA; v.State != "cancelled" || v.Branches[0].State != "cancelled" {
		t.Fatalf("confirmed cancellation is not visible: %+v", v)
	}

	single := run("qa-single-cancel")
	view = f.flow(single)
	idle = f.latest(view, "qa_second").StepRun.TaskIDs[0]
	if _, err := f.tasks.Cancel(ctx, f.owner, f.key(), tasks.CancelRequest{TaskRef: tasks.TaskRef{ProjectID: f.project.ProjectID, TaskID: idle, ExpectedRevision: f.task(idle).Task.Revision}, Reason: "one seat unavailable"}); err != nil {
		t.Fatal(err)
	}
	f.sync()
	if v := f.flow(single); v.Flow.State != "waiting" || v.ParallelQA.State != "collecting" || v.ParallelQA.Branches[1].State != "cancelled" {
		t.Fatal("cancelled seat declared a result before the peer settled", v.Flow.State, v.ParallelQA)
	}
	f.qaByKey(single, "qa", f.checker, "fail")
	f.sync()
	f.dispatch()
	if v := f.flow(single); v.Flow.State != "failed" || v.ParallelQA.State != "blocked" || v.Meta.ReviewTargetID != "" || len(v.Meta.Rounds) != 0 {
		t.Fatal("cancelled QA seat was treated as a valid pass/fail result", v.Flow.State, v.ParallelQA)
	}
}

package workflow

import (
	"context"
	"database/sql"
	"slices"

	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/commit"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/ledger"
	"github.com/oujinhaoai/lantai/internal/tasks"
)

type qaJoin struct {
	ready    bool
	failed   ids.ID
	evidence []ids.ID
	invalid  string
}

func isQABranch(d StepDef) bool { return d.Kind == "task" && d.Task != nil && d.Task.Type == "qa" }

func (r *flowRow) currentStep(key string) *stepRow {
	if s := r.latest(key); s != nil && s.meta.ProductionRound == r.meta.ProductionRound {
		return s
	}
	return nil
}

func (r *flowRow) qaVerdict(s *stepRow) string {
	if s == nil || r.meta.Subject == nil || len(s.run.Input.Refs) != 1 || s.run.Input.Refs[0] != r.meta.Subject.Ref {
		return ""
	}
	switch {
	case s.run.State == "completed" && s.meta.Outcome == "qa_pass":
		return "pass"
	case s.run.State == "failed" && s.meta.Outcome == "qa_fail":
		return "fail"
	case s.run.State == "cancelled":
		return "cancelled"
	}
	return ""
}

// parallelQAResult uses persisted steps, not live worker observations. A
// cancellation can stop the join but cannot stand in for a QA verdict.
func (r *flowRow) parallelQAResult() qaJoin {
	actors, records := map[ids.ID]bool{}, map[ids.ID]bool{}
	result := qaJoin{ready: true}
	for _, d := range r.meta.Definition.Steps {
		if !isQABranch(d) {
			continue
		}
		s := r.currentStep(d.Key)
		verdict := r.qaVerdict(s)
		if verdict == "" {
			return qaJoin{}
		}
		if verdict == "cancelled" {
			if result.invalid == "" {
				result.invalid = d.Key + "_task_cancelled"
			}
			continue
		}
		if !s.meta.QAActorID.Valid() || !s.meta.QAEvidenceID.Valid() || !s.run.AuthorityOperationID.Valid() ||
			actors[s.meta.QAActorID] || records[s.meta.QAEvidenceID] {
			result.invalid = "parallel_qa_requires_distinct_actors_and_evidence"
		}
		actors[s.meta.QAActorID], records[s.meta.QAEvidenceID] = true, true
		result.evidence = append(result.evidence, s.meta.QAEvidenceID)
		if verdict == "fail" && result.failed == "" {
			result.failed = s.run.AuthorityOperationID
		}
	}
	return result
}

func (w *Service) joinParallelQA(ctx context.Context, tx *sql.Tx, r *flowRow, f facts) ([]note, error) {
	result := r.parallelQAResult()
	if !result.ready || !activeFlow(r.flow.State) {
		return nil, nil
	}
	if result.invalid != "" {
		return w.fail(r, result.invalid), nil
	}
	r.meta.QAEvidenceIDs = result.evidence
	// Wait for all terminal branches even after the first legitimate failure;
	// this avoids inventing cancellation/termination of a peer execution.
	if result.failed != "" {
		if slices.ContainsFunc(r.meta.Rounds, func(p ProductionRecord) bool {
			return p.Round == r.meta.ProductionRound && p.Outcome == "qa_parallel_returned"
		}) {
			return nil, nil
		}
		return w.rework(ctx, tx, r, result.failed, "qa_parallel_returned", f)
	}
	for _, d := range r.meta.Definition.Steps {
		if d.Kind == "review" {
			if old := r.latest(d.Key); old != nil && old.meta.ProductionRound == r.meta.ProductionRound {
				return nil, nil
			}
			_, err := w.startStep(ctx, tx, r, d.Key, f)
			return nil, err
		}
	}
	return nil, invalid("parallel QA requires review")
}

// RequireFlowEvidence is called by the ledger before it freezes a review target;
// direct submission may not omit one branch even when a profile requires only
// a generic QA report. It does not create a second review authority.
func (x *ReviewExecution) RequireFlowEvidence(ctx context.Context, _ authz.Context, v commit.Committed, f ledger.ReviewFlow, provided []ids.ID) error {
	task, err := x.w.d.Tasks.Snapshot(ctx, f.TaskID)
	if err != nil {
		return err
	}
	if task.Task.FlowID == "" {
		return nil
	}
	r, err := loadFlow(ctx, x.w.d.DB, task.Task.FlowID)
	if err != nil {
		return err
	}
	if !r.meta.Definition.ParallelQA {
		return nil
	}
	result := r.parallelQAResult()
	if !result.ready || result.failed != "" || result.invalid != "" || r.meta.Subject == nil || r.meta.Subject.Flow != f || r.meta.Subject.Ref.VersionID != v.VersionID {
		return errcode.New(errcode.ChecksNotSatisfied, "parallel QA join incomplete")
	}
	for _, id := range result.evidence {
		if !slices.Contains(provided, id) {
			return errcode.New(errcode.ChecksNotSatisfied, "parallel QA branch evidence missing")
		}
	}
	return nil
}

func (w *Service) IsParallelQA(ctx context.Context, flow ids.ID) (bool, error) {
	r, err := loadFlow(ctx, w.d.DB, flow)
	return r.meta.Definition.ParallelQA, err
}

// VerifyRework prevents the public task command from skipping the workflow's
// barrier. Return authorities are recorded by the existing Flow transition.
func (w *Service) VerifyRework(ctx context.Context, task tasks.Task, subject ledger.ReviewFlow, kind string, authority ids.ID) error {
	r, err := loadFlow(ctx, w.d.DB, task.FlowID)
	if err != nil || !r.meta.Definition.ParallelQA {
		return err
	}
	outcome := map[string]string{"qa_return": "qa_parallel_returned", "check_return": "check_fail", "review_return": "review_returned"}[kind]
	allowed := activeFlow(r.flow.State) && r.meta.ProduceTaskID == task.ID && r.meta.Subject != nil && r.meta.Subject.Flow == subject && outcome != "" &&
		slices.ContainsFunc(r.meta.Rounds, func(p ProductionRecord) bool {
			return p.Round == r.meta.ProductionRound && p.Outcome == outcome && p.Authority == authority
		})
	if kind == "qa_return" {
		result := r.parallelQAResult()
		allowed = allowed && result.ready && result.invalid == "" && result.failed == authority
	}
	if !allowed {
		return errcode.New(errcode.ChecksNotSatisfied, "parallel QA flow has not authorized this rework")
	}
	return nil
}

// BindQAReport keeps the request format unchanged. The server resolves the
// eligible checker in their current session; ambiguity must never guess a seat.
func (x *ReviewExecution) BindQAReport(ctx context.Context, who authz.Context, v commit.Committed, in ledger.ReviewEvidenceInput) (ids.ID, error) {
	w := x.w
	maker, err := w.d.Tasks.Snapshot(ctx, in.Flow.TaskID)
	if errcode.CodeOf(err) == errcode.NotFound || err == nil && maker.Task.ProjectID != in.ProjectID {
		return "", errcode.New(errcode.ChecksNotSatisfied, "").WithDetails(errcode.Detail{Reason: "qa_task_attempt_required"})
	}
	if err != nil {
		return "", err
	}
	if maker.Task.FlowID == "" {
		return "", x.VerifyEvidence(ctx, who, v, who.PrincipalID, in, false)
	}
	r, err := loadFlow(ctx, w.d.DB, maker.Task.FlowID)
	if err != nil {
		return "", err
	}
	if !r.meta.Definition.ParallelQA {
		return "", x.VerifyEvidence(ctx, who, v, who.PrincipalID, in, false)
	}
	subject := tasks.Subject{Flow: in.Flow, Ref: in.Ref}
	if r.meta.Subject == nil || *r.meta.Subject != subject || !activeFlow(r.flow.State) && r.flow.State != "paused" {
		return "", errcode.New(errcode.ChecksNotSatisfied, "parallel QA candidate is not current")
	}
	var attempt ids.ID
	for _, d := range r.meta.Definition.Steps {
		if !isQABranch(d) {
			continue
		}
		s := r.currentStep(d.Key)
		if s == nil || !open(s.run.State) || len(s.run.TaskIDs) != 1 {
			continue
		}
		q, err := w.d.Tasks.Snapshot(ctx, s.run.TaskIDs[0])
		if err != nil {
			return "", err
		}
		a := q.Attempt
		if q.Meta.Subject == nil || *q.Meta.Subject != subject || q.Task.State != "claimed" || a == nil || a.State != "active" ||
			a.PrincipalID != who.PrincipalID || a.SessionID != who.SessionID || slices.Contains(q.Meta.DistinctFrom, a.PrincipalID) {
			continue
		}
		if err := w.leaseValid(ctx, *a, q.Seat.LastLeaseFence); err != nil {
			return "", err
		}
		if attempt != "" {
			return "", errcode.New(errcode.ChecksNotSatisfied, "parallel QA report matches multiple active seats")
		}
		attempt = a.ID
	}
	if attempt == "" {
		return "", errcode.New(errcode.ChecksNotSatisfied, "parallel QA report requires an active branch attempt")
	}
	return attempt, nil
}

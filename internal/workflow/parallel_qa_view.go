package workflow

import (
	"context"

	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

// ParallelQAView is a read-only projection of the current round. Only persisted
// workflow facts decide the join; live task states explain what is outstanding.
type ParallelQAView struct {
	ProductionRound int              `json:"production_round"`
	Candidate       ids.PermanentRef `json:"candidate,omitzero"`
	State           string           `json:"state"`
	Reason          string           `json:"reason,omitempty"`
	Branches        []QABranchView   `json:"branches"`
}

type QABranchView struct {
	StepKey              string `json:"step_key"`
	CriteriaCount        int    `json:"criteria_count"`
	State                string `json:"state"`
	StepRunID            ids.ID `json:"step_run_id,omitempty"`
	TaskID               ids.ID `json:"task_id,omitempty"`
	SeatID               ids.ID `json:"seat_id,omitempty"`
	AttemptID            ids.ID `json:"attempt_id,omitempty"`
	CheckerID            ids.ID `json:"checker_id,omitempty"`
	EvidenceID           ids.ID `json:"evidence_id,omitempty"`
	AuthorityOperationID ids.ID `json:"authority_operation_id,omitempty"`
}

// ParallelQA returns just the current round, separate from the full Flow history.
func (w *Service) ParallelQA(ctx context.Context, who authz.Context, id ids.ID) (*ParallelQAView, error) {
	r, err := w.readFlow(ctx, who, id)
	if err != nil {
		return nil, err
	}
	if !r.meta.Definition.ParallelQA {
		return nil, errcode.New(errcode.UnsupportedCapability, "flow does not use parallel QA")
	}
	return w.parallelQAView(ctx, &r)
}

func (w *Service) parallelQAView(ctx context.Context, r *flowRow) (*ParallelQAView, error) {
	out := &ParallelQAView{ProductionRound: r.meta.ProductionRound, State: "awaiting_candidate"}
	if r.meta.Subject != nil {
		out.Candidate, out.State = r.meta.Subject.Ref, "collecting"
	}
	pending := false
	for _, d := range r.meta.Definition.Steps {
		if !isQABranch(d) {
			continue
		}
		branch, err := w.qaBranchView(ctx, r, d)
		if err != nil {
			return nil, err
		}
		out.Branches = append(out.Branches, branch)
		pending = pending || branch.State == "reconciling" || branch.State == "cancelling"
	}
	result := r.parallelQAResult()
	switch {
	case pending:
		out.State = "pending_reconciliation"
	case r.flow.State == "cancelled":
		out.State = "cancelled"
	case result.ready && result.invalid != "":
		out.State, out.Reason = "blocked", result.invalid
	case result.ready && result.failed != "" && r.flow.State != "failed":
		out.State = "rework_required"
	case result.ready && result.failed == "":
		out.State = "all_passed"
	case r.flow.State == "failed":
		out.State, out.Reason = "blocked", r.meta.Failure
	}
	return out, nil
}

func (w *Service) qaBranchView(ctx context.Context, r *flowRow, d StepDef) (QABranchView, error) {
	out := QABranchView{StepKey: d.Key, CriteriaCount: len(d.Task.Criteria), State: "not_started"}
	s := r.currentStep(d.Key)
	if s == nil {
		return out, nil
	}
	out.StepRunID = s.run.ID
	out.State = "pending_dispatch"
	if s.run.State == "blocked" {
		out.State = "dispatch_blocked"
	}
	if len(s.run.TaskIDs) != 1 {
		if s.run.State == "cancelled" {
			out.State = "cancelled"
		}
		return out, nil
	}
	out.TaskID = s.run.TaskIDs[0]
	v, err := w.d.Tasks.Snapshot(ctx, out.TaskID)
	if err != nil {
		return out, err
	}
	out.SeatID, out.CheckerID = v.Seat.ID, v.Meta.AssigneeID
	if v.Attempt != nil {
		out.AttemptID = v.Attempt.ID
		if v.Seat.State != "open" {
			out.CheckerID = v.Attempt.PrincipalID
		}
	}
	verdict := r.qaVerdict(s)
	switch {
	case verdict == "pass" || verdict == "fail":
		out.State, out.CheckerID = verdict, s.meta.QAActorID
		out.EvidenceID, out.AuthorityOperationID = s.meta.QAEvidenceID, s.run.AuthorityOperationID
	case v.Task.State == "reconciling" || v.Attempt != nil && v.Attempt.State == "reconciling":
		out.State = "reconciling"
	case v.Task.State == "cancelled" || r.flow.State == "cancelled" && v.Task.State == "done":
		out.State = "cancelled"
	case r.flow.State == "cancelled" && v.Task.State != "done":
		out.State = "cancelling"
	case v.Task.State == "done" && (v.Meta.Completion == nil || v.Meta.Completion.Verdict != "pass" && v.Meta.Completion.Verdict != "fail"):
		out.State = "reconciling" // legacy non-terminal completion, not a failure verdict
	case v.Task.State == "done":
		out.State = "awaiting_join"
	case v.Task.State == "todo":
		out.State = "ready"
	default:
		out.State = string(v.Task.State)
	}
	return out, nil
}

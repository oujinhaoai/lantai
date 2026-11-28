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
)

// parallelQAResult checks only persisted, current production-round steps.
// No branch can release the join until every independently accepted QA finishes.
func (r *flowRow) parallelQAResult() (ready bool, failed ids.ID, evidence []ids.ID, distinct bool) {
	actors, records := map[ids.ID]bool{}, map[ids.ID]bool{}
	distinct = true
	for _, d := range r.meta.Definition.Steps {
		if d.Kind != "task" || d.Task.Type != "qa" {
			continue
		}
		s := r.latest(d.Key)
		if s == nil || s.meta.ProductionRound != r.meta.ProductionRound || (s.run.State != "completed" && s.run.State != "failed") {
			return false, "", nil, true
		}
		if !s.meta.QAActorID.Valid() || !s.meta.QAEvidenceID.Valid() || !s.run.AuthorityOperationID.Valid() ||
			actors[s.meta.QAActorID] || records[s.meta.QAEvidenceID] {
			distinct = false
		}
		actors[s.meta.QAActorID], records[s.meta.QAEvidenceID] = true, true
		evidence = append(evidence, s.meta.QAEvidenceID)
		if s.run.State == "failed" && failed == "" {
			failed = s.run.AuthorityOperationID
		}
	}
	return true, failed, evidence, distinct
}

func (w *Service) joinParallelQA(ctx context.Context, tx *sql.Tx, r *flowRow, f facts) ([]note, error) {
	ready, failed, evidence, distinct := r.parallelQAResult()
	if !ready {
		return nil, nil
	}
	if !distinct {
		return w.fail(r, "parallel_qa_requires_distinct_actors_and_evidence"), nil
	}
	r.meta.QAEvidenceIDs = evidence
	// Wait for all terminal branches even after the first legitimate failure;
	// this avoids inventing cancellation/termination of a peer execution.
	if failed != "" {
		return w.rework(ctx, tx, r, failed, "qa_parallel_returned", f)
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
	ready, failed, evidence, distinct := r.parallelQAResult()
	if !ready || failed != "" || !distinct || r.meta.Subject == nil || r.meta.Subject.Flow != f || r.meta.Subject.Ref.VersionID != v.VersionID {
		return errcode.New(errcode.ChecksNotSatisfied, "parallel QA join incomplete")
	}
	for _, id := range evidence {
		if !slices.Contains(provided, id) {
			return errcode.New(errcode.ChecksNotSatisfied, "parallel QA branch evidence missing")
		}
	}
	return nil
}

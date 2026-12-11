package client

// An explicitly selected text-production task runner. The executor receives only
// the approved brief and a byte limit; this port passes no Lantai client, token, paths,
// task mutation authority, or tool dispatch interface. Server owners remain
// authoritative for claims, runs, candidates, submission and all human review.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	ax "github.com/oujinhaoai/lantai/internal/agent_execution"
	"github.com/oujinhaoai/lantai/internal/catalog"
	ae "github.com/oujinhaoai/lantai/internal/contract/agentexec"
	"github.com/oujinhaoai/lantai/internal/contract/clock"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/execution"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/tasks"
)

// TextProductionPlan is operator-selected, not generated from arbitrary task
// instructions. Only a single new document with no input refs is admitted here.
type TextProductionPlan struct {
	ProjectID     ids.ID          `json:"project_id"`
	TaskID        ids.ID          `json:"task_id"`
	TaskRevision  int64           `json:"task_revision"`
	Slug          string          `json:"slug"`
	Brief         string          `json:"brief"`
	Rights        json.RawMessage `json:"rights"`
	BackendDigest digest.Digest   `json:"backend_digest"`
	WallTimeMS    int64           `json:"wall_time_ms"`
	MaxBytes      int64           `json:"max_bytes"`
	MaxCalls      int64           `json:"max_calls"`
	AutoResume    bool            `json:"auto_resume,omitempty"`
}

// A backend must return only after it has stopped. An error with Stopped=false
// means termination or effects are uncertain. It must not be retried automatically.
type TextProductionResult struct {
	Text        string
	Stopped     bool
	Observation *TextModelObservation
}

// TextModelObservation is a local adapter observation, never a supplier bill
// or part of the authoritative manual_cli budget. Missing means unobserved.
type TextModelObservation struct {
	EndpointAttempts int      `json:"endpoint_attempts"`
	RequestedModel   string   `json:"requested_model"`
	RequestedEffort  string   `json:"requested_effort,omitempty"`
	RequestedTier    string   `json:"requested_service_tier,omitempty"`
	PromptTokens     *int64   `json:"prompt_tokens,omitempty"`
	CompletionTokens *int64   `json:"completion_tokens,omitempty"`
	EstimatedCostUSD *float64 `json:"estimated_cost_usd,omitempty"`
}

type TextProductionBackend interface {
	Identity() digest.Digest
	GenerateText(context.Context, string, int64) (TextProductionResult, error)
}

type runnerPending struct {
	Path string          `json:"path"`
	Key  string          `json:"key"`
	Body json.RawMessage `json:"body"`
}
type textRunnerJournal struct {
	Schema      string                `json:"schema"`
	Origin      string                `json:"origin"`
	PlanDigest  digest.Digest         `json:"plan_digest"`
	Phase       string                `json:"phase"`
	Claim       tasks.ClaimRequest    `json:"claim"`
	Attempt     *tasks.Attempt        `json:"attempt,omitempty"`
	Start       ae.StartRequest       `json:"start"`
	Run         ax.Record             `json:"run"`
	Text        string                `json:"text,omitempty"`
	Observation *TextModelObservation `json:"model_observation,omitempty"`
	Version     catalog.VersionResult `json:"version"`
	CandidateID ids.ID                `json:"candidate_id"`
	Submit      tasks.Result          `json:"submit"`
	Pending     *runnerPending        `json:"pending,omitempty"`
}

type TextProductionReceipt struct {
	State            string                 `json:"state"`
	CurrentTaskState string                 `json:"current_task_state,omitempty"`
	TaskID           ids.ID                 `json:"task_id"`
	RunID            ids.ID                 `json:"run_id,omitempty"`
	AttemptID        ids.ID                 `json:"attempt_id,omitempty"`
	PlanDigest       digest.Digest          `json:"plan_digest,omitempty"`
	InputDigest      digest.Digest          `json:"input_snapshot_digest,omitempty"`
	Artifact         *ae.ArtifactFile       `json:"artifact,omitempty"`
	Observation      *TextModelObservation  `json:"model_observation,omitempty"`
	Execution        *ae.Result             `json:"execution_result,omitempty"`
	Version          *catalog.VersionResult `json:"version,omitempty"`
	Submission       *tasks.Result          `json:"submission,omitempty"`
}

func runnerInvalid(s string) error { return errcode.New(errcode.SchemaInvalid, s) }

func runnerRequireUnusedStateFiles(dir string, names ...string) error {
	for _, name := range names {
		if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
			return runnerInvalid("reserved state file already exists; use its original state or a new private directory")
		}
	}
	return nil
}

func (p TextProductionPlan) validate() error {
	if !p.ProjectID.Valid() || !p.TaskID.Valid() || p.TaskRevision < 1 ||
		strings.TrimSpace(p.Brief) == "" || len(p.Brief) > 8192 ||
		strings.TrimSpace(p.Slug) == "" || len(p.Slug) > 200 ||
		!p.BackendDigest.Valid() || !json.Valid(p.Rights) ||
		p.WallTimeMS < 1000 || p.WallTimeMS > 10*60*1000 ||
		p.MaxBytes < 1 || p.MaxBytes > 1<<20 || p.MaxCalls < 1 || p.MaxCalls > 3 {
		return runnerInvalid("invalid bounded text-production plan")
	}
	return nil
}

func (j *textRunnerJournal) save(path string) error { return SaveState(path, j) }

// Persist the exact body/key before the first service call. On lost response,
// the next invocation reuses the same body and key instead of generating another.
func (j *textRunnerJournal) command(ctx context.Context, c *Client, statePath, path string, in, out any) error {
	if j.Pending == nil {
		body, err := json.Marshal(in)
		if err != nil {
			return err
		}
		j.Pending = &runnerPending{Path: path, Key: string(ids.New()), Body: body}
		if err = j.save(statePath); err != nil {
			return err
		}
	}
	if j.Pending.Path != path {
		return runnerInvalid("pending runner command does not match phase")
	}
	r, err := c.Do(ctx, http.MethodPost, path, j.Pending.Body, Options{IdempotencyKey: j.Pending.Key})
	if err != nil {
		return err
	}
	if err = r.Decode(out); err != nil {
		return err
	}
	// Caller atomically saves the new phase together with this receipt.
	j.Pending = nil
	return nil
}

func (j *textRunnerJournal) advance(statePath, phase string) error {
	j.Phase = phase
	return j.save(statePath)
}
func (j *textRunnerJournal) attemptRef() tasks.AttemptRef {
	return tasks.AttemptRef{ProjectID: j.Claim.ProjectID, TaskID: j.Claim.TaskID, AttemptID: j.Attempt.ID,
		ExpectedRevision: j.Attempt.Revision, Fence: j.Attempt.Fence}
}
func (j *textRunnerJournal) mutation() ax.Mutation {
	return ax.Mutation{RunID: j.Run.Run.ID, ExpectedRevision: j.Run.Run.Revision, Fence: j.Attempt.Fence}
}

func (j *textRunnerJournal) artifact() ae.ArtifactFile {
	return ae.ArtifactFile{Path: "artifact.txt", SHA256: strings.TrimPrefix(string(digest.Of([]byte(j.Text))), digest.Prefix), Size: int64(len(j.Text))}
}

func (c *Client) RunTextProduction(ctx context.Context, p TextProductionPlan, stateDirectory string, backend TextProductionBackend) (TextProductionReceipt, error) {
	var receipt TextProductionReceipt
	if err := p.validate(); err != nil {
		return receipt, err
	}
	if backend == nil || stateDirectory == "" || backend.Identity() != p.BackendDigest {
		return receipt, runnerInvalid("matching explicit backend and private state directory required")
	}
	if h, ok := backend.(*HermesTextBackend); ok {
		if err := h.checkPlan(c, p); err != nil {
			return receipt, err
		}
	}
	stateDirectory, err := importAbsolute(stateDirectory)
	if err != nil {
		return receipt, err
	}
	if err = importPrivateDirectory(stateDirectory); err != nil {
		return receipt, err
	}
	path := filepath.Join(stateDirectory, "runner.json")
	unlock, err := lockState(path)
	if err != nil {
		return receipt, err
	}
	defer unlock()
	raw, err := json.Marshal(p)
	if err != nil {
		return receipt, err
	}
	planHash := digest.Of(raw)
	var j textRunnerJournal
	err = LoadState(path, &j)
	if errors.Is(err, os.ErrNotExist) {
		if err = runnerRequireUnusedStateFiles(stateDirectory, "artifact.txt", "push.json"); err != nil {
			return receipt, err
		}
		var v tasks.View
		r, e := c.Do(ctx, http.MethodGet, "/api/v1/tasks/"+string(p.TaskID), nil, Options{})
		if e != nil {
			return receipt, e
		}
		if e = r.Decode(&v); e != nil {
			return receipt, e
		}
		if v.Task.ID != p.TaskID || v.Task.ProjectID != p.ProjectID || v.Task.Revision != p.TaskRevision || v.Seat.LastLeaseFence != 0 ||
			!textTaskShape(v) || v.Task.State != "todo" || v.Seat.State != "open" || v.Task.ExpectedOutputs[0].Slug != p.Slug {
			return receipt, runnerInvalid("select a previously unclaimed single-document task at its fixed revision, or use the original runner state")
		}
		j = textRunnerJournal{Schema: "lantai.client-text-runner/v1", Origin: c.Origin(), PlanDigest: planHash, Phase: "claim",
			Claim: tasks.ClaimRequest{ProjectID: p.ProjectID, TaskID: p.TaskID, SeatID: v.Seat.ID, ExpectedRevision: v.Seat.Revision},
			Start: ae.StartRequest{TaskRunID: ids.New(), BudgetID: ids.New(), Input: v.Task.Input,
				Profile: ae.ExecutionProfile{Contract: "lantai.execution-profile/v1", ID: ids.New(), Revision: 1, AdapterKind: "manual_cli", AdapterVersion: "1.0.0",
					PlaybookRefs: []ids.PermanentRef{}, SkillDigests: []digest.Digest{}, RequiredCapabilities: []string{"manual_session"},
					AllowedTools: []string{}, NetworkPolicy: "none", NetworkAllowlist: []string{},
					BudgetLimits: ae.BudgetLimits{WallTimeMS: p.WallTimeMS, ModelCalls: p.MaxCalls, Concurrency: 1, ArtifactBytes: p.MaxBytes},
					ResultSchema: "lantai.agent-result/v1"}},
			CandidateID: ids.New()}
		if err = j.save(path); err != nil {
			return receipt, err
		}
	} else if err != nil {
		return receipt, err
	}
	if j.Schema != "lantai.client-text-runner/v1" || j.Origin != c.Origin() || j.PlanDigest != planHash {
		return receipt, errcode.New(errcode.IdempotencyConflict, "use original runner state, plan and server")
	}
	if j.Claim.ProjectID != p.ProjectID || j.Claim.TaskID != p.TaskID || !j.Claim.SeatID.Valid() ||
		!j.Start.TaskRunID.Valid() || !j.Start.BudgetID.Valid() || j.Claim.ExpectedRevision < 1 ||
		(j.Phase != "claim" && (j.Attempt == nil || !j.Attempt.ID.Valid() || j.Attempt.TaskID != p.TaskID)) {
		return receipt, runnerInvalid("runner journal bindings are invalid")
	}
	if j.Pending != nil && (!ids.ID(j.Pending.Key).Valid() || !json.Valid(j.Pending.Body)) {
		return receipt, runnerInvalid("pending runner mutation is invalid")
	}
	receipt.TaskID, receipt.RunID = p.TaskID, j.Start.TaskRunID
	for {
		switch j.Phase {
		case "claim":
			var r tasks.Result
			if err = j.command(ctx, c, path, "/api/v1/tasks/claim", j.Claim, &r); err != nil {
				return receipt, err
			}
			if r.Attempt == nil || r.TaskID != p.TaskID {
				return receipt, runnerInvalid("claim omitted matching attempt")
			}
			j.Attempt = r.Attempt
			action := execution.ActStart
			if j.Start.ResumeFrom != nil {
				action = execution.ActResume
			}
			j.Start.Header = ae.Header{Protocol: execution.AgentExecution, Action: action, OperationID: ids.New(), Fence: j.Attempt.Fence}
			j.Start.Fence.TaskID = p.TaskID
			j.Start.ExecutionKey, err = ae.ExecutionKey(j.Start.TaskRunID, j.Attempt.ID)
			if err != nil {
				return receipt, err
			}
			j.Start.RequestHash, err = ae.RequestHash(j.Start)
			if err != nil {
				return receipt, err
			}
			err = j.advance(path, "start")
		case "start":
			if err = j.command(ctx, c, path, "/api/v1/task-runs", j.Start, &j.Run); err != nil {
				return receipt, err
			}
			err = j.advance(path, "reserve")
		case "reserve":
			// Reserve one model dispatch before handing work to the backend.
			usage := j.Run.Usage
			usage.ModelCalls++
			if err = j.command(ctx, c, path, "/api/v1/task-runs/progress", ax.ProgressRequest{Mutation: j.mutation(), Usage: usage}, &j.Run); err != nil {
				return receipt, err
			}
			err = j.advance(path, "ready")
		case "ready":
			// A saved ready phase is not a lease. Renew with current authority
			// immediately before dispatch, even after replaying an older renew.
			replayed := j.Pending != nil
			for {
				var renewal tasks.Result
				if err = j.command(ctx, c, path, "/api/v1/tasks/renew", j.attemptRef(), &renewal); err != nil {
					return receipt, err
				}
				if renewal.Attempt == nil || renewal.Attempt.ID != j.Attempt.ID || renewal.Attempt.Fence != j.Attempt.Fence {
					return receipt, runnerInvalid("renewal replaced attempt")
				}
				j.Attempt = renewal.Attempt
				if err = j.save(path); err != nil {
					return receipt, err
				}
				if !replayed {
					break
				}
				replayed = false
			}
			var current ax.Record
			response, e := c.Do(ctx, http.MethodGet, "/api/v1/task-runs/"+string(j.Start.TaskRunID), nil, Options{})
			if e != nil {
				return receipt, e
			}
			if e = response.Decode(&current); e != nil {
				return receipt, e
			}
			if current.Run.State != execution.RunRunning || current.Run.CurrentAttemptID != j.Attempt.ID || current.Run.Revision != j.Run.Run.Revision {
				return receipt, errcode.New(errcode.LeaseStale, "runner reservation no longer current")
			}
			// Mark dispatch before the external call; a crash here is not evidence
			// of stop, and reopening the journal never invokes the backend again.
			if err = j.advance(path, "dispatched"); err != nil {
				return receipt, err
			}
			started := time.Now()
			res, runErr := j.generate(ctx, c, path, p, backend)
			// A backend that didn't confirm stop, or a heartbeat with unknown result,
			// must be reconciled; never release an unconfirmed execution.
			if !res.Stopped || j.Pending != nil {
				receipt.State = "unresolved"
				return receipt, errcode.New(errcode.OperationNeedsReconciliation, "backend stop or heartbeat outcome unconfirmed")
			}
			elapsed := j.Run.Usage.WallTimeMS + time.Since(started).Milliseconds()
			if elapsed > p.WallTimeMS {
				return receipt, errcode.New(errcode.BudgetExhausted, "wall time exceeded; reconcile before reusing the task")
			}
			j.Run.Usage.WallTimeMS = elapsed
			// Persist known completion before further remote writes, even if
			// the caller has just cancelled its context.
			j.Observation = res.Observation
			if runErr != nil || !utf8.ValidString(res.Text) || strings.TrimSpace(res.Text) == "" || int64(len(res.Text)) > p.MaxBytes {
				err = j.advance(path, "failed-progress")
			} else {
				j.Text = res.Text
				err = j.advance(path, "success-progress")
			}
		case "dispatched":
			receipt.State = "unresolved"
			return receipt, errcode.New(errcode.OperationNeedsReconciliation, "runner was interrupted during dispatch; verify stop before reusing the task")
		case "success-progress", "failed-progress":
			phase := j.Phase
			if err = j.command(ctx, c, path, "/api/v1/task-runs/progress", ax.ProgressRequest{Mutation: j.mutation(), Usage: j.Run.Usage}, &j.Run); err != nil {
				return receipt, err
			}
			if phase == "failed-progress" {
				err = j.advance(path, "checkpoint")
			} else {
				err = j.advance(path, "push")
			}
		case "checkpoint":
			cp := ae.Checkpoint{Contract: "lantai.checkpoint/v1", ID: ids.New(), TaskRunID: j.Run.Run.ID, AttemptID: j.Attempt.ID,
				Sequence: int64(len(j.Run.Checkpoints) + 1), InputSnapshotDigest: j.Run.Run.Input.Digest, ProfileDigest: j.Run.Run.Profile.Digest,
				BackendVersion: "1.0.0", FormatVersion: "1", ResumeClass: execution.ResumeRestartSafe,
				ArtifactRefs: []ids.PermanentRef{}, CompletedStepIDs: []ids.ID{}, CreatedAt: clock.Format(time.Now())}
			if err = j.command(ctx, c, path, "/api/v1/task-runs/checkpoint", ax.CheckpointRequest{Mutation: j.mutation(), Checkpoint: cp, Stopped: true}, &j.Run); err != nil {
				return receipt, err
			}
			err = j.advance(path, "release")
		case "release":
			var r tasks.Result
			if err = j.command(ctx, c, path, "/api/v1/tasks/release", tasks.ReleaseRequest{AttemptRef: j.attemptRef(), Reason: "bounded text execution failed; budget charged and stopped checkpoint preserved", Stopped: true}, &r); err != nil {
				return receipt, err
			}
			if err = j.advance(path, "checkpointed"); err != nil {
				return receipt, err
			}
			receipt.State = "checkpointed"
			if p.AutoResume && j.Run.Usage.ModelCalls < p.MaxCalls && j.Run.Usage.WallTimeMS < p.WallTimeMS {
				continue
			}
			return receipt, errors.New("text execution failed; confirmed stop and checkpoint saved; re-invoke original plan to resume if budget remains")
		case "checkpointed":
			receipt.State = "checkpointed"
			if j.Run.Usage.ModelCalls >= p.MaxCalls || j.Run.Usage.WallTimeMS >= p.WallTimeMS {
				return receipt, errcode.New(errcode.BudgetExhausted, "original budget exhausted; stopped checkpoint preserved")
			}
			var v tasks.View
			r, e := c.Do(ctx, http.MethodGet, "/api/v1/tasks/"+string(p.TaskID), nil, Options{})
			if e != nil {
				return receipt, e
			}
			if e = r.Decode(&v); e != nil {
				return receipt, e
			}
			if v.Task.ProjectID != p.ProjectID || v.Task.State != "todo" || v.Seat.State != "open" || v.Meta.Round != j.Run.TaskRound ||
				v.Task.Input.Digest != j.Run.Run.Input.Digest || v.Seat.ID != j.Claim.SeatID || len(j.Run.Checkpoints) == 0 {
				return receipt, errcode.New(errcode.OperationNeedsReconciliation, "task changed after checkpoint")
			}
			cp := j.Run.Checkpoints[len(j.Run.Checkpoints)-1]
			j.Start.ResumeFrom = &cp
			j.Claim.ExpectedRevision = v.Seat.Revision
			err = j.advance(path, "claim")
		case "push":
			artifact := j.artifact()
			file := filepath.Join(stateDirectory, artifact.Path)
			if err = WritePrivate(file, []byte(j.Text)); err != nil {
				return receipt, err
			}
			binding, e := json.Marshal(catalog.TaskBinding{TaskID: p.TaskID, AttemptID: j.Attempt.ID, LeaseFence: j.Attempt.Fence.LeaseFence})
			if e != nil {
				return receipt, e
			}
			in := PushInput{ProjectID: string(p.ProjectID), Slug: p.Slug, Task: binding, Content: ContentInput{AssetType: "doc", Rights: p.Rights,
				Files: []InputFile{{Path: artifact.Path, Role: "primary", SHA256: artifact.SHA256, Size: artifact.Size}}, VersionNote: "Bounded text production candidate; adapter entry fingerprint " + string(p.BackendDigest)}}
			r, e := c.Push(ctx, in, stateDirectory, filepath.Join(stateDirectory, "push.json"), false)
			if e != nil {
				return receipt, e
			}
			if e = r.Decode(&j.Version); e != nil {
				return receipt, e
			}
			err = j.advance(path, "candidate")
		case "candidate":
			candidate := ae.ArtifactCandidate{Contract: "lantai.artifact-candidate/v1", ID: j.CandidateID, TaskRunID: j.Run.Run.ID, AttemptID: j.Attempt.ID,
				ManifestDigest: j.Version.ManifestDigest, Files: []ae.ArtifactFile{j.artifact()},
				Purpose: "text production candidate", ProvenanceRefs: []ids.ID{}, LicenseEvidenceRefs: []ids.ID{}, ValidationState: "pending"}
			if err = j.command(ctx, c, path, "/api/v1/task-runs/candidate", ax.CandidateRequest{Mutation: j.mutation(), Candidate: candidate, Ref: j.Version.Ref}, &j.Run); err != nil {
				return receipt, err
			}
			err = j.advance(path, "seal")
		case "seal":
			if err = j.command(ctx, c, path, "/api/v1/task-runs/seal", ax.SealRequest{Mutation: j.mutation(), Outcome: execution.RunExecutionSucceeded, Stopped: true,
				CandidateIDs: []ids.ID{j.CandidateID}, Limitations: []string{"text-only client runner; model call counted at dispatch; not human review"}}, &j.Run); err != nil {
				return receipt, err
			}
			err = j.advance(path, "submit")
		case "submit":
			if err = j.command(ctx, c, path, "/api/v1/tasks/submit", tasks.SubmitRequest{AttemptRef: j.attemptRef(), OutputRefs: []ids.PermanentRef{j.Version.Ref}}, &j.Submit); err != nil {
				return receipt, err
			}
			err = j.advance(path, "submitted")
		case "submitted":
			// A historical receipt is not current authorization or current state.
			var v tasks.View
			r, e := c.Do(ctx, http.MethodGet, "/api/v1/tasks/"+string(p.TaskID), nil, Options{})
			if e != nil {
				return receipt, e
			}
			if e = r.Decode(&v); e != nil {
				return receipt, e
			}
			var run ax.Record
			r, e = c.Do(ctx, http.MethodGet, "/api/v1/task-runs/"+string(j.Start.TaskRunID), nil, Options{})
			if e != nil {
				return receipt, e
			}
			if e = r.Decode(&run); e != nil {
				return receipt, e
			}
			if run.Run.TaskID != p.TaskID || run.Result == nil || run.Run.State != execution.RunExecutionSucceeded || j.Run.Result == nil || run.Result.ResultDigest != j.Run.Result.ResultDigest {
				return receipt, errcode.New(errcode.OperationNeedsReconciliation, "saved result differs from current server")
			}
			artifact := j.artifact()
			if v.Task.ID != p.TaskID || v.Task.ProjectID != p.ProjectID || run.ProjectID != p.ProjectID || run.Run.ID != j.Start.TaskRunID ||
				run.Result.AttemptID != j.Attempt.ID || run.CandidateRefs[j.CandidateID] != j.Version.Ref || len(run.Candidates) != 1 ||
				run.Candidates[0].ID != j.CandidateID || run.Candidates[0].ManifestDigest != j.Version.ManifestDigest ||
				len(run.Candidates[0].Files) != 1 || run.Candidates[0].Files[0] != artifact ||
				!j.Submit.OperationID.Valid() || j.Submit.TaskID != p.TaskID || len(j.Submit.OutputRefs) != 1 || j.Submit.OutputRefs[0] != j.Version.Ref {
				return receipt, errcode.New(errcode.OperationNeedsReconciliation, "saved candidate or submission binding differs")
			}
			receipt.State, receipt.CurrentTaskState, receipt.Version, receipt.Submission = "submitted", string(v.Task.State), &j.Version, &j.Submit
			receipt.AttemptID, receipt.PlanDigest, receipt.InputDigest = j.Attempt.ID, j.PlanDigest, run.Run.Input.Digest
			receipt.Artifact, receipt.Observation, receipt.Execution = &artifact, j.Observation, run.Result
			return receipt, nil
		default:
			return receipt, runnerInvalid("unknown runner phase")
		}
		if err != nil {
			return receipt, err
		}
	}
}

func (j *textRunnerJournal) generate(ctx context.Context, c *Client, path string, p TextProductionPlan, b TextProductionBackend) (TextProductionResult, error) {
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(p.WallTimeMS-j.Run.Usage.WallTimeMS)*time.Millisecond)
	defer cancel()
	type outcome struct {
		result TextProductionResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() { v, e := b.GenerateText(runCtx, p.Brief, p.MaxBytes); done <- outcome{v, e} }()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case v := <-done:
			return v.result, v.err
		case <-runCtx.Done():
			return TextProductionResult{}, fmt.Errorf("backend completion unconfirmed: %w", runCtx.Err())
		case <-tick.C:
			var r tasks.Result
			if e := j.command(runCtx, c, path, "/api/v1/tasks/renew", j.attemptRef(), &r); e != nil {
				return TextProductionResult{}, e
			}
			if r.Attempt == nil || r.Attempt.ID != j.Attempt.ID || r.Attempt.Fence != j.Attempt.Fence {
				return TextProductionResult{}, runnerInvalid("heartbeat replaced the attempt")
			}
			j.Attempt = r.Attempt
			if e := j.save(path); e != nil {
				return TextProductionResult{}, e
			}
		}
	}
}

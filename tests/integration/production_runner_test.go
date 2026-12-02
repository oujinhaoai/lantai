package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	ax "github.com/oujinhaoai/lantai/internal/agent_execution"
	"github.com/oujinhaoai/lantai/internal/cli"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/execution"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	tc "github.com/oujinhaoai/lantai/internal/contract/tasks"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
	"github.com/oujinhaoai/lantai/internal/tasks"
)

type fakeTextProducer struct {
	calls     int
	failOnce  bool
	uncertain bool
}

func (f *fakeTextProducer) Identity() digest.Digest {
	return digest.Of([]byte("synthetic executor v1"))
}
func (f *fakeTextProducer) GenerateText(_ context.Context, brief string, _ int64) (client.TextProductionResult, error) {
	f.calls++
	if f.uncertain {
		return client.TextProductionResult{}, errors.New("uncertain stop")
	}
	if f.failOnce && f.calls == 1 {
		return client.TextProductionResult{Stopped: true}, errors.New("known failure")
	}
	return client.TextProductionResult{Text: "Synthetic production draft: " + brief, Stopped: true}, nil
}

func TestSelectedTextProductionRunner(t *testing.T) {
	e := newEnv(t, storage.Config{}, transfer.Limits{})
	principal, _ := e.agent("runner@synthetic", identity.RoleOwner)
	e.setRole(principal.ID, identity.RoleContributor, true)
	p, err := e.id.GetPrincipal(t.Context(), e.login().Context, principal.ID)
	if err != nil {
		t.Fatal(err)
	}
	issued := e.sudo(&identity.IssueCredential{PrincipalID: p.ID, ExpectedRevision: p.Revision, Scopes: []identity.Scope{identity.ScopeRead, identity.ScopeIngest, identity.ScopeOrganize, identity.ScopeTask}})
	session, err := e.id.ExchangeToken(t.Context(), issued.Secret, identity.SessionRequest{Channel: identity.ChannelCLI})
	if err != nil {
		t.Fatal(err)
	}
	app := reopenApplication(t, e)
	cfg := app.Instance.Config()
	cfg.Listen = operations.ListenConfig{API: "127.0.0.1:0", Transfer: "127.0.0.1:0", Operations: "127.0.0.1:0", Merged: true}
	servers, err := app.StartHTTP(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if e := servers.Shutdown(ctx); e != nil {
			t.Error(e)
		}
	}()
	c, err := client.New(client.Config{BaseURL: "http://" + servers.Addresses.API, SessionToken: session.Token, AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	create := tasks.CreateRequest{ProjectID: e.project.ProjectID, Type: "produce", Title: "synthetic storyboard", Priority: "P2",
		ExpectedOutputs: []tc.OutputRequirement{{Slug: "runner-draft", AssetType: "doc", CandidateCount: 1}}, AcceptanceCriteria: []string{"draft only"}, Role: identity.RoleContributor}
	resp, err := c.Do(t.Context(), http.MethodPost, "/api/v1/tasks", create, client.Options{IdempotencyKey: "create-runner-task"})
	if err != nil {
		t.Fatal(err)
	}
	var created tasks.Result
	if err = resp.Decode(&created); err != nil {
		t.Fatal(err)
	}
	queue, err := c.RunnerQueue(t.Context(), e.project.ProjectID, "", 20)
	if err != nil || len(queue.Items) != 1 || queue.Items[0].TaskID != created.TaskID || queue.Items[0].Selection != "manual_selection_candidate" || !queue.ReadOnly {
		t.Fatalf("queue candidate: %+v %v", queue, err)
	}
	if _, err := c.RunnerQueue(t.Context(), ids.New(), "", 20); err == nil {
		t.Fatal("foreign project queue disclosed")
	}
	if _, err := c.RunnerNodes(t.Context(), e.project.ProjectID, "", 20); err == nil {
		t.Fatal("Agent gained device management read")
	}
	rights, _ := json.Marshal(rightsOwned())
	plan := client.TextProductionPlan{ProjectID: e.project.ProjectID, TaskID: created.TaskID, TaskRevision: created.Revision, Slug: "runner-draft", Brief: "A quiet synthetic landscape.", Rights: rights, BackendDigest: digest.Of([]byte("synthetic executor v1")), WallTimeMS: 30000, MaxBytes: 4096, MaxCalls: 1}
	state := filepath.Join(t.TempDir(), "runner")
	backend := &fakeTextProducer{}
	receipt, err := c.RunTextProduction(t.Context(), plan, state, backend)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.State != "submitted" || receipt.Version == nil || receipt.Submission == nil || backend.calls != 1 {
		t.Fatalf("invalid submission: %#v", receipt)
	}
	second, err := c.RunTextProduction(t.Context(), plan, state, backend)
	if err != nil || second.Version == nil || second.Version.Ref != receipt.Version.Ref || backend.calls != 1 {
		t.Fatalf("replay dispatched again: %#v %v", second, err)
	}
	var run ax.Record
	resp, err = c.Do(t.Context(), http.MethodGet, "/api/v1/task-runs/"+string(receipt.RunID), nil, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = resp.Decode(&run); err != nil || run.Run.State != execution.RunExecutionSucceeded || run.Result == nil || len(run.Candidates) != 1 || run.Usage.ModelCalls != 1 {
		t.Fatalf("run not sealed: %#v %v", run, err)
	}
	var task tasks.View
	resp, err = c.Do(t.Context(), http.MethodGet, "/api/v1/tasks/"+string(created.TaskID), nil, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err = resp.Decode(&task); err != nil || task.Task.State != "submitted" {
		t.Fatalf("submission must not imply approval: %#v %v", task, err)
	}
	journalPath := filepath.Join(state, "runner.json")
	journalBefore, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	status, err := c.InspectTextRunner(t.Context(), state)
	if err != nil || status.Guidance != "await_human_review" || status.RunState != "execution_succeeded" || status.ServerUsage == nil || status.ServerUsage.ModelCalls != 1 || status.TaskState != "submitted" || !status.ReadOnly {
		t.Fatalf("status: %+v %v", status, err)
	}
	queue, err = c.RunnerQueue(t.Context(), e.project.ProjectID, "", 1)
	if err != nil || len(queue.Items) != 1 || queue.Items[0].Selection != "await_human_review" || queue.Complete || queue.NextCursor != created.TaskID {
		t.Fatalf("queue after submit: %+v %v", queue, err)
	}
	origin := "http://" + servers.Addresses.API
	sessionFile := filepath.Join(t.TempDir(), "session.json")
	writeJSON(t, sessionFile, map[string]string{"schema": "lantai.client-session/v1", "origin": origin, "token": session.Token})
	for _, args := range [][]string{{"runner", "queue", "--project", string(e.project.ProjectID)}, {"runner", "status", "--state", state}} {
		var stdout, stderr bytes.Buffer
		args = append(args, "--server", origin, "--allow-http", "--session-file", sessionFile)
		if code := cli.Run(t.Context(), args, &stdout, &stderr); code != 0 || !bytes.Contains(stdout.Bytes(), []byte(created.TaskID)) || bytes.Contains(stdout.Bytes(), []byte(plan.Brief)) || bytes.Contains(stdout.Bytes(), []byte(session.Token)) {
			t.Fatalf("runner CLI %d %s", code, stderr.String())
		}
	}
	journalAfter, err := os.ReadFile(journalPath)
	if err != nil || !bytes.Equal(journalBefore, journalAfter) || backend.calls != 1 {
		t.Fatal("inspection mutated runner journal or dispatched")
	}
	for _, tc := range []struct {
		name      string
		uncertain bool
		auto      bool
	}{
		{name: "resume"}, {name: "uncertain", uncertain: true}, {name: "auto_resume", auto: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			create.ExpectedOutputs[0].Slug = "runner-" + tc.name
			resp, err := c.Do(t.Context(), http.MethodPost, "/api/v1/tasks", create, client.Options{IdempotencyKey: "create-" + tc.name})
			if err != nil {
				t.Fatal(err)
			}
			var created tasks.Result
			if err = resp.Decode(&created); err != nil {
				t.Fatal(err)
			}
			local := plan
			local.TaskID, local.TaskRevision, local.Slug, local.MaxCalls = created.TaskID, created.Revision, create.ExpectedOutputs[0].Slug, 2
			local.AutoResume = tc.auto
			state := filepath.Join(t.TempDir(), "runner")
			backend := &fakeTextProducer{failOnce: true, uncertain: tc.uncertain}
			first, err := c.RunTextProduction(t.Context(), local, state, backend)
			if tc.auto {
				if err != nil || first.State != "submitted" || backend.calls != 2 {
					t.Fatal("opt-in automatic recovery failed", first, err)
				}
				return
			}
			if err == nil || backend.calls != 1 {
				t.Fatalf("expected interrupted run: %#v %v", first, err)
			}
			observed, err := c.InspectTextRunner(t.Context(), state)
			if err != nil || observed.ServerUsage == nil || observed.ServerUsage.ModelCalls != 1 {
				t.Fatalf("interrupted status: %+v %v", observed, err)
			}
			if tc.uncertain && observed.Guidance != "reconciliation_required_no_automatic_redispatch" {
				t.Fatalf("uncertain state hidden: %+v", observed)
			}
			if !tc.uncertain && observed.Guidance != "operator_review_original_checkpoint_and_budget" {
				t.Fatalf("checkpoint state hidden: %+v", observed)
			}
			next, err := c.RunTextProduction(t.Context(), local, state, backend)
			if tc.uncertain {
				if err == nil || backend.calls != 1 {
					t.Fatalf("uncertain dispatch retried: %#v %v", next, err)
				}
				return
			}
			if first.State != "checkpointed" || next.State != "submitted" || err != nil || backend.calls != 2 || first.RunID != next.RunID {
				t.Fatalf("resume did not preserve run: %#v %#v %v", first, next, err)
			}
			var run ax.Record
			resp, err = c.Do(t.Context(), http.MethodGet, "/api/v1/task-runs/"+string(next.RunID), nil, client.Options{})
			if err != nil {
				t.Fatal(err)
			}
			if err = resp.Decode(&run); err != nil || run.Usage.ModelCalls != 2 || len(run.Checkpoints) != 1 || run.Run.State != execution.RunExecutionSucceeded {
				t.Fatalf("resume reset budget: %#v %v", run, err)
			}
		})
	}

	t.Run("actual_hermes_isolated_model_fixture", func(t *testing.T) {
		python, source := os.Getenv("LANTAI_HERMES_PYTHON"), os.Getenv("LANTAI_HERMES_SOURCE")
		if python == "" || source == "" {
			t.Skip("explicit isolated Hermes installation required")
		}
		var calls atomic.Int32
		model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
				fmt.Fprint(w, `{"object":"list","data":[{"id":"synthetic-text","object":"model"}]}`)
				return
			}
			if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
				http.Error(w, "unsupported", 400)
				return
			}
			var in struct {
				Tools  []json.RawMessage
				Stream bool
			}
			if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.Tools) != 0 || !in.Stream {
				t.Error("Hermes request must have zero tools and use expected protocol")
				http.Error(w, "invalid", 400)
				return
			}
			calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: "+`{"id":"chatcmpl-synthetic","object":"chat.completion.chunk","created":1,"model":"synthetic-text","choices":[{"index":0,"delta":{"role":"assistant","content":"A quiet synthetic landscape with soft morning light."},"finish_reason":null}]}`+"\n\n")
			fmt.Fprint(w, "data: "+`{"id":"chatcmpl-synthetic","object":"chat.completion.chunk","created":1,"model":"synthetic-text","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":12,"total_tokens":32}}`+"\n\ndata: [DONE]\n\n")
		}))
		defer model.Close()
		create.ExpectedOutputs[0].Slug = "runner-hermes"
		resp, err := c.Do(t.Context(), http.MethodPost, "/api/v1/tasks", create, client.Options{IdempotencyKey: "create-hermes-runner"})
		if err != nil {
			t.Fatal(err)
		}
		var created tasks.Result
		if err = resp.Decode(&created); err != nil {
			t.Fatal(err)
		}
		local := plan
		local.TaskID, local.TaskRevision, local.Slug, local.BackendDigest, local.WallTimeMS = created.TaskID, created.Revision, create.ExpectedOutputs[0].Slug, "", 60000
		cfg := client.HermesTextConfig{Python: python, Source: source, Model: "synthetic-text", ProviderURL: model.URL + "/v1"}
		dir := t.TempDir()
		input := filepath.Join(dir, "plan.json")
		if err = client.SaveState(input, map[string]any{"plan": local, "hermes": cfg}); err != nil {
			t.Fatal(err)
		}
		t.Setenv("LANTAI_SESSION_TOKEN", session.Token)
		args := []string{"runner", "text", "--input", input, "--state", filepath.Join(dir, "runner"), "--server", c.Origin(), "--allow-http"}
		var stdout, stderr bytes.Buffer
		if code := invokeRunnerCLI(t, args, &stdout, &stderr); code != 0 {
			t.Fatalf("actual Hermes runner CLI returned %d: %s", code, stderr.String())
		}
		var receipt client.TextProductionReceipt
		if err = json.Unmarshal(stdout.Bytes(), &receipt); err != nil || receipt.State != "submitted" || calls.Load() != 1 {
			t.Fatalf("actual Hermes result incomplete: %v / %d", err, calls.Load())
		}
		stdout.Reset()
		stderr.Reset()
		if code := invokeRunnerCLI(t, args, &stdout, &stderr); code != 0 || calls.Load() != 1 {
			t.Fatalf("actual Hermes replay dispatched again: %d %s", code, stderr.String())
		}
	})

}

func invokeRunnerCLI(t *testing.T, args []string, stdout, stderr *bytes.Buffer) int {
	t.Helper()
	binary := os.Getenv("LANTAI_RUNNER_BINARY")
	if binary == "" {
		return cli.Run(t.Context(), args, stdout, stderr)
	}
	cmd := exec.CommandContext(t.Context(), binary, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if err == nil {
		return 0
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	t.Fatal(err)
	return -1
}

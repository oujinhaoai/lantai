package integration

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	tc "github.com/oujinhaoai/lantai/internal/contract/tasks"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/jobs"
	"github.com/oujinhaoai/lantai/internal/node"
	"github.com/oujinhaoai/lantai/internal/tasks"
	"github.com/oujinhaoai/lantai/internal/workflow"
	"github.com/oujinhaoai/lantai/tests/fixtures/media"
)

type boardFile struct {
	ids.PermanentRef
	ManifestDigest digest.Digest `json:"manifest_digest"`
	Path           string        `json:"path"`
	SHA256         string        `json:"sha256"`
}

type boardShot struct {
	ID        string    `json:"shot_id"`
	Order     int       `json:"order"`
	Revision  int       `json:"revision"`
	Plate     boardFile `json:"plate"`
	Audio     boardFile `json:"audio"`
	Recipe    boardFile `json:"recipe"`
	Candidate boardFile `json:"candidate"`
	Flow      ids.ID    `json:"flow_id"`
	Task      ids.ID    `json:"task_id"`
	Attempt   ids.ID    `json:"attempt_id"`
	Target    ids.ID    `json:"target_id"`
}

// 合成静帧只用于核对固定输入与两版差异。返工后纸船移到灯下。
func boardFrame(t *testing.T, shot, revision int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 160, 90))
	fill := func(x, y, w, h int, c color.RGBA) {
		draw.Draw(img, image.Rect(x, y, x+w, y+h), image.NewUniform(c), image.Point{}, draw.Src)
	}
	fill(0, 0, 160, 90, color.RGBA{19, 34, 64, 255})
	fill(0, 50, 160, 40, color.RGBA{25, 80, 110, 255})
	lamp := color.RGBA{255, 201, 96, 255}
	fill(112, 23, 10, 16, lamp)
	for i := 0; i < 5; i++ {
		fill(111+i, 52+6*i, 12-2*i, 1, lamp)
	}
	if revision > 0 {
		x := 25 + (shot-1)*53 + (revision-1)*38
		for i := 0; i < 10; i++ {
			paper := color.RGBA{255, 244, 220, 255}
			fill(x-16+i, 60+i, 32-2*i, 1, paper)
			fill(x-i, 49+i, 1+i, 1, paper)
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func (f *appFlow) boardAsset(slug string, kind manifest.AssetType, path string, data []byte, previous boardFile, binding *catalog.TaskBinding, uses ...boardFile) boardFile {
	f.t.Helper()
	req := catalog.VersionRequest{Who: f.maker, IdempotencyKey: f.key(), UploadID: f.upload(f.maker, data), AssetID: previous.AssetID, BaseVersionID: previous.VersionID, Task: binding,
		Content: catalog.ContentInput{AssetType: kind, Files: []manifest.InputFile{{Path: path, Role: "primary", Size: int64(len(data)), SHA256: shaOf(data)}}}}
	if previous.AssetID == "" {
		req.Slug, req.Content.Rights = slug, rightsOwned()
	}
	for _, u := range uses {
		req.Content.Uses = append(req.Content.Uses, catalog.DeclaredUse{AssetID: u.AssetID, VersionID: u.VersionID, Relation: "uses"})
	}
	v, err := f.app.Catalog.CommitVersion(f.t.Context(), req)
	if err != nil || v.DescriptionPending {
		f.t.Fatal("commit board asset", slug, err)
	}
	return boardFile{v.Ref, v.ManifestDigest, path, shaOf(data)}
}

func (f *appFlow) boardDefinition() (ids.PermanentRef, ids.PermanentRef) {
	f.t.Helper()
	producer, err := f.app.Extensions.Producer(f.t.Context(), "org.lantai.corecheck.manifest")
	if err != nil {
		f.t.Fatal(err)
	}
	base := f.approvedProfile("board/bootstrap", profileDocument("board-bootstrap", producer), ids.PermanentRef{})
	p := profileDocument("board-image", producer)
	p.AssetTypes = append(p.AssetTypes, manifest.TypeImage)
	p.QARequired = true
	profile := f.approvedProfile("board/profile", p, base.Ref)
	def, err := workflow.BuiltinDefinition("create")
	if err != nil {
		f.t.Fatal(err)
	}
	def.Version, def.ParallelQA = 2, true
	def.Steps[2].Task.Criteria = []string{"Inspect the paper boat silhouette"}
	def.Steps = slices.Insert(def.Steps, 3, workflow.StepDef{Key: "qa_script", Kind: "task", Task: &workflow.TaskStepDef{
		Type: "qa", Role: identity.RoleChecker, DistinctFrom: "produce", Criteria: []string{"Check shot name against the script"}}})
	definition := f.config(f.owner, "board/flow", map[string]any{"flow_definition": def})
	return definition.Ref, profile.Ref
}

func (f *appFlow) boardCheck(s boardShot) {
	f.t.Helper()
	ctx := f.t.Context()
	f.sync()
	f.dispatch()
	check := f.latest(f.flow(s.Flow), "check").StepRun
	if len(check.JobIDs) != 1 || !slices.Equal(check.Input.Refs, []ids.PermanentRef{s.Candidate.PermanentRef}) {
		f.t.Fatal("wrong corecheck candidate")
	}
	job, err := f.app.Jobs.Read(ctx, f.worker, check.JobIDs[0])
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err = f.app.Nodes.Observe(ctx, f.worker, f.key(), node.Observation{ProjectID: f.project.ProjectID, Capabilities: []string{"org.lantai.corecheck.manifest"}, Slots: 1}); err != nil {
		f.t.Fatal(err)
	}
	job, err = f.app.Jobs.Run(ctx, f.worker, f.key(), jobs.Control{JobID: job.ID, ExpectedRevision: job.Revision})
	if err != nil || job.State != "succeeded" || len(job.Evidence) != 4 {
		f.t.Fatal("board corecheck", job.State, job.Failure, err)
	}
	if n, err := f.flows.SyncJobs(ctx, f.owner, 10); err != nil || n != 1 {
		f.t.Fatal("sync board checks", n, err)
	}
	f.dispatch()
}

// 两个独立的制作 Flow，共享剧本。只有测试夹具能以合成人类身份作出明确决定。
func TestTwoShotBoardCLI(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for CLI sample")
	}
	bin := buildConsistencyCLI(t)
	for _, verdict := range []string{"approve", "reject"} {
		t.Run(verdict, func(t *testing.T) {
			runTwoShotBoard(t, python, bin, verdict)
		})
	}
}

func runTwoShotBoard(t *testing.T, python, bin, verdict string) {
	ctx := t.Context()
	f := newAppFlow(t)
	second := f.taskAgent("script-check@synthetic", identity.RoleChecker)
	definition, profile := f.boardDefinition()
	project := f.project.ProjectID
	scene := func() map[string]any {
		return map[string]any{"series_id": "paper-boat", "episode_id": "episode-01", "scene_id": "scene-01"}
	}
	text := scene()
	text["shots"] = []map[string]any{
		{"shot_id": "shot-01", "order": 1, "line": "她把纸船放入河中，轻声说：“沿着灯光走。”"},
		{"shot_id": "shot-02", "order": 2, "line": "纸船停在对岸的灯下。岸边传来一声“到了”。"},
	}
	script := f.boardAsset("board/script", manifest.TypeDoc, "script.json", mustJSON(text), boardFile{}, nil)
	deliver := func(s boardShot) boardShot {
		t.Helper()
		slug := "board/" + s.ID
		if s.Revision == 0 {
			s.Plate = f.boardAsset(slug+"/plate", manifest.TypeImage, "plate.png", boardFrame(t, s.Order, 0), boardFile{}, nil)
			s.Audio = f.boardAsset(slug+"/audio", manifest.TypeAudio, "cue.wav", media.PCM24Stereo(media.PCM24Rate, s.Order == 2), boardFile{}, nil)
			recipe := map[string]any{"shot_id": s.ID, "mode": "synthetic_still", "purpose": "production", "width": 160, "height": 90, "inputs": map[string]boardFile{"script": script, "plate": s.Plate, "audio": s.Audio}}
			s.Recipe = f.boardAsset(slug+"/recipe", manifest.TypeConfig, "recipe.json", mustJSON(recipe), boardFile{}, nil, script, s.Plate, s.Audio)
			r, err := f.flows.Start(ctx, f.owner, f.key(), workflow.StartRequest{ProjectID: project, DefinitionRef: definition, ProfileRef: profile,
				InputRefs: []ids.PermanentRef{script.PermanentRef, s.Plate.PermanentRef, s.Audio.PermanentRef, s.Recipe.PermanentRef}, Title: s.ID,
				AcceptanceCriteria: []string{"Match the boat position in this shot's script"},
				ExpectedOutputs:    []tc.OutputRequirement{{Slug: slug + "/frame", AssetType: "image", CandidateCount: 1}}})
			if err != nil {
				t.Fatal(err)
			}
			s.Flow = r.FlowID
			f.dispatch()
			s.Task = f.latest(f.flow(s.Flow), "produce").StepRun.TaskIDs[0]
		}
		a := f.claim(f.maker, s.Task)
		s.Revision++
		s.Attempt = a.ID
		s.Candidate = f.boardAsset(slug+"/frame", manifest.TypeImage, "candidate.png", boardFrame(t, s.Order, s.Revision), s.Candidate, bindTo(s.Task, a), script, s.Plate, s.Audio, s.Recipe)
		if _, err := f.tasks.Submit(ctx, f.maker, f.key(), tasks.SubmitRequest{AttemptRef: attemptRef(f.flowEnv, s.Task, a), OutputRefs: []ids.PermanentRef{s.Candidate.PermanentRef}}); err != nil {
			t.Fatal(err)
		}
		f.boardCheck(s)
		f.qaByKey(s.Flow, "qa", f.checker, "pass")
		f.sync()
		if f.flow(s.Flow).Meta.ReviewTargetID != "" {
			t.Fatal("review before both QA results")
		}
		f.qaByKey(s.Flow, "qa_script", second, "pass")
		f.sync()
		f.dispatch()
		v := f.flow(s.Flow)
		if v.ParallelQA.State != "all_passed" || v.Meta.ProductionRound != s.Revision || !v.Meta.ReviewTargetID.Valid() || s.Target == v.Meta.ReviewTargetID {
			t.Fatal("wrong QA round or target")
		}
		s.Target = v.Meta.ReviewTargetID
		return s
	}
	first := deliver(boardShot{ID: "shot-01", Order: 1})
	old := deliver(boardShot{ID: "shot-02", Order: 2})
	save := func(slug string, prev boardFile, a, b boardShot) boardFile {
		t.Helper()
		doc := scene()
		doc["revision"], doc["script"], doc["shots"] = b.Revision, script, []boardShot{a, b}
		return f.boardAsset(slug, manifest.TypeConfig, "board.json", mustJSON(doc), prev, nil, script, a.Recipe, a.Candidate, b.Recipe, b.Candidate)
	}
	original := save("board/cut", boardFile{}, first, old)
	var alternate boardFile
	if verdict == "approve" {
		alternate = save("board/alternate", boardFile{}, first, old)
	}
	root := assetRealTempDir(t)
	origin := "http://" + assetRemoteServers(t, f.app).Addresses.API
	human := f.login()
	session := filepath.Join(root, "session.json")
	writeJSON(t, session, map[string]string{"schema": "lantai.client-session/v1", "origin": origin, "token": human.Token})
	open := func(name string, board, previous boardFile, fail string) map[string]any {
		t.Helper()
		sel := map[string]any{"project_id": project, "board": board}
		if previous.AssetID != "" {
			sel["previous"] = previous
		}
		input := filepath.Join(root, name+".json")
		writeJSON(t, input, sel)
		cmd := exec.CommandContext(ctx, python, "../../scripts/shot-board.py", "--lantai", bin, "--server", origin, "--session-file", session, "--selection", input, "--directory", filepath.Join(root, name))
		cmd.Env = consistencyEnv()
		raw, err := cmd.CombinedOutput()
		if bytes.Contains(raw, []byte(root)) || bytes.Contains(raw, []byte(human.Token)) {
			t.Fatal("sensitive CLI output")
		}
		if (err != nil) != (fail != "") || !bytes.Contains(raw, []byte(fail)) {
			t.Fatalf("open %s: %v %s", name, err, raw)
		}
		if fail != "" {
			return nil
		}
		return consistencyJSON(t, raw)
	}
	check := func(doc map[string]any, b boardShot, one, two string) {
		t.Helper()
		shots := doc["shots"].([]any)
		if len(shots) != 2 {
			t.Fatal("missing shot")
		}
		for i, want := range []boardShot{first, b} {
			got := shots[i].(map[string]any)
			var candidate boardFile
			if err := json.Unmarshal(mustJSON(got["candidate"]), &candidate); err != nil || candidate != want.Candidate || got["shot_id"] != want.ID || got["order"] != float64(want.Order) || got["technical_qa"] != "all_passed" || got["human_review"] != []string{one, two}[i] {
				t.Fatal("incorrect fixed shot or verdict", got, err)
			}
		}
		t.Logf("shot-01 v1 %s, shot-02 v%d %s, both technical QA passed", one, b.Revision, two)
	}
	check(open("original", original, boardFile{}, ""), old, "submitted", "submitted")
	if err := os.Rename(filepath.Join(root, "original", "materials", "shot-02", "audio", "cue.wav"), filepath.Join(root, "missing.wav")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, bin, "asset", "workset", "audit", "--input", filepath.Join(root, "original", "materials-receipt.json"), "--directory", filepath.Join(root, "original", "materials"))
	cmd.Env = consistencyEnv()
	raw, err := cmd.Output()
	audit := consistencyJSON(t, raw)
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 4 || audit["complete"] != false || audit["missing_count"] != float64(1) {
		t.Fatal("missing cue accepted", err)
	}
	if verdict == "approve" {
		mixed := old
		mixed.Target = first.Target
		open("targets", save("board/targets", boardFile{}, first, mixed), boardFile{}, "两个镜头引用冲突")
		wrong := old
		wrong.Candidate = old.Plate
		open("versions", save("board/versions", boardFile{}, first, wrong), boardFile{}, "审定目标")
		broken := old
		broken.Audio.SHA256 = old.Plate.SHA256
		open("audio", save("board/audio-mismatch", boardFile{}, first, broken), boardFile{}, "固定摘要")
	}
	f.decide(first.Target, "approve")
	f.sync()
	// 明确停在批准后；下一次派发只处理第二镜头。
	before := f.flow(first.Flow)
	if _, err = f.flows.Pause(ctx, f.owner, f.key(), workflow.FlowRef{ProjectID: project, FlowID: first.Flow, ExpectedRevision: before.Flow.Revision, Reason: "hold before publication"}); err != nil {
		t.Fatal(err)
	}
	held := f.flow(first.Flow)
	approved, err := f.ledger.VersionControl(ctx, first.Candidate.VersionID)
	if err != nil || approved.ReviewState != "approved" || !approved.EffectiveReviewID.Valid() {
		t.Fatal("missing first approval", err)
	}
	f.decide(old.Target, "return")
	check(open("returned", original, boardFile{}, ""), old, "approved", "changes_requested")
	f.sync()
	f.dispatch()
	f.dispatch()
	current := deliver(old)
	revised := save("", original, first, current)
	if verdict == "approve" {
		open("stale", original, boardFile{}, "当前制作轮次")
		open("missing", revised, boardFile{}, "前版")
		wrong := original
		wrong.SHA256 = revised.SHA256
		open("wrong", revised, wrong, "固定摘要")
		changed := first
		changed.Attempt = old.Attempt
		open("overwrite", save("", alternate, changed, current), alternate, "前序镜头被改写")
	}
	status := open("revised", revised, original, "")
	check(status, current, "approved", "submitted")
	pair := status["comparison"].(map[string]any)
	if pair["before_sha256"] != old.Candidate.SHA256 || pair["after_sha256"] != current.Candidate.SHA256 || pair["human_review"] != "changes_requested" {
		t.Fatal("wrong comparison")
	}
	art, err := os.ReadFile(filepath.Join(root, "revised", "comparison.png"))
	if err != nil || pair["artifact_sha256"] != shaOf(art) {
		t.Fatal("missing comparison", err)
	}
	comparison, err := png.Decode(bytes.NewReader(art))
	if err != nil || comparison.Bounds() != image.Rect(0, 0, 328, 90) {
		t.Fatal("expected left and right frames", err)
	}
	for i, shot := range []boardShot{old, current} {
		frame, err := png.Decode(bytes.NewReader(boardFrame(t, shot.Order, shot.Revision)))
		if err != nil {
			t.Fatal(err)
		}
		for y := 0; y < 90; y++ {
			for x := 0; x < 160; x++ {
				if color.RGBAModel.Convert(comparison.At(x+i*168, y)) != color.RGBAModel.Convert(frame.At(x, y)) {
					t.Fatal("comparison changed or reversed fixed candidates")
				}
			}
		}
	}
	f.decide(current.Target, verdict)
	f.sync()
	state := "approved"
	if verdict == "reject" {
		state = "rejected"
		if v := f.flow(current.Flow); v.Flow.State != "failed" || v.Meta.Failure != "review_rejected" || v.Meta.ProductionRound != 2 {
			t.Fatal("reject must terminate the second flow")
		}
	}
	check(open("final", revised, original, ""), current, "approved", state)
	now, err := f.ledger.VersionControl(ctx, first.Candidate.VersionID)
	if err != nil || now != approved || held.Flow.Revision != f.flow(first.Flow).Flow.Revision {
		t.Fatal("shot-01 changed during shot-02 rework", err)
	}
	for _, s := range []boardShot{first, current} {
		ac, err := f.ledger.AssetControl(ctx, s.Candidate.AssetID)
		if err != nil || ac.PublishedVersionID != "" {
			t.Fatal("unexpected publication", err)
		}
	}
}

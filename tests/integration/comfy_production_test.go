package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/operations"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
)

func productionPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 6), B: 72, A: 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type comfyMock struct {
	t         *testing.T
	directory string
	result    []byte
	missing   bool
	queued    bool
	mu        sync.Mutex
	calls     int
	id        string
	graph     json.RawMessage
}

func (m *comfyMock) count() int { m.mu.Lock(); defer m.mu.Unlock(); return m.calls }

func (m *comfyMock) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/system_stats":
		fmt.Fprint(w, `{"system":{"comfyui_version":"0.42.5"}}`)
	case r.URL.Path == "/object_info/LoadImage":
		fmt.Fprint(w, `{"LoadImage":{"input":{"required":{"image":[["synthetic.png"]]}}}}`)
	case r.URL.Path == "/object_info/CheckpointLoaderSimple":
		fmt.Fprint(w, `{"CheckpointLoaderSimple":{"input":{"required":{"ckpt_name":[["synthetic.safetensors"]]}}}}`)
	case r.URL.Path == "/prompt" && r.Method == http.MethodPost:
		var body struct {
			PromptID string          `json:"prompt_id"`
			Prompt   json.RawMessage `json:"prompt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			m.t.Error(err)
			http.Error(w, "invalid", 400)
			return
		}
		m.calls++
		m.id, m.graph = body.PromptID, body.Prompt
		if err := os.MkdirAll(filepath.Join(m.directory, "output"), 0700); err != nil {
			m.t.Error(err)
			return
		}
		if err := os.WriteFile(filepath.Join(m.directory, "output", "lantai-"+m.id+"_00001_.png"), m.result, 0600); err != nil {
			m.t.Error(err)
			return
		}
		// Accepted/rendered, but the submit response is lost. If this client
		// naively re-POSTs, calls will exceed one even with identical UUID.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			m.t.Error(err)
			return
		}
		conn.Close()
	case r.URL.Path == "/queue":
		if m.queued && m.id != "" {
			_ = json.NewEncoder(w).Encode(map[string]any{"queue_running": [][]any{{0, m.id, m.graph, map[string]any{}, []string{"3"}}}, "queue_pending": []any{}})
		} else {
			fmt.Fprint(w, `{"queue_running":[],"queue_pending":[]}`)
		}
	case strings.HasPrefix(r.URL.Path, "/history/"):
		if m.missing || m.queued || m.id == "" {
			fmt.Fprint(w, "{}")
			return
		}
		out := map[string]any{m.id: map[string]any{
			"prompt":  []any{0, m.id, m.graph, map[string]any{}, []string{"3"}},
			"status":  map[string]any{"status_str": "success", "completed": true},
			"outputs": map[string]any{"3": map[string]any{"images": []map[string]any{{"filename": "lantai-" + m.id + "_00001_.png", "subfolder": "", "type": "output"}}}},
		}}
		_ = json.NewEncoder(w).Encode(out)
	default:
		http.Error(w, "unsupported", 404)
	}
}

func TestComfyProductionReconcileAndArchive(t *testing.T) {
	e := newEnv(t, storage.Config{}, transfer.Limits{})
	principal, _ := e.agent("comfy-production@synthetic", identity.RoleOwner)
	e.setRole(principal.ID, identity.RoleContributor, true)
	p, err := e.id.GetPrincipal(t.Context(), e.login().Context, principal.ID)
	if err != nil {
		t.Fatal(err)
	}
	issue := e.sudo(&identity.IssueCredential{PrincipalID: p.ID, ExpectedRevision: p.Revision, Scopes: []identity.Scope{identity.ScopeRead, identity.ScopeIngest, identity.ScopeTask}})
	session, err := e.id.ExchangeToken(t.Context(), issue.Secret, identity.SessionRequest{Channel: identity.ChannelCLI})
	if err != nil {
		t.Fatal(err)
	}
	original := productionPNG(t, 8, 8)
	result := productionPNG(t, 64, 48)
	graph := []byte(`{"1":{"class_type":"LoadImage","inputs":{"image":"synthetic.png"}},"2":{"class_type":"ImageScale","inputs":{"image":["1",0],"upscale_method":"nearest-exact","width":64,"height":48,"crop":"disabled"}},"3":{"class_type":"SaveImage","inputs":{"images":["2",0],"filename_prefix":"original"}}}`)
	fixture := func(slug, path string, assetType manifest.AssetType, data []byte) catalog.VersionResult {
		v, err := e.catalog.CommitVersion(t.Context(), catalog.VersionRequest{Who: session.Context, IdempotencyKey: e.key(), UploadID: e.upload(session.Context, data), Slug: slug, Content: catalog.ContentInput{AssetType: assetType, Rights: rightsOwned(), Files: []manifest.InputFile{{Path: path, Role: "primary", SHA256: shaOf(data), Size: int64(len(data))}}}})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	wf := fixture("comfy-workflow", "workflow.json", manifest.TypeConfig, graph)
	source := fixture("comfy-source", "synthetic.png", manifest.TypeImage, original)
	newer := productionPNG(t, 10, 10)
	if _, err = e.catalog.CommitVersion(t.Context(), catalog.VersionRequest{Who: session.Context, IdempotencyKey: e.key(), UploadID: e.upload(session.Context, newer), AssetID: source.AssetID, BaseVersionID: source.VersionID, Content: catalog.ContentInput{AssetType: manifest.TypeImage, Files: []manifest.InputFile{{Path: "synthetic.png", Role: "primary", SHA256: shaOf(newer), Size: int64(len(newer))}}}}); err != nil {
		t.Fatal(err)
	}
	model := fixture("comfy-model", "synthetic.safetensors", manifest.TypeModel, []byte("synthetic model marker; not actual weights"))
	modelGraph := []byte(`{"1":{"class_type":"CheckpointLoaderSimple","inputs":{"ckpt_name":"synthetic.safetensors"}},"2":{"class_type":"EmptyLatentImage","inputs":{"width":64,"height":48,"batch_size":1}},"4":{"class_type":"CLIPTextEncode","inputs":{"text":"synthetic landscape","clip":["1",1]}},"5":{"class_type":"KSampler","inputs":{"model":["1",0],"positive":["4",0],"negative":["4",0],"latent_image":["2",0],"seed":42,"steps":2,"cfg":1,"sampler_name":"euler","scheduler":"normal","denoise":1}},"6":{"class_type":"VAEDecode","inputs":{"samples":["5",0],"vae":["1",2]}},"3":{"class_type":"SaveImage","inputs":{"images":["6",0],"filename_prefix":"original"}}}`)
	mwf := fixture("comfy-model-workflow", "workflow.json", manifest.TypeConfig, modelGraph)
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
		if err := servers.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	target, _ := url.Parse("http://" + servers.Addresses.API)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var loseArchive atomic.Bool
	var lostArchive catalog.VersionResult
	var lostArchiveMu sync.Mutex
	proxy.ModifyResponse = func(resp *http.Response) error {
		if strings.HasSuffix(resp.Request.URL.Path, "/commit") && resp.StatusCode == 201 && loseArchive.Swap(false) {
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				return err
			}
			lostArchiveMu.Lock()
			defer lostArchiveMu.Unlock()
			if err = json.Unmarshal(raw, &lostArchive); err != nil {
				return err
			}
			return errors.New("synthetic archive response lost")
		}
		return nil
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(502) }
	gateway := httptest.NewServer(proxy)
	defer gateway.Close()
	c, err := client.New(client.Config{BaseURL: gateway.URL, SessionToken: session.Token, AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	rights, _ := json.Marshal(rightsOwned())
	for _, test := range []struct {
		name                               string
		missing, model, queue, archiveLoss bool
	}{{"lost_response", false, false, false, false}, {"history_lost", true, false, false, false}, {"model_binding_fixture", false, true, false, false}, {"queue_then_restart", false, false, true, false}, {"archive_response_loss", false, false, false, true}} {
		t.Run(test.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			directory, state := filepath.Join(base, "runtime"), filepath.Join(base, "state")
			mock := &comfyMock{t: t, directory: directory, result: result, missing: test.missing, queued: test.queue}
			server := httptest.NewServer(mock)
			defer server.Close()
			entries := []client.WorksetEntry{{AssetID: string(wf.AssetID), VersionID: string(wf.VersionID), Destination: "scene"}, {AssetID: string(source.AssetID), VersionID: string(source.VersionID), Destination: "input"}}
			if test.model {
				entries = []client.WorksetEntry{{AssetID: string(mwf.AssetID), VersionID: string(mwf.VersionID), Destination: "scene"}, {AssetID: string(model.AssetID), VersionID: string(model.VersionID), Destination: "models/checkpoints"}}
			}
			plan := client.ComfyProductionPlan{ProjectID: e.project.ProjectID, Workset: client.WorksetInput{Schema: client.WorksetSchema, Entries: entries, Entrypoints: []string{"scene/workflow.json"}}, Workflow: "scene/workflow.json", Endpoint: server.URL, Version: "0.42.5", Slug: "comfy-" + test.name, Rights: rights, MaxInputBytes: 1 << 20, MaxOutputBytes: 1 << 20, Width: 64, Height: 48, WaitMS: 1000}
			if test.archiveLoss {
				loseArchive.Store(true)
			}
			receipt, err := c.RunComfyProduction(t.Context(), plan, directory, state)
			if test.archiveLoss {
				lostArchiveMu.Lock()
				acceptedArchive := lostArchive
				lostArchiveMu.Unlock()
				if err == nil || receipt.State != "archive" || !acceptedArchive.VersionID.Valid() || mock.count() != 1 {
					t.Fatalf("archive fault not exercised: %+v %v", receipt, err)
				}
				receipt, err = c.RunComfyProduction(t.Context(), plan, directory, state)
				if err != nil || receipt.Version == nil || receipt.Version.Ref != acceptedArchive.Ref || mock.count() != 1 {
					t.Fatalf("archive retry did not preserve accepted version: %+v %v", receipt, err)
				}
			}
			if test.queue {
				if err == nil || mock.count() != 1 {
					t.Fatal("queued render unexpectedly accepted")
				}
				mock.mu.Lock()
				mock.queued, mock.missing = false, true
				mock.mu.Unlock()
				again, err := c.RunComfyProduction(t.Context(), plan, directory, state)
				if errcode.CodeOf(err) != errcode.OperationNeedsReconciliation || again.State != "unresolved" || again.PromptID != receipt.PromptID || mock.count() != 1 {
					t.Fatal("runtime restart was treated as unexecuted", again, err)
				}
				return
			}
			if test.missing {
				if errcode.CodeOf(err) != errcode.OperationNeedsReconciliation || receipt.State != "unresolved" || len(receipt.ObservedOutputs) != 1 {
					t.Fatalf("lost history should preserve unknown even with artifact: %+v %v", receipt, err)
				}
				again, err := c.RunComfyProduction(t.Context(), plan, directory, state)
				if errcode.CodeOf(err) != errcode.OperationNeedsReconciliation || again.PromptID != receipt.PromptID || mock.count() != 1 {
					t.Fatal("unknown render resubmitted", again, err)
				}
				return
			}
			if err != nil || receipt.State != "archived" || receipt.Acknowledged || receipt.Version == nil || mock.count() != 1 {
				t.Fatalf("lost response did not reconcile: %+v %v", receipt, err)
			}
			again, err := c.RunComfyProduction(t.Context(), plan, directory, state)
			if err != nil || again.Version == nil || again.Version.Ref != receipt.Version.Ref || mock.count() != 1 {
				t.Fatal("archive replay not stable", again, err)
			}
			raw, err := os.ReadFile(filepath.Join(state, "rendered.png"))
			if err != nil || !bytes.Equal(raw, result) {
				t.Fatal("output changed", err)
			}
			if !test.model {
				fixed, err := os.ReadFile(filepath.Join(directory, "input", "synthetic.png"))
				if err != nil || !bytes.Equal(fixed, original) {
					t.Fatal("latest input selected instead of fixed version", err)
				}
			}
			version, err := c.Do(t.Context(), http.MethodGet, "/api/v1/assets/"+string(receipt.Version.AssetID)+"/versions/"+string(receipt.Version.VersionID)+"?view=full", nil, client.Options{})
			if err != nil {
				t.Fatal(err)
			}
			var view struct {
				Manifest manifest.Document `json:"manifest"`
			}
			if err = version.Decode(&view); err != nil || len(view.Manifest.Content.Uses) != 2 {
				t.Fatalf("missing provenance: %v", err)
			}
			for _, entry := range entries {
				found := false
				for _, u := range view.Manifest.Content.Uses {
					if string(u.AssetID) == entry.AssetID && string(u.VersionID) == entry.VersionID {
						found = true
					}
				}
				if !found {
					t.Fatal("fixed provenance missing")
				}
			}
		})
	}
	t.Run("actual_stock_cpu", func(t *testing.T) {
		python, sourceDir := os.Getenv("LANTAI_COMFY_PYTHON"), os.Getenv("LANTAI_COMFY_SOURCE")
		if python == "" || sourceDir == "" {
			t.Skip("explicit isolated ComfyUI SDK required")
		}
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		directory, state := filepath.Join(base, "runtime"), filepath.Join(base, "state")
		endpoint := startStockComfyFixture(t, python, sourceDir, directory)
		entries := []client.WorksetEntry{{AssetID: string(wf.AssetID), VersionID: string(wf.VersionID), Destination: "scene"}, {AssetID: string(source.AssetID), VersionID: string(source.VersionID), Destination: "input"}}
		plan := client.ComfyProductionPlan{ProjectID: e.project.ProjectID, Workset: client.WorksetInput{Schema: client.WorksetSchema, Entries: entries, Entrypoints: []string{"scene/workflow.json"}}, Workflow: "scene/workflow.json", Endpoint: endpoint, Version: "0.42.5", Slug: "comfy-real-stock", Rights: rights, MaxInputBytes: 1 << 20, MaxOutputBytes: 1 << 20, Width: 64, Height: 48, WaitMS: 60000}
		input := filepath.Join(base, "plan.json")
		if err = client.SaveState(input, plan); err != nil {
			t.Fatal(err)
		}
		t.Setenv("LANTAI_SESSION_TOKEN", session.Token)
		args := []string{"runner", "comfy", "--input", input, "--directory", directory, "--state", state, "--server", c.Origin(), "--allow-http"}
		var stdout, stderr bytes.Buffer
		if code := invokeRunnerCLI(t, args, &stdout, &stderr); code != 0 {
			t.Fatalf("actual ComfyUI CLI returned %d: %s", code, stderr.String())
		}
		var receipt client.ComfyProductionReceipt
		if err = json.Unmarshal(stdout.Bytes(), &receipt); err != nil || receipt.State != "archived" || !receipt.Acknowledged || receipt.Version == nil {
			t.Fatalf("actual ComfyUI receipt incomplete: %+v %v", receipt, err)
		}
		raw, err := os.ReadFile(filepath.Join(state, "rendered.png"))
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		inputImg, err := png.Decode(bytes.NewReader(original))
		if err != nil {
			t.Fatal(err)
		}
		for y := 0; y < 48; y++ {
			for x := 0; x < 64; x++ {
				got, want := color.RGBAModel.Convert(img.At(x, y)), color.RGBAModel.Convert(inputImg.At(x/8, y/6))
				if got != want {
					t.Fatalf("stock nearest image pixel differs at (%d,%d)", x, y)
				}
			}
		}
		stdout.Reset()
		stderr.Reset()
		if code := invokeRunnerCLI(t, args, &stdout, &stderr); code != 0 {
			t.Fatalf("actual archive replay failed: %s", stderr.String())
		}
		var replay client.ComfyProductionReceipt
		if err = json.Unmarshal(stdout.Bytes(), &replay); err != nil || replay.PromptID != receipt.PromptID || replay.Version == nil || replay.Version.Ref != receipt.Version.Ref {
			t.Fatal("archive replay changed identity", err)
		}
		httpClient := &http.Client{Timeout: 5 * time.Second}
		resp, err := httpClient.Get(endpoint + "/history")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var history map[string]json.RawMessage
		if err = json.NewDecoder(resp.Body).Decode(&history); err != nil || len(history) != 1 || history[receipt.PromptID] == nil {
			t.Fatal("actual prompt repeated", err)
		}
	})

}

func startStockComfyFixture(t *testing.T, python, source, root string) string {
	t.Helper()
	for _, dir := range []string{"input", "output", "user", "temp", "models", "cache", "previews", "custom_nodes", "home"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	endpoint := fmt.Sprintf("http://127.0.0.1:%d", port)
	args := []string{"-B", filepath.Join(source, "main.py"), "--listen", "127.0.0.1", "--port", fmt.Sprint(port),
		"--base-directory", root, "--input-directory", filepath.Join(root, "input"), "--output-directory", filepath.Join(root, "output"),
		"--user-directory", filepath.Join(root, "user"), "--temp-directory", filepath.Join(root, "temp"), "--models-directory", filepath.Join(root, "models"),
		"--previews-directory", filepath.Join(root, "previews"), "--cpu", "--disable-dynamic-vram", "--disable-all-custom-nodes", "--disable-api-nodes", "--offline", "--disable-auto-launch", "--cache-none", "--database-url", "sqlite:///" + filepath.Join(root, "user", "comfyui.db")}
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, python, args...)
	cmd.Dir = root
	cmd.Env = []string{"HOME=" + filepath.Join(root, "home"), "TMPDIR=" + filepath.Join(root, "temp"), "PATH=/usr/bin:/bin", "LANG=en_US.UTF-8", "HF_HUB_OFFLINE=1", "TRANSFORMERS_OFFLINE=1", "HF_HUB_DISABLE_TELEMETRY=1", "DO_NOT_TRACK=1", "PYTHONDONTWRITEBYTECODE=1"}
	for _, name := range []string{"TORCH_HOME", "HF_HOME", "XDG_CACHE_HOME", "MPLCONFIGDIR", "TRITON_CACHE_DIR", "TORCHINDUCTOR_CACHE_DIR", "NUMBA_CACHE_DIR"} {
		cmd.Env = append(cmd.Env, name+"="+filepath.Join(root, "cache", strings.ToLower(name)))
	}
	log, err := os.OpenFile(filepath.Join(root, "comfy.log"), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = log, log
	if err = cmd.Start(); err != nil {
		cancel()
		log.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); _ = cmd.Wait(); _ = log.Close() })
	httpClient := &http.Client{Timeout: 2 * time.Second}
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); {
		resp, err := httpClient.Get(endpoint + "/system_stats")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return endpoint
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("isolated stock CPU ComfyUI startup timed out")
	return ""
}

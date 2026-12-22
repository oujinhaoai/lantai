package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/contract/canonjson"
	dc "github.com/oujinhaoai/lantai/internal/contract/device"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

// ComfyProductionPlan selects one fixed API workflow, one output, and a local
// isolated ComfyUI instance whose input/models/output roots are the workspace.
// It is not a server-side execution grant or a generic graph executor.
type ComfyProductionPlan struct {
	ProjectID      ids.ID          `json:"project_id"`
	Workset        WorksetInput    `json:"workset"`
	Workflow       string          `json:"workflow"`
	Endpoint       string          `json:"endpoint"`
	Version        string          `json:"comfy_version"`
	NodeID         ids.ID          `json:"node_id,omitempty"`
	Slug           string          `json:"slug"`
	Rights         json.RawMessage `json:"rights"`
	MaxInputBytes  int64           `json:"max_input_bytes"`
	MaxOutputBytes int64           `json:"max_output_bytes"`
	Width          int             `json:"width"`
	Height         int             `json:"height"`
	WaitMS         int64           `json:"wait_ms"`
}

type ComfyProductionReceipt struct {
	State           string                 `json:"state"`
	PromptID        string                 `json:"prompt_id"`
	GraphDigest     digest.Digest          `json:"graph_digest"`
	WorksetDigest   digest.Digest          `json:"workset_digest"`
	Acknowledged    bool                   `json:"prompt_acknowledged"`
	NodeID          ids.ID                 `json:"node_id,omitempty"`
	BootEvidence    string                 `json:"boot_evidence,omitempty"`
	ReadOnly        bool                   `json:"read_only,omitempty"`
	ObservedOutputs []string               `json:"observed_outputs,omitempty"`
	Version         *catalog.VersionResult `json:"version,omitempty"`
}

type comfyRenderFile struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}
type comfyHistory struct {
	Prompt  []json.RawMessage `json:"prompt"`
	Outputs map[string]struct {
		Images []comfyRenderFile `json:"images"`
	} `json:"outputs"`
	Status struct {
		Completed bool   `json:"completed"`
		Status    string `json:"status_str"`
	} `json:"status"`
}

type comfyJournal struct {
	Schema          string                 `json:"schema"`
	Origin          string                 `json:"origin"`
	Workspace       string                 `json:"workspace"`
	PlanDigest      digest.Digest          `json:"plan_digest"`
	Phase           string                 `json:"phase"`
	PromptID        string                 `json:"prompt_id"`
	Graph           json.RawMessage        `json:"graph"`
	GraphDigest     digest.Digest          `json:"graph_digest"`
	WorkflowSHA256  string                 `json:"workflow_sha256"`
	Workset         WorksetReceipt         `json:"workset"`
	SaveNode        string                 `json:"save_node"`
	Acknowledged    bool                   `json:"prompt_acknowledged"`
	NodeID          ids.ID                 `json:"node_id,omitempty"`
	DispatchBoot    digest.Digest          `json:"dispatch_boot_digest,omitempty"`
	BootEvidence    string                 `json:"boot_evidence,omitempty"`
	BootChanged     bool                   `json:"boot_changed,omitempty"`
	ObservedOutputs []string               `json:"observed_outputs,omitempty"`
	ImageSHA        string                 `json:"image_sha256,omitempty"`
	RecordSHA       string                 `json:"record_sha256,omitempty"`
	Version         *catalog.VersionResult `json:"version,omitempty"`
}

func (p ComfyProductionPlan) validate() error {
	if !p.ProjectID.Valid() || (p.Version != "0.42.5" && p.Version != "0.47.0") || (p.Version == "0.47.0" && !p.NodeID.Valid()) || (p.NodeID != "" && !p.NodeID.Valid()) || strings.TrimSpace(p.Slug) == "" || len(p.Slug) > 200 ||
		!json.Valid(p.Rights) || p.MaxInputBytes < 1 || p.MaxInputBytes > 64<<30 ||
		p.MaxOutputBytes < 1 || p.MaxOutputBytes > MaxJSONBytes || p.Width < 1 || p.Width > 2048 || p.Height < 1 || p.Height > 2048 ||
		p.WaitMS < 1000 || p.WaitMS > 10*60*1000 || worksetPath(p.Workflow) != nil || !strings.HasPrefix(p.Workflow, "scene/") {
		return runnerInvalid("invalid bounded ComfyUI production plan")
	}
	if err := validateWorksetDefinition(p.Workset); err != nil {
		return err
	}
	for _, entry := range p.Workset.Entries {
		if !productionComfyRoot(entry.Destination) {
			return runnerInvalid("fixed workset destination is not a production input root")
		}
	}
	return nil
}

func productionComfyRoot(path string) bool {
	for _, root := range []string{"scene", "input", "models/checkpoints", "models/loras", "models/vae"} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}
func validateProductionFiles(plan WorksetPlan) error {
	for _, entry := range plan.Entries {
		for _, file := range entry.Files {
			suffix := strings.ToLower(filepath.Ext(file.Path))
			if importCredentialPath(file.Path) ||
				!(strings.HasPrefix(file.Path, "scene/") && suffix == ".json" ||
					strings.HasPrefix(file.Path, "input/") && suffix == ".png" ||
					strings.HasPrefix(file.Path, "models/") && suffix == ".safetensors") {
				return runnerInvalid("workset contains a file outside the supported production inputs")
			}
		}
	}
	return nil
}

type localComfy struct {
	origin string
	http   *http.Client
}

func newLocalComfy(endpoint string) (*localComfy, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Port() == "" || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, runnerInvalid("explicit literal loopback ComfyUI origin required")
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return nil, runnerInvalid("only loopback ComfyUI supported")
	}
	return &localComfy{origin: u.Scheme + "://" + u.Host, http: &http.Client{Timeout: 15 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (c *localComfy) request(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("ComfyUI %s returned HTTP %d", method, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxJSONBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > MaxJSONBytes {
		return runnerInvalid("ComfyUI response too large")
	}
	if _, err = canonjson.Canonicalize(raw); err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// verifyRuntimeVersion reads only the bounded version/optional boot evidence.
// Neither a boot token nor the loopback origin authenticates a physical node.
func (c *localComfy) verifyRuntimeVersion(ctx context.Context, version string) (digest.Digest, error) {
	var info struct {
		ServerBootID string `json:"server_boot_id"`
		System       struct {
			Version      string `json:"comfyui_version"`
			ServerBootID string `json:"server_boot_id"`
		} `json:"system"`
	}
	if err := c.request(ctx, http.MethodGet, "/system_stats", nil, &info); err != nil {
		return "", err
	}
	if info.System.Version != version {
		return "", runnerInvalid("ComfyUI version differs from the explicitly selected runtime")
	}
	boot := info.System.ServerBootID
	if info.ServerBootID != "" {
		if boot != "" && boot != info.ServerBootID {
			return "", runnerInvalid("inconsistent optional boot evidence")
		}
		boot = info.ServerBootID
	}
	if boot == "" {
		return "", nil
	}
	if len(boot) > 128 || strings.IndexFunc(boot, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' || r == ':')
	}) >= 0 {
		return "", runnerInvalid("invalid optional boot evidence")
	}
	return digest.Of([]byte(boot)), nil
}

// Verify the current server-owned active registration and exact selected local
// workspace. This uses the existing human read permission; it is deliberately
// not a new worker-session capability or remote endpoint attestation.
func (c *Client) verifyComfyNode(ctx context.Context, p ComfyProductionPlan, directory string) error {
	if p.NodeID == "" {
		return nil
	}
	r, err := c.Do(ctx, http.MethodGet, "/api/v1/devices/"+string(p.NodeID), nil, Options{})
	if err != nil {
		return err
	}
	var d dc.Device
	if err = r.Decode(&d); err != nil {
		return err
	}
	if d.ID != p.NodeID || d.ProjectID != p.ProjectID || d.State != "active" || d.Revision < 1 || d.WorkspaceBinding != importSHA([]byte(directory)) {
		return runnerInvalid("active device registration does not bind the selected project and workspace")
	}
	return nil
}
func (c *Client) comfyRuntime(ctx context.Context, backend *localComfy, p ComfyProductionPlan, directory string) (digest.Digest, error) {
	if err := c.verifyComfyNode(ctx, p, directory); err != nil {
		return "", err
	}
	boot, err := backend.verifyRuntimeVersion(ctx, p.Version)
	if p.NodeID == "" {
		return "", err
	} // unbound tokens are never adopted
	return boot, err
}
func (j *comfyJournal) assessComfyBoot(boot digest.Digest) error {
	if j.BootChanged {
		j.BootEvidence = "changed_boot"
		return runnerInvalid("runtime boot changed; original attempt requires human reconciliation")
	}
	if j.NodeID == "" {
		j.BootEvidence = "node_unverified"
		return nil
	}
	if j.DispatchBoot == "" {
		j.BootEvidence = "unknown_boot"
		return nil
	}
	if boot == "" {
		j.BootEvidence = "unknown_boot"
		return runnerInvalid("original runtime boot cannot be observed")
	}
	if boot != j.DispatchBoot {
		j.BootChanged = true
		j.BootEvidence = "changed_boot"
		return runnerInvalid("runtime boot changed; original attempt requires human reconciliation")
	}
	j.BootEvidence = "same_boot"
	return nil
}

func comfyUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 15) | 0x40
	b[8] = (b[8] & 63) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}
func validComfyUUID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' || strings.ToLower(s) != s {
		return false
	}
	v, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	return err == nil && len(v) == 16
}

func (j *comfyJournal) receipt() ComfyProductionReceipt {
	return ComfyProductionReceipt{State: j.Phase, PromptID: j.PromptID, GraphDigest: j.GraphDigest, WorksetDigest: j.Workset.InputDigest,
		Acknowledged: j.Acknowledged, NodeID: j.NodeID, BootEvidence: j.BootEvidence, ObservedOutputs: j.ObservedOutputs, Version: j.Version}
}

func productionModelRoots() map[string]string {
	return map[string]string{"checkpoints": "models/checkpoints", "loras": "models/loras", "vae": "models/vae"}
}

func verifyProductionWorkset(ctx context.Context, r WorksetReceipt, directory string) error {
	root, err := openWorksetRoot(directory, false)
	if err != nil {
		return err
	}
	if root == nil {
		return runnerInvalid("missing fixed workset")
	}
	defer root.Close()
	for _, entry := range r.Entries {
		for _, f := range entry.Files {
			if err = checkWorksetTarget(root, f.Path, false); err != nil {
				return err
			}
			file, e := root.Open(filepath.FromSlash(f.Path))
			if e != nil {
				return e
			}
			ok, e := checkFile(ctx, file, f.SHA256, f.Size)
			file.Close()
			if e != nil {
				return e
			}
			if !ok {
				return errcode.New(errcode.HashMismatch, "fixed workset bytes changed")
			}
		}
	}
	return checkWorksetRoot(directory, root)
}

// Only fixed stock image-production classes. No custom/API/script nodes,
// dynamic loader paths, or implicit model downloads are supported.
func productionComfyClass(name string) bool {
	switch name {
	case "LoadImage", "ImageScale", "EmptyImage", "SaveImage", "CheckpointLoaderSimple", "LoraLoader", "VAELoader", "CLIPTextEncode", "EmptyLatentImage", "KSampler", "VAEDecode":
		return true
	}
	return false
}
func integerIn(v any, min, max int64) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	integer, err := strconv.ParseInt(n.String(), 10, 64)
	return err == nil && integer >= min && integer <= max
}

func prepareComfyPrompt(ctx context.Context, c *localComfy, p ComfyProductionPlan, j *comfyJournal, directory string) error {
	report, err := AnalyzeComfyPreflight(ctx, ComfyPreflightInput{Workflow: p.Workflow, ComfyInputRoot: "input", ModelRoots: productionModelRoots(), Workset: j.Workset}, directory)
	if err != nil {
		return err
	}
	if report.Format != "comfy-api" || !report.WorkflowInReceipt {
		return runnerInvalid("exact API workflow must be in the completed workset")
	}
	for _, f := range report.Findings {
		if f.Status != "present" || f.Match == nil {
			return runnerInvalid("ComfyUI loader dependency not fixed in workset")
		}
		if f.Kind != "images" && !strings.HasSuffix(strings.ToLower(f.Path), ".safetensors") {
			return runnerInvalid("only explicit safetensors model inputs supported")
		}
		if f.Kind == "images" {
			// Prevent unbounded input image allocation; this slice accepts PNG.
			root, e := openWorksetRoot(directory, false)
			if e != nil {
				return e
			}
			if root == nil {
				return runnerInvalid("missing image workspace")
			}
			file, e := root.Open(filepath.FromSlash(f.Path))
			if e != nil {
				root.Close()
				return e
			}
			info, e := png.DecodeConfig(file)
			file.Close()
			root.Close()
			if e != nil || info.Width < 1 || info.Width > 2048 || info.Height < 1 || info.Height > 2048 {
				return runnerInvalid("bounded PNG input required")
			}
		}
	}
	root, err := openWorksetRoot(directory, false)
	if err != nil {
		return err
	}
	if root == nil {
		return runnerInvalid("missing workflow directory")
	}
	defer root.Close()
	files, err := readDependencySources(ctx, root, []string{p.Workflow})
	if err != nil {
		return err
	}
	raw := files[0].Bytes
	if importSHA(raw) != report.WorkflowSHA256 {
		return errcode.New(errcode.HashMismatch, "workflow changed after preflight")
	}
	return j.bindComfyGraph(raw, report.WorkflowSHA256, func(name string, loader comfyLoader, literal string) error {
		var defs map[string]struct {
			Input struct {
				Required map[string][]json.RawMessage `json:"required"`
			} `json:"input"`
		}
		if err := c.request(ctx, http.MethodGet, "/object_info/"+name, nil, &defs); err != nil {
			return err
		}
		values := defs[name].Input.Required[loader.field]
		var choices []string
		found := false
		if len(values) > 0 && json.Unmarshal(values[0], &choices) == nil {
			for _, choice := range choices {
				if choice == literal {
					found = true
				}
			}
		}
		if !found {
			return runnerInvalid("fixed loader input is not advertised by selected runtime")
		}
		return nil
	})
}

// Static handoff can reconstruct the exact submitted graph without querying
// object_info. Only the production path performs the additional live check.
func (j *comfyJournal) bindComfyGraph(raw []byte, workflowSHA string, checkLoader func(string, comfyLoader, string) error) error {
	if _, err := canonjson.Canonicalize(raw); err != nil {
		return err
	}
	var graph map[string]map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&graph); err != nil || len(graph) < 1 || len(graph) > 16 {
		return runnerInvalid("invalid or oversized API graph")
	}
	for nodeID, node := range graph {
		name, _ := node["class_type"].(string)
		inputs, ok := node["inputs"].(map[string]any)
		if !ok || !productionComfyClass(name) {
			return runnerInvalid("unsupported production node")
		}
		switch name {
		case "ImageScale", "EmptyImage", "EmptyLatentImage":
			if !integerIn(inputs["width"], 1, 2048) || !integerIn(inputs["height"], 1, 2048) {
				return runnerInvalid("image dimensions must be fixed and bounded")
			}
			if name != "ImageScale" && !integerIn(inputs["batch_size"], 1, 1) {
				return runnerInvalid("one image per production attempt")
			}
		case "KSampler":
			if !integerIn(inputs["steps"], 1, 50) || !integerIn(inputs["seed"], 0, 9007199254740991) {
				return runnerInvalid("sampler steps must be fixed and bounded")
			}
		case "SaveImage":
			if j.SaveNode != "" {
				return runnerInvalid("exactly one SaveImage node required")
			}
			j.SaveNode = nodeID
			inputs["filename_prefix"] = "lantai-" + j.PromptID
		}
		if loader, known := comfyKnownLoader(name); known {
			literal, ok := inputs[loader.field].(string)
			if !ok {
				return runnerInvalid("loader input must be a fixed literal")
			}
			if checkLoader != nil {
				if err := checkLoader(name, loader, literal); err != nil {
					return err
				}
			}
		}
	}
	if j.SaveNode == "" {
		return runnerInvalid("exactly one SaveImage node required")
	}
	var err error
	j.Graph, err = canonjson.CanonicalizeValue(graph)
	if err != nil {
		return err
	}
	j.GraphDigest, j.WorkflowSHA256 = digest.Of(j.Graph), workflowSHA
	return nil
}

func (j *comfyJournal) matchesPrompt(tuple []json.RawMessage) bool {
	if len(tuple) < 3 {
		return false
	}
	var id string
	if json.Unmarshal(tuple[1], &id) != nil || id != j.PromptID {
		return false
	}
	graph, err := canonjson.Canonicalize(tuple[2])
	return err == nil && digest.Of(graph) == j.GraphDigest
}

// A UUID identifies a recorded attempt; it is NOT a ComfyUI idempotency key.
func (j *comfyJournal) observe(ctx context.Context, c *localComfy) (string, *comfyHistory, error) {
	var queue struct {
		Running [][]json.RawMessage `json:"queue_running"`
		Pending [][]json.RawMessage `json:"queue_pending"`
	}
	if err := c.request(ctx, http.MethodGet, "/queue", nil, &queue); err != nil {
		return "unresolved", nil, err
	}
	count := 0
	for _, items := range [][][]json.RawMessage{queue.Running, queue.Pending} {
		for _, tuple := range items {
			if len(tuple) < 2 {
				continue
			}
			var id string
			if json.Unmarshal(tuple[1], &id) == nil && id == j.PromptID {
				count++
				if !j.matchesPrompt(tuple) {
					return "unresolved", nil, runnerInvalid("queue graph differs from saved attempt")
				}
			}
		}
	}
	var history map[string]comfyHistory
	if err := c.request(ctx, http.MethodGet, "/history/"+j.PromptID, nil, &history); err != nil {
		return "unresolved", nil, err
	}
	h, found := history[j.PromptID]
	if count > 1 || (found && count > 0) {
		return "unresolved", nil, runnerInvalid("duplicate or inconsistent prompt observation")
	}
	if found {
		if !j.matchesPrompt(h.Prompt) {
			return "unresolved", nil, runnerInvalid("history graph differs from saved attempt")
		}
		if h.Status.Completed && h.Status.Status == "success" {
			return "rendered", &h, nil
		}
		if h.Status.Status == "error" {
			return "render_failed", &h, nil
		}
		return "unresolved", nil, nil
	}
	if count == 1 {
		return "running", nil, nil
	}
	return "unresolved", nil, nil
}

func (j *comfyJournal) outputNames(directory string) []string {
	root, err := openWorksetRoot(directory, false)
	if err != nil || root == nil {
		return nil
	}
	defer root.Close()
	if checkWorksetTarget(root, "output", true) != nil {
		return nil
	}
	f, err := root.Open("output")
	if err != nil {
		return nil
	}
	defer f.Close()
	entries, err := f.ReadDir(2048)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), "lantai-"+j.PromptID+"_") {
			names = append(names, entry.Name())
		}
	}
	return names
}

func (j *comfyJournal) outputNameMatches(name string) bool {
	return filepath.Base(name) == name && strings.HasPrefix(name, "lantai-"+j.PromptID+"_") &&
		strings.HasSuffix(name, ".png") && worksetPath("output/"+name) == nil
}

func (j *comfyJournal) capture(ctx context.Context, p ComfyProductionPlan, h *comfyHistory, directory, state string) error {
	if err := verifyProductionWorkset(ctx, j.Workset, directory); err != nil {
		return err
	}
	out, ok := h.Outputs[j.SaveNode]
	if !ok || len(out.Images) != 1 || len(h.Outputs) != 1 {
		return runnerInvalid("one exact SaveImage output required")
	}
	f := out.Images[0]
	if f.Type != "output" || f.Subfolder != "" || !j.outputNameMatches(f.Filename) {
		return runnerInvalid("history output does not belong to the recorded attempt")
	}
	root, err := openWorksetRoot(directory, false)
	if err != nil {
		return err
	}
	if root == nil {
		return runnerInvalid("missing output directory")
	}
	defer root.Close()
	rel := "output/" + f.Filename
	if err = checkWorksetTarget(root, rel, false); err != nil {
		return err
	}
	file, err := root.Open(filepath.FromSlash(rel))
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(file, p.MaxOutputBytes+1))
	file.Close()
	if err != nil || int64(len(raw)) > p.MaxOutputBytes {
		return runnerInvalid("output exceeds byte budget")
	}
	if err = checkComfyPNG(raw, p.Width, p.Height); err != nil {
		return err
	}
	if err = checkWorksetRoot(directory, root); err != nil {
		return err
	}
	j.ImageSHA = importSHA(raw)
	evidence, err := j.renderRecord(p.Version, p.Workflow, f.Filename, len(raw), p.Width, p.Height)
	if err != nil {
		return err
	}
	j.RecordSHA = importSHA(evidence)
	if err = WritePrivate(filepath.Join(state, "rendered.png"), raw); err != nil {
		return err
	}
	return WritePrivate(filepath.Join(state, "run.json"), evidence)
}

func checkComfyPNG(raw []byte, width, height int) error {
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width != width || cfg.Height != height {
		return runnerInvalid("output dimensions or format failed technical QA")
	}
	if _, err = png.Decode(bytes.NewReader(raw)); err != nil {
		return runnerInvalid("output PNG failed decoding")
	}
	return nil
}

func (j *comfyJournal) renderRecord(version, workflow, filename string, size, width, height int) ([]byte, error) {
	record := map[string]any{"contract": "lantai.client-comfy-render/v1", "prompt_id": j.PromptID, "comfy_version": version,
		"workflow": workflow, "workflow_sha256": j.WorkflowSHA256, "submitted_graph": j.Graph, "graph_digest": j.GraphDigest, "input_digest": j.Workset.InputDigest, "fixed_inputs": j.Workset.Entries,
		"output":       map[string]any{"filename": filename, "sha256": j.ImageSHA, "size": size, "width": width, "height": height},
		"technical_qa": "png_decode_dimensions_pass", "human_review": "not_performed"}
	if j.NodeID != "" {
		record["node_id"] = j.NodeID
		record["boot_evidence"] = j.BootEvidence
		if j.DispatchBoot != "" {
			record["dispatch_boot_digest"] = j.DispatchBoot
		}
	}
	// Do not write private deployment origins to the archived run record.
	return json.Marshal(record)
}

// RunComfyProduction performs an explicit single render and idempotent archive.
func (c *Client) validateComfyJournal(p ComfyProductionPlan, directory string, planHash digest.Digest, j *comfyJournal) error {
	switch j.Phase {
	case "prepare", "dispatched", "unresolved", "running", "archive", "archived", "render_failed":
	default:
		return runnerInvalid("invalid saved render phase")
	}
	if j.BootChanged && (j.DispatchBoot == "" || j.Phase != "unresolved" || j.BootEvidence != "changed_boot") {
		return runnerInvalid("invalid saved boot discontinuity")
	}
	if j.Schema != "lantai.client-comfy-production/v1" || j.Origin != c.Origin() || j.Workspace != directory || j.PlanDigest != planHash || j.NodeID != p.NodeID || (j.DispatchBoot != "" && (!j.DispatchBoot.Valid() || j.NodeID == "")) {
		return errcode.New(errcode.IdempotencyConflict, "original ComfyUI plan, workspace and state required")
	}
	if !validComfyUUID(j.PromptID) {
		return runnerInvalid("invalid saved render attempt UUID")
	}
	for _, name := range j.ObservedOutputs {
		if filepath.Base(name) != name || !strings.HasPrefix(name, "lantai-"+j.PromptID+"_") || worksetPath("output/"+name) != nil {
			return runnerInvalid("invalid saved observed output name")
		}
	}

	if j.Phase != "prepare" {
		graph, e := canonjson.Canonicalize(j.Graph)
		input, e2 := canonjson.CanonicalizeValue(p.Workset)
		if e != nil || e2 != nil || digest.Of(graph) != j.GraphDigest || digest.Of(input) != j.Workset.InputDigest || j.Workset.Origin != c.Origin() || j.SaveNode == "" {
			return runnerInvalid("saved render attempt graph or workset binding invalid")
		}
		if _, _, _, e = comfyReceiptInventory(j.Workset); e != nil {
			return e
		}
	}
	return nil
}

// InspectComfyProduction reads the original private attempt and rechecks the
// caller's access to its fixed inputs. It does not contact ComfyUI, dispatch,
// write state, or treat an old observation as a live node status.
func (c *Client) InspectComfyProduction(ctx context.Context, p ComfyProductionPlan, directory, stateDirectory string) (ComfyProductionReceipt, error) {
	var zero ComfyProductionReceipt
	if err := p.validate(); err != nil {
		return zero, err
	}
	if directory == "" || stateDirectory == "" {
		return zero, runnerInvalid("original runtime and state required")
	}
	if _, err := newLocalComfy(p.Endpoint); err != nil {
		return zero, err
	}
	directory, err := importAbsolute(directory)
	if err != nil {
		return zero, err
	}
	stateDirectory, err = importAbsolute(stateDirectory)
	if err != nil {
		return zero, err
	}
	if err = importDisjoint(directory, stateDirectory); err != nil {
		return zero, err
	}
	if err = importNoLinks(stateDirectory, false); err != nil {
		return zero, err
	}
	st, err := os.Lstat(stateDirectory)
	if err != nil {
		return zero, err
	}
	if !st.IsDir() || checkPrivate(stateDirectory, st) != nil {
		return zero, runnerInvalid("existing private state directory required")
	}
	var j comfyJournal
	if err = LoadState(filepath.Join(stateDirectory, "comfy.json"), &j); err != nil {
		return zero, err
	}
	raw, err := canonjson.CanonicalizeValue(p)
	if err != nil {
		return zero, err
	}
	if err = c.validateComfyJournal(p, directory, digest.Of(raw), &j); err != nil {
		return zero, err
	}
	// Inspect existing server-owned fixed versions, not local credentials or a
	// backend. The original attempt remains readable after a node is revoked.
	if _, err = c.inspectWorkset(ctx, p.Workset, 100, p.MaxInputBytes); err != nil {
		return zero, err
	}
	out := j.receipt()
	out.ReadOnly = true
	return out, nil
}

// A second call to the same journal can only observe a dispatched render; it
// never sends POST /prompt again, even after the runtime loses all history.
func (c *Client) RunComfyProduction(ctx context.Context, p ComfyProductionPlan, directory, stateDirectory string) (ComfyProductionReceipt, error) {
	var empty ComfyProductionReceipt
	if err := p.validate(); err != nil {
		return empty, err
	}
	backend, err := newLocalComfy(p.Endpoint)
	if err != nil {
		return empty, err
	}
	defer backend.http.CloseIdleConnections()
	if directory == "" || stateDirectory == "" {
		return empty, runnerInvalid("explicit isolated runtime and private state directories required")
	}
	directory, err = importAbsolute(directory)
	if err != nil {
		return empty, err
	}
	stateDirectory, err = importAbsolute(stateDirectory)
	if err != nil {
		return empty, err
	}
	if err = importDisjoint(directory, stateDirectory); err != nil {
		return empty, err
	}
	if err = importPrivateDirectory(stateDirectory); err != nil {
		return empty, err
	}
	statePath := filepath.Join(stateDirectory, "comfy.json")
	unlock, err := lockState(statePath)
	if err != nil {
		return empty, err
	}
	defer unlock()
	raw, err := canonjson.CanonicalizeValue(p)
	if err != nil {
		return empty, err
	}
	planHash := digest.Of(raw)
	var j comfyJournal
	err = LoadState(statePath, &j)
	if errors.Is(err, os.ErrNotExist) {
		if err = runnerRequireUnusedStateFiles(stateDirectory, "rendered.png", "run.json", "archive-push.json"); err != nil {
			return empty, err
		}
		j = comfyJournal{Schema: "lantai.client-comfy-production/v1", Origin: c.Origin(), Workspace: directory, PlanDigest: planHash, Phase: "prepare", NodeID: p.NodeID}
		j.PromptID, err = comfyUUID()
		if err != nil {
			return empty, err
		}
		if err = SaveState(statePath, j); err != nil {
			return empty, err
		}
	} else if err != nil {
		return empty, err
	}
	if err = c.validateComfyJournal(p, directory, planHash, &j); err != nil {
		return j.receipt(), err
	}
	if j.Phase == "prepare" {
		if _, err = c.comfyRuntime(ctx, backend, p, directory); err != nil {
			return j.receipt(), err
		}
		fixed, e := c.inspectWorkset(ctx, p.Workset, 100, p.MaxInputBytes)
		if e != nil {
			return j.receipt(), e
		}
		if e = validateProductionFiles(fixed); e != nil {
			return j.receipt(), e
		}
		j.Workset, err = c.pullWorkset(ctx, p.Workset, directory, "generative_input", 100, p.MaxInputBytes)
		if err != nil {
			return j.receipt(), err
		}
		if err = verifyProductionWorkset(ctx, j.Workset, directory); err != nil {
			return j.receipt(), err
		}
		if err = prepareComfyPrompt(ctx, backend, p, &j, directory); err != nil {
			return j.receipt(), err
		}
		if len(j.outputNames(directory)) != 0 {
			return j.receipt(), runnerInvalid("attempt output already exists before dispatch")
		}
		// Bind the optional observation to the original attempt before its only POST.
		j.DispatchBoot, err = c.comfyRuntime(ctx, backend, p, directory)
		if err != nil {
			return j.receipt(), err
		}
		if err = j.assessComfyBoot(j.DispatchBoot); err != nil {
			return j.receipt(), err
		}
		j.Phase = "dispatched"
		if err = SaveState(statePath, j); err != nil {
			return j.receipt(), err
		}
		var response struct {
			PromptID string `json:"prompt_id"`
		}
		// No HTTP idempotency header, no transport retry, no automatic re-POST.
		callErr := backend.request(ctx, http.MethodPost, "/prompt", map[string]any{"prompt_id": j.PromptID, "prompt": j.Graph}, &response)
		j.Acknowledged = callErr == nil && response.PromptID == j.PromptID
		if err = SaveState(statePath, j); err != nil {
			return j.receipt(), err
		}
	}
	if j.Phase == "dispatched" || j.Phase == "unresolved" || j.Phase == "running" {
		poll, cancel := context.WithTimeout(ctx, time.Duration(p.WaitMS)*time.Millisecond)
		defer cancel()
		for {
			boot, e := c.comfyRuntime(poll, backend, p, directory)
			if e == nil {
				e = j.assessComfyBoot(boot)
			} else if !j.BootChanged {
				j.BootEvidence = "node_or_runtime_unobserved"
			}
			observed, h := "unresolved", (*comfyHistory)(nil)
			if e == nil {
				observed, h, e = j.observe(poll, backend)
				if e == nil {
					after, checkErr := c.comfyRuntime(poll, backend, p, directory)
					if checkErr == nil {
						checkErr = j.assessComfyBoot(after)
					} else if !j.BootChanged {
						j.BootEvidence = "node_or_runtime_unobserved"
					}
					if checkErr != nil {
						observed, h, e = "unresolved", nil, checkErr
					}
				}
			}
			j.Phase = observed
			j.ObservedOutputs = j.outputNames(directory)
			if observed == "rendered" && e == nil {
				if err = j.capture(poll, p, h, directory, stateDirectory); err != nil {
					j.Phase = "unresolved"
					_ = SaveState(statePath, j)
					return j.receipt(), err
				}
				j.Phase = "archive"
				if err = SaveState(statePath, j); err != nil {
					return j.receipt(), err
				}
				break
			}
			if err = SaveState(statePath, j); err != nil {
				return j.receipt(), err
			}
			if observed == "render_failed" {
				return j.receipt(), errcode.New(errcode.InvalidStateTransition, "recorded render failed")
			}
			if e != nil {
				return j.receipt(), errcode.New(errcode.OperationNeedsReconciliation, "ComfyUI observation uncertain; do not resubmit")
			}
			select {
			case <-poll.Done():
				if observed == "running" {
					return j.receipt(), errcode.New(errcode.ResultNotReady, "recorded render is still queued or running")
				}
				return j.receipt(), errcode.New(errcode.OperationNeedsReconciliation, "recorded attempt not observed; absence of history is not proof of non-execution")
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	if j.Phase == "archive" {
		for name, want := range map[string]string{"rendered.png": j.ImageSHA, "run.json": j.RecordSHA} {
			raw, e := ReadPrivate(filepath.Join(stateDirectory, name))
			sha := importSHA(raw)
			if e != nil {
				return j.receipt(), e
			}
			if sha != want {
				return j.receipt(), errcode.New(errcode.HashMismatch, "saved render evidence changed")
			}
		}
		var uses []catalog.DeclaredUse
		seen := map[string]bool{}
		for _, entry := range j.Workset.Entries {
			key := entry.AssetID + "/" + entry.VersionID
			if seen[key] {
				continue
			}
			seen[key] = true
			uses = append(uses, catalog.DeclaredUse{AssetID: ids.ID(entry.AssetID), VersionID: ids.ID(entry.VersionID), Relation: "derived_from"})
		}
		useJSON, err := json.Marshal(uses)
		if err != nil {
			return j.receipt(), err
		}
		in := PushInput{ProjectID: string(p.ProjectID), Slug: p.Slug, Content: ContentInput{AssetType: "image", Rights: p.Rights, Uses: useJSON,
			Files: []InputFile{{Path: "rendered.png", Role: "primary"}, {Path: "run.json", Role: "record"}}, VersionNote: "ComfyUI fixed attempt; technical QA only", Metadata: json.RawMessage(fmt.Sprintf(`{"width":%d,"height":%d}`, p.Width, p.Height))}}
		r, e := c.Push(ctx, in, stateDirectory, filepath.Join(stateDirectory, "archive-push.json"), false)
		if e != nil {
			return j.receipt(), e
		}
		var version catalog.VersionResult
		if e = r.Decode(&version); e != nil {
			return j.receipt(), e
		}
		j.Version = &version
		j.Phase = "archived"
		if err = SaveState(statePath, j); err != nil {
			return j.receipt(), err
		}
	}
	if j.Phase == "archived" && j.Version != nil {
		instance, e := c.worksetInstance(ctx)
		if e != nil {
			return j.receipt(), e
		}
		entry, e := c.worksetManifest(ctx, WorksetEntry{AssetID: string(j.Version.AssetID), VersionID: string(j.Version.VersionID), Destination: "archive"}, instance)
		if e != nil {
			return j.receipt(), e
		}
		if entry.ManifestDigest != j.Version.ManifestDigest {
			return j.receipt(), errcode.New(errcode.RefMismatch, "archive receipt differs from current server")
		}
		return j.receipt(), nil
	}
	return j.receipt(), errcode.New(errcode.OperationNeedsReconciliation, "render is not an accepted archive")
}

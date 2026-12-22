package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/contract/canonjson"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/mcpserver"
)

const handoffGraph = `{
 "1":{"class_type":"CheckpointLoaderSimple","inputs":{"ckpt_name":"set/same.safetensors"}},
 "2":{"class_type":"LoadImage","inputs":{"image":"image.png"}},
 "3":{"class_type":"SaveImage","inputs":{"filename_prefix":"PRIVATE-output","images":["2",0]}}
}`

func handoffFixture(t *testing.T, root, graph string) client.WorksetHandoffInput {
	t.Helper()
	e := client.WorksetEntry{AssetID: string(ids.New()), VersionID: string(ids.New()), Destination: "fixed"}
	def := client.WorksetInput{Schema: client.WorksetSchema, Entries: []client.WorksetEntry{e}, Entrypoints: []string{"fixed/graph.json"},
		Dependencies: []client.WorksetDependency{{From: "fixed/graph.json", Requires: []string{"fixed/input/image.png", "fixed/models/set/same.safetensors"}}}}
	raw, err := canonjson.CanonicalizeValue(def)
	if err != nil {
		t.Fatal(err)
	}
	entry := client.WorksetPlannedEntry{WorksetEntry: e, InstanceID: string(ids.New()), ManifestDigest: digest.Of([]byte("fixed manifest"))}
	r := client.WorksetReceipt{Schema: client.WorksetReceiptSchema, State: "completed", Origin: "https://PRIVATE-origin.invalid",
		InputDigest: digest.Of(raw), Entrypoints: def.Entrypoints, Dependencies: def.Dependencies}
	for _, item := range []struct{ path, data string }{
		{"graph.json", graph}, {"input/image.png", "PRIVATE-image"}, {"models/set/same.safetensors", "PRIVATE-model"},
	} {
		target := "fixed/" + item.path
		path := filepath.Join(root, "copy", filepath.FromSlash(target))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(item.data), 0600); err != nil {
			t.Fatal(err)
		}
		f := client.WorksetFile{Path: target, SourcePath: item.path, SHA256: digest.Of([]byte(item.data)).Hex(), Size: int64(len(item.data)), State: "verified"}
		entry.Files = append(entry.Files, f)
		r.FileCount++
		r.TotalBytes += f.Size
	}
	r.Entries = []client.WorksetPlannedEntry{entry}
	scope := string(ids.New())
	return client.WorksetHandoffInput{
		ComfyPreflightInput: client.ComfyPreflightInput{Workset: r, Workflow: def.Entrypoints[0], ComfyInputRoot: "fixed/input", ModelRoots: map[string]string{"checkpoints": "fixed/models"}},
		RuntimeScopeID:      scope,
		RuntimeInventory: &client.StaticRuntimeInventory{ScopeID: scope, ObservedAt: time.Now().UTC().Add(-time.Minute).Format(time.RFC3339),
			Nodes:  map[string]string{"CheckpointLoaderSimple": "0.47.0", "LoadImage": "0.47.0", "SaveImage": "0.47.0", "PRIVATE-unused": "1.0.0"},
			Models: []client.RuntimeModel{{Category: "checkpoints", Name: "set/same.safetensors", ResolvedPath: entry.Files[2].Path, SHA256: entry.Files[2].SHA256}}},
	}
}

type handoffEntry struct {
	mode  fs.FileMode
	mtime time.Time
	sum   digest.Digest
}

// Check the whole workspace, including the request and directories.
func handoffSnapshot(t *testing.T, work string) map[string]handoffEntry {
	t.Helper()
	if st, err := os.Lstat(work); err != nil || !st.IsDir() {
		t.Fatal("workspace root missing or no longer a directory", err)
	}
	root, err := os.OpenRoot(work)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	out := map[string]handoffEntry{}
	err = fs.WalkDir(root.FS(), ".", func(path string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// On Windows, DirEntry.Info can retain a stale directory mtime after
		// fixture creation (go.dev/issue/42637). Root.Lstat queries a fresh
		// handle there and preserves link metadata on all platforms.
		st, err := root.Lstat(path)
		if err != nil {
			return err
		}
		var data []byte
		if st.Mode().IsRegular() {
			data, err = root.ReadFile(path)
			if err != nil {
				return err
			}
		}
		out[path] = handoffEntry{st.Mode(), st.ModTime(), digest.Of(data)}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func handoffDiff(before, after map[string]handoffEntry) string {
	var changes []string
	for path, old := range before {
		now, ok := after[path]
		if !ok {
			changes = append(changes, fmt.Sprintf("%q: deleted", path))
			continue
		}
		if old.mode != now.mode {
			changes = append(changes, fmt.Sprintf("%q: mode %v -> %v", path, old.mode, now.mode))
		}
		if !old.mtime.Equal(now.mtime) {
			changes = append(changes, fmt.Sprintf("%q: mtime %v -> %v", path, old.mtime.UTC(), now.mtime.UTC()))
		}
		if old.sum != now.sum {
			changes = append(changes, fmt.Sprintf("%q: SHA-256 changed", path))
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			changes = append(changes, fmt.Sprintf("%q: added", path))
		}
	}
	slices.Sort(changes)
	return strings.Join(changes, "\n")
}

func checkHandoffUnchanged(t *testing.T, work string, before map[string]handoffEntry, phase string) {
	t.Helper()
	if diff := handoffDiff(before, handoffSnapshot(t, work)); diff != "" {
		t.Fatalf("workspace modified after %s:\n%s", phase, diff)
	}
}

func TestWorksetHandoffSnapshot(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"read_only", ""},
		{"added", `"copy/new": added`},
		{"deleted", `"copy/input": deleted`},
		{"bytes", `"copy/input": SHA-256 changed`},
		{"file_mtime", `"copy/input": mtime`},
		{"directory_mtime", `"copy": mtime`},
		{"permissions", `"copy/input": mode`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			work := t.TempDir()
			dir := filepath.Join(work, "copy")
			file := filepath.Join(dir, "input")
			check(os.Mkdir(dir, 0700))
			check(os.WriteFile(file, []byte("old"), 0600))
			before := handoffSnapshot(t, work)
			switch tc.name {
			case "read_only":
				_, err := os.ReadFile(file)
				check(err)
				checkHandoffUnchanged(t, work, before, "read")
				return
			case "added":
				check(os.WriteFile(filepath.Join(dir, "new"), nil, 0600))
			case "deleted":
				check(os.Remove(file))
			case "bytes":
				check(os.WriteFile(file, []byte("new"), 0600))
				check(os.Chtimes(file, time.Time{}, before["copy/input"].mtime))
			case "file_mtime":
				check(os.Chtimes(file, time.Time{}, before["copy/input"].mtime.Add(-time.Hour)))
			case "directory_mtime":
				check(os.Chtimes(dir, time.Time{}, before["copy"].mtime.Add(-time.Hour)))
			case "permissions":
				// The owner write bit also toggles the Windows read-only attribute.
				check(os.Chmod(file, 0400))
				t.Cleanup(func() { check(os.Chmod(file, 0600)) })
			}
			diff := handoffDiff(before, handoffSnapshot(t, work))
			if !strings.Contains(diff, tc.want) {
				t.Fatalf("expected %q, got diff %q", tc.want, diff)
			}
		})
	}
}

// No Lantai service, account, runtime or network listener. Both transports run
// the actual executable. Invalid remote settings catch accidental initialization.
func TestWorksetHandoffCLIAndStdio(t *testing.T) {
	bin := buildConsistencyCLI(t)
	work := t.TempDir()
	env := append(consistencyEnv(), "LANTAI_SERVER=PRIVATE-invalid-origin", "LANTAI_CA_FILE=PRIVATE-missing", "LANTAI_SESSION=PRIVATE-session", "LANTAI_EXTENSIONS=PRIVATE-registry")
	cmd := exec.Command(bin, "mcp", "--handoff-only", "--workspace", work)
	cmd.Env, cmd.Dir = env, work
	var serverErr bytes.Buffer
	cmd.Stderr = &serverErr
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "offline-handoff-test", Version: "1"}, nil).Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := cs.Close(); err != nil || serverErr.Len() != 0 {
			t.Errorf("stdio close: %v %s", err, serverErr.String())
		}
	}()
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "workset_handoff" {
		t.Fatal("unexpected offline tools", list, err)
	}
	if a := list.Tools[0].Annotations; a == nil || !a.ReadOnlyHint || a.OpenWorldHint == nil || *a.OpenWorldHint {
		t.Fatal("offline workspace annotations missing")
	}

	for _, tc := range []struct{ name, blocker, reason string }{
		{"scoped_match", "", ""},
		{"missing_local", "local_missing", ""},
		{"changed_local", "local_changed", ""},
		{"same_name_wrong_digest", "runtime_model_mismatch", "digest_mismatch"},
		{"different_resolution", "runtime_model_mismatch", "resolution_mismatch"},
		{"different_category", "runtime_model_unobserved", "category_or_name_missing"},
		{"basename_only", "runtime_model_unobserved", "category_or_name_missing"},
		{"no_resolution", "runtime_model_unobserved", "resolution_or_digest_missing"},
		{"missing_digest", "runtime_model_unobserved", "resolution_or_digest_missing"},
		{"missing_node_version", "runtime_node_unobserved", "node_or_version_missing"},
		{"manual", "manual_input", "not_literal"},
		{"no_inventory", "runtime_unobserved", "inventory_missing"},
		{"stale", "runtime_unobserved", "inventory_stale"},
		{"future", "runtime_unobserved", "inventory_future"},
		{"no_time", "runtime_unobserved", "time_unobserved"},
		{"different_scope", "runtime_unobserved", "scope_mismatch"},
		{"missing_receipt_member", "receipt_missing", "input_not_pinned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := filepath.Join(work, tc.name)
			graph := handoffGraph
			switch tc.name {
			case "manual":
				graph = `{"1":{"class_type":"CheckpointLoaderSimple","inputs":{"ckpt_name":["2",0]}},"2":{"class_type":"PRIVATE-custom","inputs":{"path":"/PRIVATE-path","url":"https://PRIVATE.invalid/"}}}`
			case "missing_receipt_member":
				graph = strings.Replace(graph, "image.png", "extra.png", 1)
			}
			in := handoffFixture(t, base, graph)
			path := filepath.Join(base, "copy", "fixed", "input", "image.png")
			model := &in.RuntimeInventory.Models[0]
			switch tc.name {
			case "missing_local":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "changed_local":
				if err := os.WriteFile(path, []byte("PRIVATE-imagX"), 0600); err != nil {
					t.Fatal(err)
				}
			case "same_name_wrong_digest":
				model.SHA256 = digest.Of([]byte("another same-name model")).Hex()
			case "different_resolution":
				model.ResolvedPath = "fixed/models/alternate/same.safetensors"
			case "different_category":
				model.Category = "loras"
			case "basename_only":
				model.Name = "same.safetensors"
			case "no_resolution":
				model.ResolvedPath = ""
			case "missing_digest":
				model.SHA256 = ""
			case "missing_node_version":
				delete(in.RuntimeInventory.Nodes, "SaveImage")
			case "no_inventory":
				in.RuntimeInventory = nil
			case "stale":
				in.RuntimeInventory.ObservedAt = time.Now().UTC().Add(-25 * time.Hour).Format(time.RFC3339)
				model.SHA256 = digest.Of([]byte("ignore stale observation")).Hex()
			case "future":
				in.RuntimeInventory.ObservedAt = time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			case "no_time":
				in.RuntimeInventory.ObservedAt = ""
			case "different_scope":
				in.RuntimeInventory.ScopeID = string(ids.New())
			case "missing_receipt_member":
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), "extra.png"), []byte("PRIVATE-unselected"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			writeJSON(t, filepath.Join(base, "request.json"), in)
			before := handoffSnapshot(t, work)
			run := exec.CommandContext(t.Context(), bin, "asset", "workset", "handoff", "--input", "request.json", "--directory", "copy")
			run.Dir, run.Env = base, env
			var stdout, stderr bytes.Buffer
			run.Stdout, run.Stderr = &stdout, &stderr
			wantCode := 0
			if tc.blocker != "" {
				wantCode = 4
			}
			if err := run.Run(); run.ProcessState == nil || run.ProcessState.ExitCode() != wantCode {
				t.Fatalf("CLI %v: %s %s", err, stdout.String(), stderr.String())
			}
			checkHandoffUnchanged(t, work, before, "CLI")
			args := map[string]any{"input_file": tc.name + "/request.json", "directory": tc.name + "/copy"}
			r, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "workset_handoff", Arguments: args})
			if err != nil || r.IsError != (wantCode != 0) {
				t.Fatal("MCP status", err, string(mustJSON(r)))
			}
			checkHandoffUnchanged(t, work, before, "stdio MCP")
			for _, raw := range []string{stdout.String(), stderr.String(), string(mustJSON(r))} {
				for _, secret := range []string{"PRIVATE-", work, "https://", "class_type", "widgets_values"} {
					if strings.Contains(raw, secret) {
						t.Fatalf("leaked private value %q", secret)
					}
				}
			}
			values := consistencyJSON(t, stdout.Bytes())
			if !reflect.DeepEqual(values, consistencyJSON(t, mustJSON(r.StructuredContent))) {
				t.Fatal("CLI and stdio observations differ")
			}
			if values["execution_authorized"] != false || values["remote_rights"] != "unobserved" ||
				values["native_reopen"] != "not_tested" || values["receipt_scope"] != "historical_completed_pull" ||
				values["ready"] != nil || values["complete"] != nil {
				t.Fatal("checklist implied authority", values)
			}
			var got client.WorksetHandoffReport
			if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || !got.WorkflowInReceipt || got.WorkflowSHA256 != in.Workset.Entries[0].Files[0].SHA256 || len(got.Nodes) < 2 {
				t.Fatal(err, got)
			}
			if tc.blocker != "" && (len(got.Blockers) == 0 || got.Blockers[0].Class != tc.blocker || got.Blockers[0].Reason != tc.reason || got.Blockers[0].Action == "") {
				t.Fatal("unexpected blockers", got.Blockers)
			}
			first, image := got.Nodes[0], got.Nodes[1]
			switch tc.name {
			case "scoped_match":
				if len(got.Blockers) != 0 || !got.LocalBytes.Complete || got.LocalBytes.VerifiedCount != 3 ||
					first.ModelState != "matched" || first.ExpectedSHA256 != model.SHA256 || first.ObservedSHA256 != model.SHA256 ||
					first.ResolvedPath != model.ResolvedPath || first.Version != "0.47.0" || got.RuntimeInventory.ScopeID != in.RuntimeScopeID ||
					got.RuntimeInventory.ObservedAt != in.RuntimeInventory.ObservedAt {
					t.Fatal(got)
				}
			case "missing_local", "changed_local":
				state := strings.TrimSuffix(tc.name, "_local")
				if image.Receipt != "present" || image.LocalBytes != state || got.LocalBytes.Complete || got.LocalBytes.Dependencies[0].State != "required_"+state {
					t.Fatal(got)
				}
			case "manual":
				if first.Receipt != "manual" || image.NodeState != "manual" || len(got.Blockers) != 2 || got.Blockers[1].Reason != "unsupported_node" {
					t.Fatal(got)
				}
			case "no_inventory", "stale", "different_scope", "future", "no_time":
				if got.RuntimeInventory.State != "unobserved" || first.NodeState != "unobserved" || first.ModelState != "unobserved" || first.ObservedSHA256 != "" || first.Version != "" {
					t.Fatal(got)
				}
			case "same_name_wrong_digest", "different_resolution":
				if !got.LocalBytes.Complete || first.ModelState != "mismatch" || first.ObservedSHA256 != model.SHA256 {
					t.Fatal(got)
				}
			case "missing_receipt_member":
				if image.Receipt != "missing" || image.LocalBytes != "unobserved" || !got.LocalBytes.Complete {
					t.Fatal(got)
				}
			case "missing_node_version":
				if got.Nodes[2].NodeState != "unobserved" {
					t.Fatal(got)
				}
			default:
				if first.ModelState != "unobserved" {
					t.Fatal(got)
				}
			}
		})
	}
	t.Run("invalid_input_and_output_privacy", func(t *testing.T) {
		in := handoffFixture(t, work, handoffGraph)
		in.RuntimeInventory.Models[0].ResolvedPath = "/PRIVATE-root/model"
		writeJSON(t, filepath.Join(work, "invalid.json"), in)
		before := handoffSnapshot(t, work)
		for _, args := range [][]string{
			{"mcp", "--handoff-only", "--help"},
			{"asset", "workset", "handoff", "--input", "invalid.json", "--directory", "copy"},
			{"asset", "workset", "handoff", "--input", "scoped_match/request.json", "--directory", "scoped_match/copy", "--output", "PRIVATE-new.json"},
		} {
			run := exec.CommandContext(t.Context(), bin, args...)
			run.Dir, run.Env = work, env
			raw, err := run.CombinedOutput()
			if (args[0] == "mcp") != (err == nil) || bytes.Contains(raw, []byte("PRIVATE-")) || bytes.Contains(raw, []byte(work)) {
				t.Fatalf("unexpected CLI result %s %v", raw, err)
			}
			checkHandoffUnchanged(t, work, before, "CLI help or invalid input")
		}
		for _, args := range []map[string]any{
			{"input_file": "invalid.json", "directory": "copy"},
			{"input_file": "../PRIVATE-outside", "directory": "copy"},
			{"input_file": "scoped_match/request.json", "directory": "../PRIVATE-outside"},
		} {
			r, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "workset_handoff", Arguments: args})
			if err != nil || !r.IsError || bytes.Contains(mustJSON(r), []byte("PRIVATE-")) || bytes.Contains(mustJSON(r), []byte(work)) {
				t.Fatal("private or invalid MCP error", err, string(mustJSON(r)))
			}
			checkHandoffUnchanged(t, work, before, "invalid stdio MCP input")
		}
	})
	t.Run("bounded_pages", func(t *testing.T) {
		testHandoffPages(t, work, cs)
	})
}

func testHandoffPages(t *testing.T, work string, cs *mcp.ClientSession) {
	const count = 320
	node := `{"type":"LoadImage","widgets_values":["image.png"]}`
	base := filepath.Join(work, "pages")
	in := handoffFixture(t, base, `{"nodes":[`+strings.Repeat(node+",", count-1)+node+`]}`)
	writeJSON(t, filepath.Join(base, "request.json"), in)
	args := map[string]any{"input_file": "pages/request.json", "directory": "pages/copy"}
	call := func(wantErr bool) map[string]any {
		t.Helper()
		r, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "workset_handoff", Arguments: args})
		if err != nil || r.IsError != wantErr || len(mustJSON(r)) > mcpserver.MaxResultBytes {
			t.Fatal("unexpected handoff page", err)
		}
		return consistencyJSON(t, mustJSON(r.StructuredContent))
	}
	seen := 0
	for {
		page := call(false)
		if int(page["offset"].(float64)) != seen || !digest.ValidHex(page["report_sha256"].(string)) || page["execution_authorized"] != false {
			t.Fatal("unbound page")
		}
		for _, raw := range page["nodes"].([]any) {
			seen++
			if int(raw.(map[string]any)["node"].(float64)) != seen {
				t.Fatal("node order changed")
			}
		}
		if page["page_complete"] == true {
			break
		}
		if seen == 0 || seen >= count {
			t.Fatal("page did not advance")
		}
		args["offset"] = page["next_offset"]
		args["expected_sha256"] = page["report_sha256"]
	}
	if seen != count || args["offset"] == nil {
		t.Fatal("missing rows or no pagination", seen)
	}
	if err := os.Remove(filepath.Join(base, "copy", "fixed", "input", "image.png")); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(mustJSON(call(true)), []byte("PRECONDITION_FAILED")) {
		t.Fatal("mixed observations accepted")
	}
	delete(args, "expected_sha256")
	if !bytes.Contains(mustJSON(call(true)), []byte("SCHEMA_INVALID")) {
		t.Fatal("missing observation digest accepted")
	}
}

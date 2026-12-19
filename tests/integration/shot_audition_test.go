package integration

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/oujinhaoai/lantai/internal/client"
	"github.com/oujinhaoai/lantai/internal/identity"
	"github.com/oujinhaoai/lantai/internal/storage"
	"github.com/oujinhaoai/lantai/internal/storage/transfer"
)

func TestShotAuditionCLI(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 required for CLI sample")
	}
	e := newEnv(t, storage.Config{}, transfer.Limits{})
	_, maker := e.agent("shot-audition@synthetic", identity.RoleOwner)
	servers := assetRemoteServers(t, reopenApplication(t, e))
	root := assetRealTempDir(t)
	h := &consistencyClient{bin: buildConsistencyCLI(t), origin: "http://" + servers.Addresses.API, session: filepath.Join(root, "session.json"), token: maker.Token}
	writeJSON(t, h.session, map[string]string{"schema": "lantai.client-session/v1", "origin": h.origin, "token": h.token})
	run := func(dir, fail string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), python, append([]string{"../../scripts/shot-audition.py", "--lantai", h.bin, "--server", h.origin, "--session-file", h.session, "--directory", filepath.Join(root, dir)}, args...)...)
		cmd.Env = consistencyEnv()
		out, err := cmd.CombinedOutput()
		if bytes.Contains(out, []byte(h.token)) || bytes.Contains(out, []byte(root)) {
			t.Fatal("sensitive output")
		}
		if (err != nil) != (fail != "") || !bytes.Contains(out, []byte(fail)) {
			t.Fatalf("%s: %v %s", dir, err, out)
		}
		if fail != "" {
			if _, err := os.Stat(filepath.Join(root, dir, "production")); !os.IsNotExist(err) {
				t.Fatal("unexpected production copy")
			}
		}
	}
	run("seed", "", "create", "--project", string(e.project.ProjectID), "--select", "B")
	selection := filepath.Join(root, "seed", "selection.json")
	open := func(dir, fail, path string) { t.Helper(); run(dir, fail, "open", "--selection", path) }
	open("first", "", selection)
	load := func(path string) map[string]any {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return consistencyJSON(t, raw)
	}
	shot := load(filepath.Join(root, "seed", "shot", "shot.json"))
	tones := shot["auditions"].(map[string]any)
	receipt := filepath.Join(root, "first", "production-receipt.json")
	var r client.WorksetReceipt
	if err := json.Unmarshal(mustJSON(load(receipt)), &r); err != nil || len(r.Entries) != 4 || r.FileCount != 4 || r.State != "completed" {
		t.Fatal("wrong workset", err)
	}
	for _, k := range []string{"A", "B", "C"} {
		id := tones[k].(map[string]any)["asset_id"].(string)
		if bytes.Contains(mustJSON(r), []byte(id)) != (k == "B") {
			t.Fatal("wrong audition", k)
		}
	}
	for name, reason := range map[string]string{"version": "所选版本不符", "missing": "缺少", "purpose": "用途不符", "recipe": "固定摘要不符", "choice": "所选版本不符"} {
		doc := load(selection)
		inputs := doc["inputs"].(map[string]any)
		switch name {
		case "version":
			inputs["audio"].(map[string]any)["version_id"] = tones["A"].(map[string]any)["version_id"]
		case "missing":
			delete(inputs, "image")
		case "purpose":
			doc["purpose"] = "reference"
		case "recipe":
			doc["selected_recipe"].(map[string]any)["sha256"] = tones["A"].(map[string]any)["sha256"]
		case "choice":
			doc["choice"] = "C"
		}
		path := filepath.Join(root, name+".json")
		writeJSON(t, path, doc)
		open(name, reason, path)
	}
	work := filepath.Join(root, "first", "production")
	if err := os.Rename(filepath.Join(work, "image", "frame.png"), filepath.Join(root, "removed.png")); err != nil {
		t.Fatal(err)
	}
	if audit, err := client.AuditLocalWorkset(t.Context(), r, work); audit.Complete || audit.MissingCount != 1 {
		t.Fatal("missing image accepted", err)
	}
	invoke := func(args ...string) map[string]any {
		t.Helper()
		data, exit := h.cli(t, args...)
		if exit != 0 {
			t.Fatalf("CLI: %d %+v", exit, data)
		}
		return data
	}
	// A legitimate newer recipe must neither displace v1 nor be silently
	// accepted if substituted into the operator's copy of the selection.
	swapped := load(selection)
	ref := swapped["selected_recipe"].(map[string]any)
	next := load(filepath.Join(root, "seed", "recipe.json"))
	delete(next, "slug")
	next["asset_id"], next["base_version_id"] = ref["asset_id"], ref["version_id"]
	writeJSON(t, filepath.Join(root, "next.json"), next)
	source := filepath.Join(root, "v2")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	data := []byte(`{"tool":"another-recipe"}`)
	if err := os.WriteFile(filepath.Join(source, "recipe.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	v2 := invoke("push", "--input", filepath.Join(root, "next.json"), "--directory", source, "--state", filepath.Join(root, "v2.state"))
	if v2["version_number"] != float64(2) {
		t.Fatal("expected v2")
	}
	ref["version_id"], ref["sha256"] = v2["version_id"], fmt.Sprintf("%x", sha256.Sum256(data))
	writeJSON(t, filepath.Join(root, "swapped.json"), swapped)
	open("replaced", "配方与试音", filepath.Join(root, "swapped.json"))
	open("original", "", selection)
	// Re-read the original shot after a real current-rights restriction.
	audio := tones["B"].(map[string]any)
	rights := func() map[string]any {
		return invoke("rights", "show", "--asset", audio["asset_id"].(string), "--version", audio["version_id"].(string))
	}
	mutate := func(action string, body any) map[string]any {
		path := filepath.Join(root, action+".json")
		writeJSON(t, path, body)
		return invoke("rights", action, "--input", path, "--idempotency-key", "synthetic-shot-"+action)
	}
	view := rights()
	ev := mutate("evidence", map[string]any{"subject": view["subject"], "manifest_digest": view["manifest_digest"], "expected_revision": view["evidence_revision"], "evidence": map[string]any{"note": "Synthetic test only", "external_inputs": []any{}}})
	view = rights()
	mutate("assert", map[string]any{"subject": view["subject"], "manifest_digest": view["manifest_digest"], "expected_revision": view["revision"], "kind": "restrict", "fields": map[string]any{"usage": "reference"}, "evidence_ids": []any{ev["record_id"]}, "reason": "Synthetic production revoked"})
	open("restricted", "USE_RESTRICTED", selection)
}

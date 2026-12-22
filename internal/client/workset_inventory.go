package client

import (
	"regexp"
	"strings"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

// StaticRuntimeInventory describes one observation of one runtime. Names are
// full loader-relative names. ResolvedPath identifies the effective selection
// in workset coordinates, never a path to consult on the runtime host.
type StaticRuntimeInventory struct {
	ScopeID    string            `json:"scope_id"`
	ObservedAt string            `json:"observed_at"`
	Nodes      map[string]string `json:"nodes,omitempty"`
	Models     []RuntimeModel    `json:"models,omitempty"`
}

type RuntimeModel struct {
	Category     string `json:"category"`
	Name         string `json:"name"`
	ResolvedPath string `json:"resolved_path,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
}

type RuntimeObservation struct {
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	ScopeID    string `json:"scope_id,omitempty"`
	ObservedAt string `json:"observed_at,omitempty"`
}

type runtimeModelKey struct{ category, name string }

type runtimeIndex struct {
	target    string
	inventory *StaticRuntimeInventory
	models    map[runtimeModelKey]RuntimeModel
}

// Only release numbers and exact revision IDs can be projected as versions.
var inventoryVersion = regexp.MustCompile(`^(v?[0-9]+\.[0-9]+\.[0-9]+([-+][a-zA-Z0-9.-]+)?|[0-9a-f]{40}|[0-9a-f]{64})$`)

func indexRuntime(target string, in *StaticRuntimeInventory) (runtimeIndex, error) {
	idx := runtimeIndex{target: target, inventory: in}
	if target != "" && !ids.ID(target).Valid() {
		return idx, worksetInvalid("runtime_scope_id must be a canonical ULID")
	}
	if in == nil {
		return idx, nil
	}
	if (in.ScopeID != "" && !ids.ID(in.ScopeID).Valid()) || len(in.Nodes) > 4096 || len(in.Models) > MaxWorksetFiles {
		return idx, worksetInvalid("invalid runtime scope or inventory limits exceeded")
	}
	for _, version := range in.Nodes {
		if version != "" && (len(version) > 64 || !inventoryVersion.MatchString(version)) {
			return idx, worksetInvalid("node version must be a release number or exact revision")
		}
	}
	idx.models = make(map[runtimeModelKey]RuntimeModel, len(in.Models))
	for _, model := range in.Models {
		if !comfyModelCategory(model.Category) || worksetPath(model.Name) != nil ||
			(model.ResolvedPath != "" && worksetPath(model.ResolvedPath) != nil) ||
			(model.SHA256 != "" && !digest.ValidHex(model.SHA256)) {
			return idx, worksetInvalid("invalid inventory model category, relative path or SHA-256")
		}
		key := runtimeModelKey{model.Category, model.Name}
		if _, exists := idx.models[key]; exists {
			return idx, worksetInvalid("ambiguous inventory resolution for category and name")
		}
		idx.models[key] = model
	}
	return idx, nil
}

func (idx runtimeIndex) observe(now time.Time) RuntimeObservation {
	o := RuntimeObservation{State: "unobserved"}
	in := idx.inventory
	if in == nil {
		o.Reason = "inventory_missing"
		return o
	}
	o.ScopeID = in.ScopeID
	at, err := time.Parse(time.RFC3339, in.ObservedAt)
	if err == nil {
		o.ObservedAt = at.UTC().Format(time.RFC3339Nano)
	}
	switch {
	case in.ScopeID == "":
		o.Reason = "scope_missing"
	case idx.target != "" && idx.target != in.ScopeID:
		o.Reason = "scope_mismatch"
	case err != nil:
		o.Reason = "time_unobserved"
	case at.After(now):
		o.Reason = "inventory_future"
	case now.Sub(at) >= 24*time.Hour:
		o.Reason = "inventory_stale"
	default:
		o.State = "observed"
	}
	return o
}

func (out *WorksetHandoffReport) observeRuntime(row *HandoffNode, f ComfyPreflightFinding, idx runtimeIndex, roots map[string]string) {
	row.NodeState = "unobserved"
	model := f.Kind != "" && f.Kind != "images"
	if model {
		row.ModelState = "unobserved"
		if f.Match != nil {
			row.ExpectedSHA256 = f.Match.SHA256
		}
	}
	if out.RuntimeInventory.State != "observed" {
		return
	}
	if row.Version = idx.inventory.Nodes[f.NodeType]; row.Version != "" {
		row.NodeState = "observed"
	} else {
		out.block("runtime_node_unobserved", "node_or_version_missing", "supply_node_version", f.Node, "")
	}
	if !model || f.Match == nil {
		return
	}
	// Never match by basename, order of search roots, or a digest alone.
	name := strings.TrimPrefix(f.Path, roots[f.Kind]+"/")
	m, found := idx.models[runtimeModelKey{f.Kind, name}]
	row.ResolvedPath, row.ObservedSHA256 = m.ResolvedPath, m.SHA256
	switch {
	case !found:
		out.block("runtime_model_unobserved", "category_or_name_missing", "supply_exact_model_observation", f.Node, f.Path)
	case m.SHA256 != "" && m.SHA256 != f.Match.SHA256:
		row.ModelState = "mismatch"
		out.block("runtime_model_mismatch", "digest_mismatch", "compare_resolved_model_with_fixed_version", f.Node, f.Path)
	case m.ResolvedPath != "" && m.ResolvedPath != f.Path:
		row.ModelState = "mismatch"
		out.block("runtime_model_mismatch", "resolution_mismatch", "check_category_and_resolved_path", f.Node, f.Path)
	case m.SHA256 == "" || m.ResolvedPath == "":
		out.block("runtime_model_unobserved", "resolution_or_digest_missing", "supply_exact_model_observation", f.Node, f.Path)
	default:
		row.ModelState = "matched"
	}
}

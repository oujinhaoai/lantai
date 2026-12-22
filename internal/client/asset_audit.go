package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

type LocalWorksetFileAudit struct {
	Path      string `json:"path"`
	AssetID   string `json:"asset_id"`
	VersionID string `json:"version_id"`
	SHA256    string `json:"sha256"`
	Size      int64  `json:"size"`
	State     string `json:"state"`
}
type LocalWorksetDependencyAudit struct {
	From     string `json:"from"`
	Requires string `json:"requires"`
	State    string `json:"state"`
}
type LocalWorksetAudit struct {
	Schema                     string                        `json:"schema"`
	InputDigest                digest.Digest                 `json:"input_digest"`
	Files                      []LocalWorksetFileAudit       `json:"files"`
	Dependencies               []LocalWorksetDependencyAudit `json:"dependencies"`
	VerifiedCount              int                           `json:"verified_count"`
	MissingCount               int                           `json:"missing_count"`
	ChangedCount               int                           `json:"changed_count"`
	UnavailableCount           int                           `json:"unavailable_count"`
	Complete                   bool                          `json:"complete"`
	CurrentRemoteAuthorized    bool                          `json:"current_remote_authorized"`
	NativeContinuationVerified bool                          `json:"native_continuation_verified"`
	SourceRetirementAuthorized bool                          `json:"source_retirement_authorized"`
}

func newLocalWorksetAudit(receipt WorksetReceipt) LocalWorksetAudit {
	return LocalWorksetAudit{Schema: "lantai.client-workset-local-audit/v1", InputDigest: receipt.InputDigest, Files: []LocalWorksetFileAudit{}, Dependencies: []LocalWorksetDependencyAudit{}}
}

// AuditLocalWorkset rechecks only the exact receipt inventory, no unselected
// payload discovery, URL access, server grant, native app, repair or overwrite.
func AuditLocalWorkset(ctx context.Context, receipt WorksetReceipt, directory string) (LocalWorksetAudit, error) {
	out := newLocalWorksetAudit(receipt)
	inventory, _, _, err := comfyReceiptInventory(receipt)
	if err != nil {
		return out, err
	}
	err = withLocalWorkset(directory, func(root *os.Root) error {
		_, err := out.auditRoot(ctx, receipt, inventory, root)
		return err
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		out.Complete = false
	}
	return out, err
}

func withLocalWorkset(directory string, read func(*os.Root) error) error {
	dir, err := importAbsolute(directory)
	if err != nil {
		return err
	}
	root, err := openWorksetRoot(dir, false)
	if err != nil {
		return err
	}
	if root == nil {
		return read(nil)
	}
	defer root.Close()
	if err = read(root); err != nil {
		return err
	}
	return checkWorksetRoot(dir, root)
}

// The caller owns the pinned root and rechecks its identity before returning.
// A nil root denotes an absent working copy, never a request to create it.
func (out *LocalWorksetAudit) auditRoot(ctx context.Context, receipt WorksetReceipt, inventory map[string]ComfyPreflightMatch, root *os.Root) (map[string]string, error) {
	paths := make([]string, 0, len(inventory))
	for p := range inventory {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	states := make(map[string]string, len(paths))
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m := inventory[p]
		state := "missing"
		if root != nil {
			state = auditWorksetFile(ctx, root, p, m)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		switch state {
		case "verified":
			out.VerifiedCount++
		case "missing":
			out.MissingCount++
		case "changed":
			out.ChangedCount++
		default:
			out.UnavailableCount++
		}
		states[p] = state
		out.Files = append(out.Files, LocalWorksetFileAudit{Path: p, AssetID: m.AssetID, VersionID: m.VersionID, SHA256: m.SHA256, Size: m.Size, State: state})
	}
	for _, d := range receipt.Dependencies {
		for _, r := range d.Requires {
			state := "verified"
			if states[d.From] != "verified" {
				state = "source_" + states[d.From]
			} else if states[r] != "verified" {
				state = "required_" + states[r]
			}
			out.Dependencies = append(out.Dependencies, LocalWorksetDependencyAudit{From: d.From, Requires: r, State: state})
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out.Complete = out.VerifiedCount == len(paths)
	return states, nil
}

func auditWorksetFile(ctx context.Context, root *os.Root, p string, m ComfyPreflightMatch) string {
	if err := checkWorksetTarget(root, p, false); err != nil {
		return "unsafe_or_unavailable"
	}
	name := filepath.FromSlash(p)
	before, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return "missing"
	}
	if err != nil || !before.Mode().IsRegular() {
		return "unsafe_or_unavailable"
	}
	if before.Size() != m.Size {
		return "changed"
	}
	f, err := root.Open(name)
	if err != nil {
		return "unsafe_or_unavailable"
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || !os.SameFile(before, st) || st.Size() != m.Size {
		return "unsafe_or_unavailable"
	}
	h := sha256.New()
	n, err := io.CopyBuffer(h, io.LimitReader(contextReader{ctx, f}, m.Size), make([]byte, 256<<10))
	if err != nil {
		return "unsafe_or_unavailable"
	}
	if n != m.Size || hex.EncodeToString(h.Sum(nil)) != m.SHA256 {
		return "changed"
	}
	after, err := root.Lstat(name)
	if err != nil || !os.SameFile(st, after) || !after.Mode().IsRegular() || after.Size() != st.Size() || !after.ModTime().Equal(st.ModTime()) || checkWorksetTarget(root, p, false) != nil {
		return "unsafe_or_unavailable"
	}
	return "verified"
}

type ImportDuplicateProject struct {
	ProjectID              string `json:"project_id"`
	SelectedCount          int    `json:"selected_count"`
	UniqueDigestCount      int    `json:"unique_digest_count"`
	DuplicateSelectedCount int    `json:"duplicate_selected_count"`
	DuplicateSelectedBytes int64  `json:"duplicate_selected_bytes"`
}
type ImportPlanAudit struct {
	Schema                     string                   `json:"schema"`
	PlanDigest                 string                   `json:"plan_digest"`
	VerifiedCurrentSource      bool                     `json:"verified_current_source"`
	Projects                   []ImportDuplicateProject `json:"projects"`
	UncoveredCount             int                      `json:"uncovered_count"`
	EstimateOnly               bool                     `json:"estimate_only"`
	SourceRetirementAuthorized bool                     `json:"source_retirement_authorized"`
}

// AuditImportPlan uses the original plan validation, then groups identical
// selected bytes within each declared project. It never converts identities or
// versions into one asset, deduplicates across projects, or changes the plan.
func AuditImportPlan(ctx context.Context, p ImportPlan, dir string) (ImportPlanAudit, error) {
	out := ImportPlanAudit{Schema: "lantai.client-import-plan-audit/v1", PlanDigest: p.Digest, Projects: []ImportDuplicateProject{}, EstimateOnly: true}
	if err := ValidateImportPlan(ctx, p, dir); err != nil {
		return out, err
	}
	groups := map[string]*ImportDuplicateProject{}
	seen := map[string]map[string]int64{}
	for _, a := range p.Input.Assets {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		id := a.Push.ProjectID
		if !ids.ID(id).Valid() {
			return out, worksetInvalid("invalid declared project ID in import plan")
		}
		if groups[id] == nil {
			groups[id] = &ImportDuplicateProject{ProjectID: id}
			seen[id] = map[string]int64{}
		}
		g := groups[id]
		for _, f := range a.Push.Content.Files {
			g.SelectedCount++
			if n, ok := seen[id][f.SHA256]; ok {
				if n != f.Size {
					return out, worksetInvalid("same digest has inconsistent size")
				}
				g.DuplicateSelectedCount++
				g.DuplicateSelectedBytes += n
			} else {
				seen[id][f.SHA256] = f.Size
				g.UniqueDigestCount++
			}
		}
	}
	ids := make([]string, 0, len(groups))
	for id := range groups {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		out.Projects = append(out.Projects, *groups[id])
	}
	out.VerifiedCurrentSource = true
	out.UncoveredCount = len(p.Uncovered)
	return out, ctx.Err()
}

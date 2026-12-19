package client

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/oujinhaoai/lantai/internal/catalog/pathrule"
)

// CardPreflight describes names and file metadata only. It has no plan digest,
// upload request, approval or source identity usable by ApplyReviewedImport.
type CardPreflight struct {
	Schema    string               `json:"schema"`
	ProjectID string               `json:"project_id"`
	BatchID   string               `json:"batch_id"`
	Entries   []CardPreflightEntry `json:"entries"`
	Blocked   bool                 `json:"blocked"`
	ScanIssue string               `json:"scan_issue,omitempty"`
}
type CardPreflightEntry struct {
	Path         string   `json:"path,omitempty"`
	Kind         string   `json:"kind"`
	Size         int64    `json:"size"`
	PairID       string   `json:"pair_id,omitempty"`
	MissingKinds []string `json:"missing_kinds,omitempty"`
	Blocker      string   `json:"blocker,omitempty"`
}

func cardPathIssue(name string, entry fs.DirEntry) string {
	switch {
	case strings.HasPrefix(path.Base(name), ".") || importCredentialPath(name):
		return "hidden_or_sensitive"
	case SafeRelative(name) != nil || pathrule.Check(name) != nil:
		return "unsafe_path"
	case entry.Type()&os.ModeSymlink != 0:
		return "symlink"
	}
	return ""
}

func cardPrefix(card CardSelection) string {
	return string(card.ProjectID) + "\x00" + card.BatchID + "\x00"
}

// PreflightCard never opens file contents. Selection, hashing and approval
// remain separate steps. A blocked tree is reported without dropping entries.
func PreflightCard(ctx context.Context, in ImportInput, dir string) (CardPreflight, error) {
	var result CardPreflight
	if in.Schema != ImportInputSchema || in.Card == nil || len(in.Assets) != 0 || len(in.Excluded) != 0 || !in.Card.ProjectID.Valid() || !cardBatch.MatchString(in.Card.BatchID) {
		return result, errors.New("client: preflight requires an explicit card selection with project and batch")
	}
	physical, err := importAbsolute(dir)
	if err != nil {
		return result, errors.New("client: select an existing card directory without links")
	}
	root, err := openWorksetRoot(physical, false)
	if err != nil || root == nil {
		return result, errors.New("client: select an existing card directory without links")
	}
	defer root.Close()
	base, err := root.Stat(".")
	if err != nil {
		return result, errors.New("client: cannot inspect card directory")
	}
	result = CardPreflight{Schema: "lantai.card-preflight/v1", ProjectID: string(in.Card.ProjectID), BatchID: in.Card.BatchID, Entries: []CardPreflightEntry{}}
	seen := map[string]bool{}
	count := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			result.ScanIssue = "unreadable_tree"
			return fs.SkipAll
		}
		if name == "." {
			return nil
		}
		count++
		if count > MaxImportFiles {
			result.ScanIssue = "entry_limit"
			return fs.SkipAll
		}
		row := CardPreflightEntry{Path: name, Kind: cardKind(name), Blocker: cardPathIssue(name, entry)}
		key := pathrule.Key(name)
		if row.Blocker == "hidden_or_sensitive" || row.Blocker == "unsafe_path" {
			row.Path = ""
		}
		if row.Blocker == "" && seen[key] {
			row.Blocker = "path_collision"
		}
		seen[key] = true
		if row.Blocker == "" {
			st, e := root.Lstat(name)
			switch {
			case e != nil || st.IsDir() != entry.IsDir():
				row.Blocker = "metadata_unavailable"
			case !st.IsDir() && !st.Mode().IsRegular():
				row.Blocker = "non_regular"
			default:
				row.Blocker = cardMetadataIssue(base, st)
				if !st.IsDir() {
					row.Size = st.Size()
				}
			}
		}
		if entry.IsDir() && row.Blocker == "" {
			return nil
		}
		if len(result.Entries) >= MaxImportAssets {
			result.ScanIssue = "file_limit"
			return fs.SkipAll
		}
		if entry.IsDir() {
			row.Kind = "directory"
		}
		if row.Kind == "" {
			row.Kind = "unknown"
		}
		if row.Blocker == "" {
			switch {
			case row.Kind == "unknown":
				row.Blocker = "unknown_format"
			case row.Size < 0 || row.Size > maxCardFileBytes:
				row.Blocker = "file_size"
			case pathrule.CheckSlug(cardSlug(in.Card.BatchID, name)) != nil:
				row.Blocker = "unsafe_slug"
			}
		}
		result.Entries = append(result.Entries, row)
		if entry.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return CardPreflight{}, err
	}
	if checkWorksetRoot(physical, root) != nil {
		return CardPreflight{}, errors.New("client: selected card directory changed")
	}
	if len(result.Entries) == 0 && result.ScanIssue == "" {
		result.ScanIssue = "empty_selection"
	}
	slices.SortStableFunc(result.Entries, func(a, b CardPreflightEntry) int { return strings.Compare(a.Path, b.Path) })
	groups := map[string]map[string]int{}
	for _, item := range result.Entries {
		if item.Blocker != "" {
			continue
		}
		stem := cardStem(item.Path)
		if groups[stem] == nil {
			groups[stem] = map[string]int{}
		}
		groups[stem][item.Kind]++
	}
	result.Blocked = result.ScanIssue != ""
	for i := range result.Entries {
		item := &result.Entries[i]
		if item.Blocker != "" {
			result.Blocked = true
			continue
		}
		stem := cardStem(item.Path)
		group := groups[stem]
		for _, kind := range []string{"raw", "jpeg", "wav"} {
			if group[kind] == 0 {
				item.MissingKinds = append(item.MissingKinds, kind)
			}
			if group[kind] > 1 {
				item.Blocker = "ambiguous_pair"
				result.Blocked = true
			}
		}
		if len(group) > 1 && item.Blocker == "" && result.ScanIssue == "" {
			item.PairID = importSHA([]byte(cardPrefix(*in.Card) + stem))
		}
	}
	return result, ctx.Err()
}

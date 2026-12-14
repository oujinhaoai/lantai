package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/catalog/pathrule"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

// CardSelection is an opt-in alternative to a hand-written asset list. A batch
// identifies one selected tree in one project, never a content digest.
type CardSelection struct {
	ProjectID ids.ID          `json:"project_id"`
	BatchID   string          `json:"batch_id"`
	Rights    manifest.Rights `json:"rights"`
}

type CardSource struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	PairID string `json:"pair_id,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

var cardBatch = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// Keep at most one verified, immutable source in memory during a transfer.
// Reopening a path after creating an upload could send a substituted file.
const maxCardFileBytes = 128 << 20

func cardKind(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".raw", ".dng", ".arw", ".cr2", ".cr3", ".nef", ".raf", ".orf", ".rw2":
		return "raw"
	case ".jpg", ".jpeg":
		return "jpeg"
	case ".wav":
		return "wav"
	}
	return ""
}

func cardStem(name string) string {
	return pathrule.Key(strings.TrimSuffix(name, path.Ext(name)))
}

func prepareCard(ctx context.Context, card CardSelection, dir string) (ImportPlan, error) {
	var empty ImportPlan
	if !card.ProjectID.Valid() || !cardBatch.MatchString(card.BatchID) {
		return empty, errors.New("client: card requires a project ULID and a stable batch_id")
	}
	physical, err := importAbsolute(dir)
	if err != nil {
		return empty, err
	}
	root, err := openWorksetRoot(physical, false)
	if err != nil || root == nil {
		return empty, errors.New("client: select an existing card directory without links")
	}
	defer root.Close()
	// Inventory first, without reading payloads. Reject unknown files, ambiguous
	// pairs and unsafe names rather than silently excluding them from review.
	var names []string
	seen := map[string]bool{}
	groups := map[string]map[string]bool{}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		key := pathrule.Key(name)
		if len(seen) >= MaxImportFiles || seen[key] || SafeRelative(name) != nil || pathrule.Check(name) != nil ||
			strings.HasPrefix(path.Base(name), ".") || importCredentialPath(name) || entry.Type()&os.ModeSymlink != 0 {
			return errors.New("client: unsafe, duplicate or excessive card entries")
		}
		seen[key] = true
		if entry.IsDir() {
			return nil
		}
		kind, stem := cardKind(name), cardStem(name)
		if !entry.Type().IsRegular() || kind == "" || len(names) >= MaxImportAssets || pathrule.CheckSlug(cardSlug(card.BatchID, name)) != nil {
			return errors.New("client: card requires at most 1000 portable RAW, JPEG or WAV files")
		}
		if groups[stem] == nil {
			groups[stem] = map[string]bool{}
		}
		if groups[stem][kind] {
			return errors.New("client: ambiguous card pair, multiple files of the same kind share a stem")
		}
		groups[stem][kind] = true
		names = append(names, name)
		return nil
	})
	if err != nil {
		return empty, err
	}
	if len(names) == 0 {
		return empty, errors.New("client: empty card selection")
	}
	slices.Sort(names)
	p := ImportPlan{Schema: ImportPlanSchema, SourceRoot: physical, Input: ImportInput{Schema: ImportInputSchema, Card: &card}, SelectedFiles: len(names), Uncovered: []ImportDiscovery{}}
	rights, err := json.Marshal(card.Rights)
	if err != nil {
		return empty, err
	}
	prefix := string(card.ProjectID) + "\x00" + card.BatchID + "\x00"
	for _, name := range names {
		src, identity, _, err := readCardFile(ctx, root, name, false)
		if err != nil {
			return empty, err
		}
		stem := cardStem(name)
		if len(groups[stem]) > 1 {
			src.PairID = importSHA([]byte(prefix + stem))
		}
		key := importSHA([]byte(prefix + name))
		extra := map[string]string{"source_path": name, "source_kind": src.Kind, "batch_id": card.BatchID, "occurrence_id": key}
		if src.PairID != "" {
			extra["pair_id"] = src.PairID
		}
		meta, err := json.Marshal(map[string]any{"extra": extra})
		if err != nil {
			return empty, err
		}
		typ := "image"
		if src.Kind == "wav" {
			typ = "audio"
		}
		push := PushInput{ProjectID: string(card.ProjectID), Slug: cardSlug(card.BatchID, name), Content: ContentInput{
			AssetType: typ, Rights: rights, Metadata: meta, Files: []InputFile{{Path: name, Role: "primary", Size: src.Size, SHA256: src.SHA256}},
		}}
		if _, err = cardManifestDigest(push); err != nil {
			return empty, err
		}
		p.Input.Assets = append(p.Input.Assets, ImportAsset{Key: key, Directory: ".", Classification: "unknown", Source: &src, SourceIdentity: identity, Push: push})
		p.SelectedBytes += src.Size
	}
	if err = checkWorksetRoot(physical, root); err != nil {
		return empty, err
	}
	p.Digest, err = importPlanDigest(p)
	if err != nil {
		return empty, err
	}
	return p, ctx.Err()
}

func cardSlug(batch, name string) string { return "cards/" + batch + "/" + name }

// Use the same normalization as CommitVersion. The digest binds the path, byte
// hash, pair, batch, type and declared rights to the exact version receipt.
func cardManifestDigest(push PushInput) (digest.Digest, error) {
	if len(push.Content.Files) != 1 {
		return "", errors.New("client: expected one file per card occurrence")
	}
	in := manifest.Input{AssetType: manifest.AssetType(push.Content.AssetType), Files: []manifest.InputFile{manifest.InputFile(push.Content.Files[0])}}
	if err := json.Unmarshal(push.Content.Rights, &in.Rights); err != nil {
		return "", err
	}
	if err := json.Unmarshal(push.Content.Metadata, &in.Metadata); err != nil {
		return "", err
	}
	content, err := manifest.Normalize(in)
	if err != nil {
		return "", err
	}
	return content.Digest()
}

func readCardFile(ctx context.Context, root *os.Root, name string, snapshot bool) (CardSource, string, []byte, error) {
	var src CardSource
	if err := checkWorksetTarget(root, name, false); err != nil {
		return src, "", nil, err
	}
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() < 0 || st.Size() > maxCardFileBytes {
		return src, "", nil, errors.New("client: expected a regular card file of at most 128 MiB")
	}
	f, err := root.Open(name)
	if err != nil {
		return src, "", nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(st, opened) || st.Size() != opened.Size() {
		return src, "", nil, errors.New("client: card file replaced while opening")
	}
	identity, err := cardIdentity(root, f)
	if err != nil {
		return src, "", nil, err
	}
	src = CardSource{Path: name, Kind: cardKind(name), Size: st.Size()}
	var data []byte
	if snapshot {
		data = make([]byte, st.Size())
		if _, err = io.ReadFull(contextReader{ctx, f}, data); err != nil {
			return src, "", nil, err
		}
		src.SHA256 = importSHA(data)
	} else {
		src.SHA256, src.Size, err = hashFile(ctx, f)
		if err != nil {
			return src, "", nil, err
		}
	}
	after, err := root.Lstat(name)
	current, idErr := cardIdentity(root, f)
	if err != nil || idErr != nil || !os.SameFile(st, after) || identity != current || checkWorksetTarget(root, name, false) != nil {
		return src, "", nil, errors.New("client: card file changed while reading")
	}
	return src, identity, data, ctx.Err()
}

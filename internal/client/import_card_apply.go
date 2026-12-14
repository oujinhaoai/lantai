package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/oujinhaoai/lantai/internal/contract/canonjson"
	"github.com/oujinhaoai/lantai/internal/contract/digest"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

// CheckImportOutput rejects a conflicting export before an approved write.
// A completed, identical batch can be printed again from its original state.
// The final atomic WriteOriginal still protects against concurrent creators.
func (o *PinnedPrivateOutput) CheckImportOutput(stateDirectory, approvedDigest string) error {
	var exported ImportReport
	err := o.loadState(&exported)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !exported.Complete || exported.PlanDigest != approvedDigest {
		return errors.New("client: retain previous import reports and select a new output")
	}
	state, err := importAbsolute(stateDirectory)
	if err != nil {
		return err
	}
	if err := importNoLinks(state, false); err != nil {
		return err
	}
	var saved ImportReport
	if err = LoadState(filepath.Join(state, "import.json"), &saved); err != nil {
		return err
	}
	a, _ := json.Marshal(exported)
	b, _ := json.Marshal(saved)
	if !bytes.Equal(a, b) {
		return errors.New("client: existing output does not match original batch state")
	}
	return nil
}

// A card upload is one ordinary Push, with a fixed single-file reader and a
// stricter receipt projection. The existing upload/commit journal is the only
// per-entry recovery state.
type cardUpload struct {
	*PinnedPrivateOutput
	root      *os.Root
	directory string
	item      ImportAsset
	instance  string
	snapshot  []byte
}

func (u *cardUpload) read(ctx context.Context, snapshot bool) error {
	if err := checkWorksetRoot(u.directory, u.root); err != nil {
		return err
	}
	src, id, data, err := readCardFile(ctx, u.root, u.item.Source.Path, snapshot)
	if err != nil {
		return err
	}
	if id != u.item.SourceIdentity || src.SHA256 != u.item.Source.SHA256 || src.Size != u.item.Source.Size {
		return errcode.New(errcode.HashMismatch, "client: card original changed, preserve the original plan and state")
	}
	u.snapshot = data
	return checkWorksetRoot(u.directory, u.root)
}

func (u *cardUpload) recheck(ctx context.Context) error { return u.read(ctx, false) }

func (u *cardUpload) checkState(s PushState) error {
	if s.CreateKey != "card.create."+u.item.Key || s.CommitKey != "card.commit."+u.item.Key ||
		(s.UploadID == "") != (s.OperationID == "") || s.UploadID != "" && (!ids.ID(s.UploadID).Valid() || !ids.ID(s.OperationID).Valid()) ||
		s.Committing && s.UploadID == "" || len(s.Result) != 0 && !s.Committing {
		return errors.New("client: card entry keys or upload binding changed")
	}
	return nil
}

func (u *cardUpload) matches(upload Upload) bool {
	return ids.ID(upload.UploadID).Valid() && ids.ID(upload.OperationID).Valid() &&
		upload.ProjectID == u.item.Push.ProjectID && len(upload.Files) == 1 &&
		upload.Files[0].SHA256 == u.item.Source.SHA256 && upload.Files[0].Size == u.item.Source.Size
}

// A lost POST may also have stopped before the ledger reserved the version.
// Only the same, still-open verified upload permits replay in this case.
// A missing operation alone never means that the commit did not happen.
func (u *cardUpload) reconcile(ctx context.Context, c *Client, s PushState, op Response, lookupErr error) error {
	if lookupErr != nil {
		var api *APIError
		if !errors.As(lookupErr, &api) || api.Protocol || api.Body.Code != errcode.NotFound || len(s.Result) != 0 {
			return lookupErr
		}
	} else {
		var view struct {
			ID    string `json:"operation_id"`
			Stage string `json:"stage"`
		}
		if op.Decode(&view) != nil || view.ID != s.OperationID {
			return errors.New("client: original card operation not observed")
		}
		switch view.Stage {
		case "prepared", "installed", "committed", "projected":
		default:
			return errors.New("client: original card operation requires reconciliation")
		}
	}
	r, err := c.Do(ctx, http.MethodGet, "/api/v1/uploads/"+s.UploadID, nil, Options{})
	if err != nil {
		return err
	}
	var upload Upload
	if r.Decode(&upload) != nil || !u.matches(upload) || upload.UploadID != s.UploadID || upload.OperationID != s.OperationID ||
		upload.Files[0].State != "verified" || (upload.State != "open" && (lookupErr != nil || upload.State != "completed")) {
		return errors.New("client: original verified upload cannot be confirmed")
	}
	return nil
}

// Only retain fields needed to validate and recover this exact receipt. Never
// persist arbitrary server response fields, transfer URLs or credentials.
func (u *cardUpload) receipt(s PushState) (json.RawMessage, error) {
	var r struct {
		ProjectID          string           `json:"project_id"`
		AssetID            ids.ID           `json:"asset_id"`
		VersionID          ids.ID           `json:"version_id"`
		OperationID        string           `json:"operation_id"`
		Ref                ids.PermanentRef `json:"ref"`
		Slug               string           `json:"slug"`
		ManifestDigest     digest.Digest    `json:"manifest_digest"`
		CommittedAt        time.Time        `json:"committed_at"`
		DescriptionPending bool             `json:"description_pending"`
		DescriptionError   errcode.Code     `json:"description_error,omitempty"`
	}
	md, err := cardManifestDigest(u.item.Push)
	if err != nil || canonjson.Validate(s.Result) != nil || json.Unmarshal(s.Result, &r) != nil ||
		r.ProjectID != u.item.Push.ProjectID || r.Slug != u.item.Push.Slug || r.ManifestDigest != md ||
		r.OperationID != s.OperationID || r.CommittedAt.IsZero() || r.Ref.Validate(true) != nil ||
		string(r.Ref.InstanceID) != u.instance || r.Ref.AssetID != r.AssetID || r.Ref.VersionID != r.VersionID {
		return nil, errors.New("client: missing or mismatched exact card commit receipt")
	}
	if _, ok := errcode.Lookup(r.DescriptionError); !ok {
		r.DescriptionError = ""
	}
	return json.Marshal(r)
}

func (u *cardUpload) saveState(value any) error {
	s, ok := value.(PushState)
	if !ok {
		return errors.New("client: invalid card push state")
	}
	if err := u.checkState(s); err != nil {
		return err
	}
	if len(s.Result) != 0 {
		raw, err := u.receipt(s)
		if err != nil {
			return err
		}
		s.Result = raw
	}
	return u.PinnedPrivateOutput.saveState(s)
}

func (c *Client) pushCard(ctx context.Context, u *cardUpload, previous ImportResult) (Response, error) {
	unlock, err := u.lockState()
	if err != nil {
		return Response{}, err
	}
	defer unlock()
	raw, err := json.Marshal(u.item.Push)
	if err != nil {
		return Response{}, err
	}
	var s PushState
	err = u.loadState(&s)
	if errors.Is(err, os.ErrNotExist) && previous.Status == "not_attempted" {
		s = PushState{Schema: "lantai.client-push/v1", Origin: c.Origin(), RequestHash: importSHA(raw), CreateKey: "card.create." + u.item.Key, CommitKey: "card.commit." + u.item.Key}
		err = u.saveState(s)
	}
	if err != nil {
		return Response{}, err
	}
	if s.Schema != "lantai.client-push/v1" || s.Origin != c.Origin() || s.RequestHash != importSHA(raw) || u.checkState(s) != nil ||
		previous.OperationID != "" && previous.OperationID != s.OperationID {
		return Response{}, errors.New("client: original card push state does not match this occurrence")
	}
	if len(s.Result) > 0 {
		receipt, err := u.receipt(s)
		if err != nil {
			return Response{}, err
		}
		row, err := importReceipt(u.item.Key, receipt)
		if err != nil {
			return Response{}, err
		}
		if importCommitted(previous.Status) && (row.AssetID != previous.AssetID || row.VersionID != previous.VersionID) {
			return Response{}, errors.New("client: card receipt changed identity")
		}
		if row.Status == "committed" {
			return Response{Body: receipt}, nil
		}
	}
	if previous.Status == "committed" || previous.Status == "description_pending" && len(s.Result) == 0 {
		return Response{}, errors.New("client: missing original committed card receipt")
	}
	if err := u.read(ctx, !s.Committing); err != nil {
		return Response{}, err
	}
	return c.pushPrepared(ctx, u.item.Push, u.directory, u, false, u)
}

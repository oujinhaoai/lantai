package query

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

func TestCandidateChineseTermsAndLexicalSimilarity(t *testing.T) {
	f := setup(t)
	closeMatch := f.add(f.project, "雨夜街道")
	closeMatch.Description.Summary = "雪山附近的街景"
	closeMatch.Description.Tags = []string{"场景", "Café"}
	f.source.assets[closeMatch.Asset.AssetID] = closeMatch
	secondary := f.add(f.project, "雨夜灯光")
	secondary.Description.Summary = "雪山"
	secondary.Description.Tags = []string{"场景", "Café"}
	f.source.assets[secondary.Asset.AssetID] = secondary
	unrelated := f.add(f.project, "雨景")
	unrelated.Description.Tags = []string{"场景", "Café"}
	f.source.assets[unrelated.Asset.AssetID] = unrelated
	hidden := f.add(ids.New(), "雨夜街道 雪山")
	hidden.Description.Tags = []string{"场景", "Café"}
	f.source.assets[hidden.Asset.AssetID] = hidden
	f.build()
	req := CandidateRequest{Who: f.who, Filter: Filter{ProjectID: f.project, Text: "雪山，雨夜", Tags: []string{"场景", "Cafe\u0301"}}, Mode: "terms"}
	got, err := f.s.Candidates(t.Context(), req)
	if err != nil || got.Method != TermMethod || !got.Complete || got.Truncated || len(got.Items) != 2 {
		t.Fatal("Chinese AND search", got, err)
	}
	if !slices.ContainsFunc(got.Items, func(v Candidate) bool { return v.AssetID == closeMatch.Asset.AssetID }) {
		t.Fatal("two-character match missing")
	}
	req.Filter.Tags = []string{"café"}
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) != 0 {
		t.Fatal("tags must remain case-sensitive", got, err)
	}
	req.Filter.Tags = nil
	req.Filter.Text = "雨夜街道"
	req.Mode = "similar"
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || got.Method != SimilarityMethod || len(got.Items) != 2 || got.Items[0].AssetID != closeMatch.Asset.AssetID ||
		got.Items[0].Score <= got.Items[1].Score {
		t.Fatal("lexical ranking", got, err)
	}
	req.Filter.Text = ""
	req.SimilarTo = closeMatch.Asset.AssetID
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) == 0 || slices.ContainsFunc(got.Items, func(v Candidate) bool { return v.AssetID == closeMatch.Asset.AssetID }) {
		t.Fatal("seed must be excluded", got, err)
	}
	req.SimilarTo = hidden.Asset.AssetID
	_, err = f.s.Candidates(t.Context(), req)
	code(t, err, errcode.NotFound)
	req.SimilarTo = ""
	req.Filter.Text = "雪山"
	req.Filter.ProjectID = hidden.Asset.ProjectID
	_, err = f.s.Candidates(t.Context(), req)
	code(t, err, errcode.NotFound)
}

func TestCandidateCurrentMetadataRightsAndIndexRebuild(t *testing.T) {
	f := setup(t)
	a := f.add(f.project, "旧版雨夜")
	a.Description.Tags = []string{"原标签"}
	f.source.assets[a.Asset.AssetID] = a
	secret := f.add(f.project, "旧版雨夜")
	secret.Description.Sensitivity = "personal"
	f.source.assets[secret.Asset.AssetID] = secret
	restricted := f.add(f.project, "旧版雨夜")
	f.rights.Restrict(restricted.Latest.VersionID, authz.PurposeArchiveReview)
	f.build()
	req := CandidateRequest{Who: f.who, Mode: "terms", Filter: Filter{ProjectID: f.project, Text: "旧版雨夜"}}
	got, err := f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) != 1 || got.Items[0].AssetID != a.Asset.AssetID {
		t.Fatal("hidden candidates leaked", got, err)
	}
	raw, _ := json.Marshal(got)
	for _, id := range []ids.ID{secret.Asset.AssetID, restricted.Asset.AssetID} {
		if strings.Contains(string(raw), string(id)) {
			t.Fatal("hidden identity in candidate output")
		}
	}
	// Description changes are taken from the current authority even before
	// projection catch-up. Removed terms/tags must not return stale titles.
	a.Description.Title = "当前晨雾"
	a.Description.Slug = "current"
	a.Description.Tags = []string{"新标签"}
	a.Description.Revision++
	f.source.assets[a.Asset.AssetID] = a
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) != 0 {
		t.Fatal("stale metadata returned", got, err)
	}
	req.Filter.Text = "晨雾"
	req.Filter.Tags = []string{"新标签"}
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) != 1 || got.Items[0].Revision != a.Description.Revision {
		t.Fatal("current metadata missing", got, err)
	}
	prior := got.Items
	f.build()
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || !slices.Equal(got.Items, prior) {
		t.Fatal("rebuild changed ranking", got, err)
	}
	f.rights.Restrict(a.Latest.VersionID, authz.PurposeArchiveReview)
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) != 0 {
		t.Fatal("stale rights exposed result", got, err)
	}
	f.rights.Clear(a.Latest.VersionID)
	f.az.Revoke(f.who.PrincipalID, f.project)
	_, err = f.s.Candidates(t.Context(), req)
	code(t, err, errcode.TokenRevoked)
	f.az.Grant(f.who.PrincipalID, f.project, catalog.ActionRead)
	f.who = f.az.OpenSession(f.who.PrincipalID, time.Hour)
	req.Who = f.who
	delete(f.source.assets, a.Asset.AssetID)
	delete(f.source.versions, a.Latest.VersionID)
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) != 0 {
		t.Fatal("deleted object survived stale index", got, err)
	}
}

func TestCandidateBeyondOldBudgetAndValidation(t *testing.T) {
	f := setup(t)
	for range candidateDirectLimit + 1 {
		f.add(f.project, "合成雨夜")
	}
	f.build()
	req := CandidateRequest{Who: f.who, Filter: Filter{ProjectID: f.project, Text: "雨夜"}, Mode: "terms", Limit: 3}
	got, err := f.s.Candidates(t.Context(), req)
	if err != nil || !got.Complete || got.Truncated || len(got.Items) != 3 {
		t.Fatal("old budget or Top-K clipped projection coverage", got, err)
	}
	if !slices.IsSortedFunc(got.Items, func(a, b Candidate) int { return strings.Compare(string(a.AssetID), string(b.AssetID)) }) {
		t.Fatal("ties not deterministic")
	}
	req.Filter.ProjectID = ""
	_, err = f.s.Candidates(t.Context(), req)
	code(t, err, errcode.SchemaInvalid)
	req.Filter.ProjectID = f.project
	req.Filter.Text = "？！"
	_, err = f.s.Candidates(t.Context(), req)
	code(t, err, errcode.SchemaInvalid)
	req.Filter.Text = "雨夜"
	req.Limit = 21
	_, err = f.s.Candidates(t.Context(), req)
	code(t, err, errcode.SchemaInvalid)
}

func TestCandidateStaleVersionAndHiddenSeed(t *testing.T) {
	f := setup(t)
	seed := f.add(f.project, "雨夜街景")
	other := f.add(f.project, "雨夜街道")
	f.build()
	req := CandidateRequest{Who: f.who, Mode: "similar", SimilarTo: seed.Asset.AssetID, Filter: Filter{ProjectID: f.project}}
	f.rights.Restrict(seed.Latest.VersionID, authz.PurposeArchiveReview)
	_, err := f.s.Candidates(t.Context(), req)
	code(t, err, errcode.NotFound)
	f.rights.Clear(seed.Latest.VersionID)
	v := f.source.versions[other.Latest.VersionID]
	v.Version.VersionID = ids.New()
	v.Version.VersionNumber = 2
	f.source.versions[v.Version.VersionID] = v
	other.Latest = v.Version
	f.source.assets[other.Asset.AssetID] = other
	got, err := f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) != 0 {
		t.Fatal("stale index must not combine old rights with new metadata", got, err)
	}
	f.log.add("version.committed", other.Asset.AssetID, 2)
	if _, err = f.s.CatchUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, err = f.s.Candidates(t.Context(), req)
	if err != nil || len(got.Items) != 1 || got.Items[0].VersionID != v.Version.VersionID {
		t.Fatal("new authoritative version after catchup missing", got, err)
	}
}

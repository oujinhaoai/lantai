package query

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/commands"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

const (
	candidateScanLimit   = 512
	candidateResultLimit = 20
	TermMethod           = "literal_terms/v1"
	SimilarityMethod     = "character_ngrams/v1"
)

type CandidateRequest struct {
	Who       authz.Context
	Filter    Filter
	Mode      string
	SimilarTo ids.ID
	Limit     int
}

// Candidate is a bounded discovery hint, not an approval or a grant. Resolve
// its exact version through the regular authorized read path before use.
type Candidate struct {
	AssetID   ids.ID             `json:"asset_id"`
	ProjectID ids.ID             `json:"project_id"`
	VersionID ids.ID             `json:"version_id"`
	AssetType manifest.AssetType `json:"asset_type"`
	Title     string             `json:"title"`
	Revision  int64              `json:"revision"`
	Score     int                `json:"score"`
}
type CandidatePage struct {
	Items     []Candidate `json:"items"`
	Method    string      `json:"method"`
	Complete  bool        `json:"complete"`
	Truncated bool        `json:"truncated"`
	State     State       `json:"state"`
}

// Candidate discovery is restricted to one explicit authorized project. It
// reads at most 512 indexed identities, rechecks each current version's
// authoritative visibility and description before ranking, and never counts
// or ranks hidden data. A projection can lag, so completion is relative to
// the scanned index generation, not proof of an exhaustive authoritative set.
func (s *Service) Candidates(ctx context.Context, req CandidateRequest) (CandidatePage, error) {
	var out CandidatePage
	if !utf8.ValidString(req.Filter.Text) {
		return out, errcode.New(errcode.SchemaInvalid, "query text must be valid Unicode")
	}
	f, err := cleanFilter(req.Filter)
	if err != nil {
		return out, err
	}
	if !f.ProjectID.Valid() || f.IncludeArchived {
		return out, errcode.New(errcode.SchemaInvalid, "candidate search requires a single explicit project and non-archived assets")
	}
	if req.Mode != "terms" && req.Mode != "similar" {
		return out, errcode.New(errcode.SchemaInvalid, "candidate mode must be terms or similar")
	}
	if (f.Text == "") == (req.SimilarTo == "") || (req.SimilarTo != "" && (req.Mode != "similar" || !req.SimilarTo.Valid())) ||
		utf8.RuneCountInString(f.Text) > 512 || !utf8.ValidString(f.Text) {
		return out, errcode.New(errcode.SchemaInvalid, "provide query text (at most 512 characters), or a same-project similar_to asset in similar mode")
	}
	if req.Limit == 0 {
		req.Limit = candidateResultLimit
	}
	if req.Limit < 1 || req.Limit > candidateResultLimit {
		return out, errcode.New(errcode.SchemaInvalid, "candidate limit must be between 1 and 20")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lctx, held, err := s.gate.Coordinator().Acquire(ctx, commands.Request{Security: commands.ModeShared})
	if err != nil {
		return out, err
	}
	defer held.Release()
	decision, err := s.authz.Authorize(lctx, req.Who, catalog.ActionRead, authz.Resource{ProjectID: f.ProjectID, Kind: "project", ID: f.ProjectID})
	if err != nil {
		return out, err
	}
	if !decision.Allowed {
		switch decision.Code {
		case errcode.AuthRequired, errcode.TokenExpired, errcode.TokenRevoked:
			return out, decision.Err()
		default:
			return out, errcode.New(errcode.NotFound, "")
		}
	}
	st, err := s.State(lctx)
	if err != nil {
		return out, err
	}
	if st.Generation == 0 {
		return out, expired("index requires a full rebuild")
	}
	out = CandidatePage{Items: []Candidate{}, State: st, Complete: true}
	source := f.Text
	if req.SimilarTo != "" {
		var version ids.ID
		err = s.db.QueryRowContext(lctx, `SELECT latest_version_id FROM query_assets WHERE project_id=? AND asset_id=?`, f.ProjectID, req.SimilarTo).Scan(&version)
		if errors.Is(err, sql.ErrNoRows) {
			return CandidatePage{}, errcode.New(errcode.NotFound, "")
		}
		if err != nil {
			return CandidatePage{}, err
		}
		seed, ok, err := s.currentCandidate(lctx, req.Who, f.ProjectID, req.SimilarTo, version)
		if err != nil {
			return CandidatePage{}, err
		}
		if !ok {
			return CandidatePage{}, errcode.New(errcode.NotFound, "")
		}
		// Seed uses only the same public-safe description fields and is bounded.
		source = takeRunes(lexicalCandidateText(seed), 2048)
	}
	ranker, err := newLexicalRanker(req.Mode, source)
	if err != nil {
		return CandidatePage{}, err
	}
	out.Method = ranker.method
	type indexed struct{ asset, version ids.ID }
	indexedAssets := make([]indexed, 0, candidateScanLimit+1)
	rows, err := s.db.QueryContext(lctx, `SELECT asset_id, latest_version_id FROM query_assets WHERE project_id=? ORDER BY asset_id LIMIT ?`, f.ProjectID, candidateScanLimit+1)
	if err != nil {
		return CandidatePage{}, err
	}
	for rows.Next() {
		var row indexed
		if err := rows.Scan(&row.asset, &row.version); err != nil {
			rows.Close()
			return CandidatePage{}, err
		}
		indexedAssets = append(indexedAssets, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return CandidatePage{}, err
	}
	if len(indexedAssets) > candidateScanLimit {
		out.Complete, out.Truncated = false, true
		indexedAssets = indexedAssets[:candidateScanLimit]
	}
	for _, indexed := range indexedAssets {
		if indexed.asset == req.SimilarTo {
			continue
		}
		item, ok, err := s.currentCandidate(lctx, req.Who, f.ProjectID, indexed.asset, indexed.version)
		if err != nil {
			return CandidatePage{}, err
		}
		if !ok || (f.AssetType != "" && f.AssetType != item.AssetType) || !hasExactTags(item.Tags, f.Tags) {
			continue
		}
		score := ranker.score(item)
		if score <= 0 {
			continue
		}
		out.Items = append(out.Items, Candidate{AssetID: item.AssetID, ProjectID: item.ProjectID, VersionID: item.VersionID, AssetType: item.AssetType,
			Title: item.Title, Revision: item.Revision, Score: score})
	}
	slices.SortFunc(out.Items, func(a, b Candidate) int {
		if a.Score != b.Score {
			return b.Score - a.Score
		}
		return strings.Compare(string(a.AssetID), string(b.AssetID))
	})
	if len(out.Items) > req.Limit {
		out.Items = out.Items[:req.Limit]
	}
	return out, nil
}

func (s *Service) currentCandidate(ctx context.Context, who authz.Context, project, asset, version ids.ID) (Item, bool, error) {
	a, ok, err := s.visibleProjection(ctx, who, asset, version)
	if err != nil || !ok {
		return Item{}, false, err
	}
	// If the index has not yet caught up to a newly committed version, don't
	// mix old version rights with a current description/new version reference.
	if a.Asset.ProjectID != project || a.Asset.AssetID != asset || a.Latest.VersionID != version || a.Latest.ProjectID != project {
		return Item{}, false, nil
	}
	return itemOf(a), true, nil
}

type lexicalRanker struct {
	method string
	terms  []string
	grams  map[string]int
}

func newLexicalRanker(mode, text string) (lexicalRanker, error) {
	terms := lexicalWords(text)
	if len(terms) == 0 {
		return lexicalRanker{}, errcode.New(errcode.SchemaInvalid, "query requires letters or digits")
	}
	if mode == "terms" {
		slices.Sort(terms)
		terms = slices.Compact(terms)
		if len(terms) > 32 {
			return lexicalRanker{}, errcode.New(errcode.SchemaInvalid, "at most 32 literal search terms")
		}
		return lexicalRanker{method: TermMethod, terms: terms}, nil
	}
	return lexicalRanker{method: SimilarityMethod, grams: ngrams(terms)}, nil
}
func lexicalWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(norm.NFC.String(text)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r)
	})
}
func takeRunes(text string, n int) string {
	for i := range text {
		if n == 0 {
			return text[:i]
		}
		n--
	}
	return text
}

// Set-based 1–3-character grams keep one- and two-character Chinese words
// usable without language dictionaries or a model. Weight longer overlaps
// more heavily; avoid presenting a single incidental character as similarity
// between two multi-character queries.
func ngrams(words []string) map[string]int {
	out := map[string]int{}
	for _, word := range words {
		r := []rune(word)
		for n := 1; n <= min(3, len(r)); n++ {
			for i := 0; i+n <= len(r); i++ {
				out[string(r[i:i+n])] = n * n
			}
		}
	}
	return out
}
func (r lexicalRanker) score(i Item) int {
	text := searchText(i)
	if r.method == TermMethod {
		primary := searchText(Item{Title: i.Title, Slug: i.Slug, Tags: i.Tags, Subjects: i.Subjects})
		hits := 0
		for _, term := range r.terms {
			if !strings.Contains(text, term) {
				return 0
			}
			if strings.Contains(primary, term) {
				hits++
			}
		}
		return 500 + 500*hits/len(r.terms)
	}
	// Each description has existing size limits; bound the scoring input
	// independently of its number of tags/subjects.
	doc := ngrams(lexicalWords(takeRunes(lexicalCandidateText(i), 8192)))
	qWeight, dWeight, shared := 0, 0, 0
	longQuery, longMatch := false, false
	for gram, w := range r.grams {
		qWeight += w
		longQuery = longQuery || w > 1
		if doc[gram] > 0 {
			shared += w
			longMatch = longMatch || w > 1
		}
	}
	if shared == 0 || (longQuery && !longMatch) {
		return 0
	}
	for _, w := range doc {
		dWeight += w
	}
	return max(1, 2000*shared/(qWeight+dWeight))
}

// Prefer concise title and tags when applying bounded similarity input.
func lexicalCandidateText(i Item) string {
	fields := []string{i.Title, i.Slug}
	fields = append(fields, i.Tags...)
	fields = append(fields, i.Subjects...)
	fields = append(fields, i.Summary)
	return strings.Join(fields, "\n")
}

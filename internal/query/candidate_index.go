package query

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"unicode/utf8"

	"github.com/oujinhaoai/lantai/internal/contract/ids"
)

const (
	// Preserve immediate current-description discovery for projects that fit
	// the old exhaustive scan, even before their metadata events reach query.
	candidateDirectLimit = 512
	// Bound work even for common grams. The truncation flag depends only on
	// project projection size, never on hits in hidden descriptions.
	candidateProjectLimit = 16 * 1024
	// All valid asset IDs sort before this exclusive upper bound.
	candidateUnboundedEnd ids.ID = "~"
)

type candidateIdentity struct{ asset, version ids.ID }

// Short grams are necessary conditions, not rank scores. A literal term needs
// all of its adjacent bigrams (or its single rune); a similarity match needs
// at least one common bigram when the query has any, otherwise a unigram.
func visitShortGrams(word string, visit func(string, int)) {
	previous := -1
	for start, r := range word {
		end := start + utf8.RuneLen(r)
		visit(word[start:end], 1)
		if previous >= 0 {
			visit(word[previous:end], 2)
		}
		previous = start
	}
}

func putCandidateGrams(ctx context.Context, tx *sql.Tx, item Item, literalText string) error {
	grams := map[string]struct{}{}
	add := func(gram string, _ int) { grams[gram] = struct{}{} }
	for _, word := range lexicalParts(literalText) {
		visitShortGrams(word, add)
	}
	// The similarity scorer truncates before normalization. Its last rune
	// may consequently differ from the rune in the full NFC text.
	for _, word := range lexicalWords(boundedSimilarityText(item)) {
		visitShortGrams(word, add)
	}
	raw, err := json.Marshal(slices.Sorted(maps.Keys(grams)))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO query_candidate_grams(project_id,gram,asset_id)
		SELECT ?,value,? FROM json_each(?)`, item.ProjectID, item.AssetID, string(raw))
	return err
}

func (r lexicalRanker) shortlistGrams() ([]string, int) {
	grams := map[string]struct{}{}
	if r.method == TermMethod {
		for _, term := range r.terms {
			want := 2
			if utf8.RuneCountInString(term) == 1 {
				want = 1
			}
			visitShortGrams(term, func(gram string, width int) {
				if width == want {
					grams[gram] = struct{}{}
				}
			})
		}
		return slices.Sorted(maps.Keys(grams)), len(grams)
	}
	for gram, weight := range r.grams {
		if weight == 4 {
			grams[gram] = struct{}{}
		}
	}
	if len(grams) == 0 {
		for gram := range r.grams {
			grams[gram] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(grams)), 1
}

const candidateEndSQL = `SELECT asset_id FROM query_assets WHERE project_id=? ORDER BY asset_id LIMIT 1 OFFSET ?`

// Drive searches from the requested grams, using the project/gram/asset key.
// Do not filter on projected tags, type, rights or relevance scores.
const candidateShortlistSQL = `WITH shortlist AS (
	SELECT p.asset_id FROM json_each(?) AS g CROSS JOIN query_candidate_grams AS p
	WHERE p.project_id=? AND p.gram=g.value AND p.asset_id<? AND p.asset_id<>?
	GROUP BY p.asset_id HAVING count(*)>=?
) SELECT a.asset_id, a.latest_version_id FROM shortlist JOIN query_assets AS a USING(asset_id)`

func (s *Service) candidateIdentities(ctx context.Context, project ids.ID, r lexicalRanker, seed ids.ID) ([]candidateIdentity, bool, error) {
	var end ids.ID
	err := s.db.QueryRowContext(ctx, candidateEndSQL, project, candidateDirectLimit).Scan(&end)
	if errors.Is(err, sql.ErrNoRows) {
		assets, err := s.readCandidateIdentities(ctx, `SELECT asset_id, latest_version_id FROM query_assets WHERE project_id=? AND asset_id<>?`, project, seed)
		return assets, false, err
	}
	if err != nil {
		return nil, false, err
	}
	err = s.db.QueryRowContext(ctx, candidateEndSQL, project, candidateProjectLimit).Scan(&end)
	truncated := err == nil
	if errors.Is(err, sql.ErrNoRows) {
		end = candidateUnboundedEnd
	} else if err != nil {
		return nil, false, err
	}

	grams, need := r.shortlistGrams()
	raw, err := json.Marshal(grams)
	if err != nil {
		return nil, false, err
	}
	assets, err := s.readCandidateIdentities(ctx, candidateShortlistSQL, string(raw), project, end, seed, need)
	return assets, truncated, err
}

func (s *Service) readCandidateIdentities(ctx context.Context, stmt string, args ...any) ([]candidateIdentity, error) {
	rows, err := s.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var assets []candidateIdentity
	for rows.Next() {
		var row candidateIdentity
		if err := rows.Scan(&row.asset, &row.version); err != nil {
			return nil, err
		}
		assets = append(assets, row)
	}
	return assets, rows.Err()
}

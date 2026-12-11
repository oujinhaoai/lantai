package query

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/unicode/norm"

	"github.com/oujinhaoai/lantai/internal/catalog"
	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/contract/authz"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/contract/ownership"
	"github.com/oujinhaoai/lantai/internal/platform/sqlite"
	"github.com/oujinhaoai/lantai/internal/platform/sqlite/migrations"
)

// The corpus is generated independently of the projection. Assign titles to
// sorted identities so the position of the only complete match is guaranteed.
func candidateCorpus(f *fixture, size int) []ids.ID {
	for i := range size {
		a := f.add(f.project, fmt.Sprintf("素材库存 %05d", i))
		a.Description.Slug = fmt.Sprintf("fixture/%05d", i)
		f.source.assets[a.Asset.AssetID] = a
	}
	return slices.Sorted(maps.Keys(f.source.assets))
}

func renameCandidate(f *fixture, asset ids.ID, title, summary string, tags ...string) catalog.AssetInfo {
	a := f.source.assets[asset]
	a.Description.Title, a.Description.Summary, a.Description.Tags = title, summary, tags
	a.Description.Revision++
	f.source.assets[asset] = a
	return a
}

func newCandidateVersion(f *fixture, a catalog.AssetInfo) catalog.AssetInfo {
	v := f.source.versions[a.Latest.VersionID]
	v.Version.VersionID = ids.New()
	v.Manifest.VersionID = v.Version.VersionID
	v.Version.VersionNumber++
	f.source.versions[v.Version.VersionID] = v
	a.Latest = v.Version
	f.source.assets[a.Asset.AssetID] = a
	return a
}

func candidateQuery(t *testing.T, f *fixture, req CandidateRequest) CandidatePage {
	t.Helper()
	got, err := f.s.Candidates(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

type candidateObservedCatalog struct {
	Catalog
	reads int
}

func (c *candidateObservedCatalog) ReadProjection(ctx context.Context, asset ids.ID) (catalog.AssetInfo, error) {
	c.reads++
	return c.Catalog.ReadProjection(ctx, asset)
}

func TestCandidateIndexedCorpusAgainstOracle(t *testing.T) {
	for _, size := range []int{1000, 10000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			f := setup(t)
			pool := candidateCorpus(f, size)
			last := pool[len(pool)-1]
			precise := renameCandidate(f, last, "兰台镜头版", "合成剧本", "Café", "已核")
			precise = newCandidateVersion(f, precise)
			same1 := renameCandidate(f, pool[len(pool)-2], "剧本定稿", "", "Café", "已核")
			same2 := renameCandidate(f, pool[len(pool)-3], "剧本定稿", "", "Café", "已核")
			renameCandidate(f, pool[17], "兰台镜头", "剧，本", "Café", "已核")
			renameCandidate(f, pool[19], "兰台镜，头", "剧本", "Café", "已核")
			renameCandidate(f, pool[21], "兰台镜头，头版", "剧本", "Café", "已核")
			renameCandidate(f, pool[23], "兰签", "", "Café")
			// Identical words in a different project must not enter the shortlist.
			f.add(ids.New(), precise.Description.Title)

			start := time.Now()
			f.build()
			rebuild := time.Since(start)
			var documents, covered, postings int
			for _, stat := range []struct {
				sql string
				dst *int
			}{
				{`SELECT count(*) FROM query_assets WHERE project_id=?`, &documents},
				{`SELECT count(DISTINCT asset_id) FROM query_candidate_grams WHERE project_id=?`, &covered},
				{`SELECT count(*) FROM query_candidate_grams WHERE project_id=?`, &postings},
			} {
				if err := f.db.QueryRowContext(t.Context(), stat.sql, f.project).Scan(stat.dst); err != nil {
					t.Fatal(err)
				}
			}
			if documents != size || covered != size {
				t.Fatalf("project posting coverage: %d/%d for declared %d", covered, documents, size)
			}
			var busy, pending, checkpointed int
			if err := f.db.QueryRowContext(t.Context(), `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &pending, &checkpointed); err != nil || busy != 0 || pending != 0 {
				t.Fatal("checkpoint did not truncate", busy, pending, checkpointed, err)
			}
			info, err := os.Stat(f.path)
			if err != nil {
				t.Fatal(err)
			}
			var gramBytes int64
			if err := f.db.QueryRowContext(t.Context(), `SELECT sum(pgsize) FROM dbstat WHERE name IN ('query_candidate_grams', 'query_candidate_grams_asset')`).Scan(&gramBytes); err != nil {
				t.Logf("posting-only dbstat measurement unavailable: %v", err)
			}
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			f.open() // Cold SQLite connection/page cache; not a cold OS file cache.
			observed := &candidateObservedCatalog{Catalog: f.s.catalog}
			f.s.catalog = observed
			check := func(req CandidateRequest) CandidatePage {
				t.Helper()
				want := exhaustiveCandidateOracle(f, req)
				got := candidateQuery(t, f, req)
				if !got.Complete || got.Truncated || !slices.Equal(got.Items, want) {
					t.Fatalf("%s %q: indexed=%+v, exhaustive=%+v", req.Mode, req.Filter.Text, got, want)
				}
				return got
			}
			req := CandidateRequest{Who: f.who, Mode: "terms", Limit: 20, Filter: Filter{ProjectID: f.project,
				Text: "兰，镜头版；剧本", Tags: []string{"Cafe\u0301", "已核"}, AssetType: manifest.TypeImage}}
			// Time only Candidates, not the oracle or fixture construction.
			start = time.Now()
			got := candidateQuery(t, f, req)
			cold := time.Since(start)
			reads := observed.reads
			if want := exhaustiveCandidateOracle(f, req); len(want) != 1 || want[0].AssetID != last ||
				slices.Contains(pool[:512], last) || !slices.Equal(got.Items, want) ||
				!got.Complete || got.Truncated || got.Items[0].VersionID != precise.Latest.VersionID || reads != 2 {
				t.Fatalf("unique late hit or narrow shortlist failed: got=%+v want=%+v authority_reads=%d", got, want, reads)
			}
			warm := make([]time.Duration, 20)
			for i := range warm {
				start = time.Now()
				next := candidateQuery(t, f, req)
				warm[i] = time.Since(start)
				if !slices.Equal(next.Items, got.Items) || next.State != got.State || !next.Complete || next.Truncated {
					t.Fatal("unstable warm results or coverage", next)
				}
			}
			slices.Sort(warm)
			t.Logf("assets=%d versions=%d late_hit_rank=%d (project), posting_coverage=%d/%d postings=%d index_db_bytes=%d posting_dbstat_bytes=%d rebuild=%v sparse_authority_reads=%d cold_reopen=%v warm_n=20 warm_p50=%v warm_p95=%v",
				size, size+1, size, covered, documents, postings, info.Size(), gramBytes, rebuild, reads, cold, warm[9], warm[18])

			req.Filter.Text = "兰，镜头；剧本"
			check(req)
			req.Filter.Text = "剧本定稿"
			if p := check(req); len(p.Items) != 2 || p.Items[0].AssetID != same2.Asset.AssetID || p.Items[1].AssetID != same1.Asset.AssetID ||
				p.Items[0].VersionID == p.Items[1].VersionID || p.Items[0].Score != p.Items[1].Score {
				t.Fatal("same-name identities, versions or tie order lost", p)
			}
			req.Filter.Tags = []string{"café"}
			if p := check(req); len(p.Items) != 0 {
				t.Fatal("exact tags must not fold case", p)
			}
			req.Filter.Tags = nil
			req.Filter.AssetType = manifest.TypeDoc
			check(req)
			req.Filter.AssetType = ""
			for _, mode := range []string{"terms", "similar"} {
				req.Mode = mode
				for _, text := range []string{"兰", "镜头", "剧本", "兰台镜头", "CAFE\u0301", "不相关"} {
					req.Filter.Text = text
					check(req)
				}
			}
			req.Filter.Text, req.SimilarTo = "", last
			check(req)
			req.Mode, req.SimilarTo, req.Filter.Text = "terms", "", "素材"
			observed.reads = 0
			start = time.Now()
			broad := candidateQuery(t, f, req)
			elapsed := time.Since(start)
			if !broad.Complete || broad.Truncated || !slices.Equal(broad.Items, exhaustiveCandidateOracle(f, req)) {
				t.Fatal("common term did not produce the full projected top-K", broad)
			}
			t.Logf("broad_authority_reads=%d broad_warm_single=%v", observed.reads, elapsed)
			assertCandidateIndexPlan(t, f)
		})
	}
}

func assertCandidateIndexPlan(t *testing.T, f *fixture) {
	t.Helper()
	rows, err := f.db.QueryContext(t.Context(), `EXPLAIN QUERY PLAN `+candidateShortlistSQL, `["兰","镜头"]`, f.project, candidateUnboundedEnd, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan, func(detail string) bool {
		return strings.Contains(detail, "SEARCH p USING PRIMARY KEY") && strings.Contains(detail, "project_id=? AND gram=? AND asset_id<?")
	}) {
		t.Fatal("shortlist plan does not seek posting ranges", plan)
	}
	t.Logf("shortlist_plan=%s", strings.Join(plan, "; "))
}

// Independent exhaustive reference: inspect each synthetic current authority
// row, not query_assets, postings, candidate rankers, or private query helpers.
var oracleWord = regexp.MustCompile(`[\p{L}\p{Nd}\p{M}]+`)

func exhaustiveCandidateOracle(f *fixture, req CandidateRequest) []Candidate {
	text := req.Filter.Text
	if req.SimilarTo != "" {
		text = oracleText(f.source.assets[req.SimilarTo].Description, 2048)
	}
	terms := oracleWord.FindAllString(strings.ToLower(norm.NFC.String(text)), -1)
	slices.Sort(terms)
	terms = slices.Compact(terms)
	out := []Candidate{}
	for id, a := range f.source.assets {
		d := a.Description
		if id == req.SimilarTo || a.Asset.ProjectID != req.Filter.ProjectID || (req.Filter.AssetType != "" && d.AssetType != req.Filter.AssetType) {
			continue
		}
		if slices.ContainsFunc(req.Filter.Tags, func(tag string) bool {
			return !slices.Contains(d.Tags, norm.NFC.String(strings.TrimSpace(tag)))
		}) {
			continue
		}
		var score int
		if req.Mode == "terms" {
			score = oracleTerms(d, terms)
		} else {
			score = oracleSimilarity(text, oracleText(d, 8192))
		}
		if score > 0 {
			out = append(out, Candidate{AssetID: id, VersionID: a.Latest.VersionID, ProjectID: a.Asset.ProjectID,
				Title: d.Title, AssetType: d.AssetType, Revision: d.Revision, Score: score})
		}
	}
	slices.SortFunc(out, func(a, b Candidate) int {
		if a.Score == b.Score {
			return strings.Compare(string(a.AssetID), string(b.AssetID))
		}
		return b.Score - a.Score
	})
	return out[:min(req.Limit, len(out))]
}

func oracleTerms(d catalog.AssetDescription, terms []string) int {
	fields := append([]string{d.Title, d.Slug}, d.Tags...)
	fields = append(fields, d.Subjects...)
	count := 0
	for _, term := range terms {
		if slices.ContainsFunc(fields, func(s string) bool { return strings.Contains(strings.ToLower(norm.NFC.String(s)), term) }) {
			count++
		} else if !strings.Contains(strings.ToLower(norm.NFC.String(d.Summary)), term) {
			return 0
		}
	}
	return 500 + 500*count/len(terms)
}

func oracleText(d catalog.AssetDescription, maxRunes int) string {
	fields := append([]string{d.Title, d.Slug}, d.Tags...)
	fields = append(fields, d.Subjects...)
	fields = append(fields, d.Summary)
	runes := []rune(strings.Join(fields, "\n"))
	return string(runes[:min(maxRunes, len(runes))])
}

func oracleSimilarity(left, right string) int {
	gramsOfWidth := func(s string, n int) map[string]bool {
		set := map[string]bool{}
		for _, part := range oracleWord.FindAllString(strings.ToLower(norm.NFC.String(s)), -1) {
			runes := []rune(part)
			for end := n; end <= len(runes); end++ {
				set[string(runes[end-n:end])] = true
			}
		}
		return set
	}
	total, shared := 0, 0
	for width, weight := range []int{1, 4, 9} {
		l, r := gramsOfWidth(left, width+1), gramsOfWidth(right, width+1)
		intersection := 0
		for g := range l {
			if r[g] {
				intersection++
			}
		}
		if width == 1 && len(l) > 0 && intersection == 0 {
			return 0
		}
		shared += weight * intersection
		total += weight * (len(l) + len(r))
	}
	if shared == 0 {
		return 0
	}
	return max(1, 2000*shared/total)
}

func TestCandidateIndexedConvergenceAndRollback(t *testing.T) {
	f := setup(t)
	pool := candidateCorpus(f, 1000)
	a := renameCandidate(f, pool[len(pool)-1], "兰台镜头", "", "旧标签")
	prev := f.build()
	req := CandidateRequest{Who: f.who, Mode: "terms", Filter: Filter{ProjectID: f.project, Text: "镜头"}}
	old := candidateQuery(t, f, req)
	if len(old.Items) != 1 {
		t.Fatal(old)
	}
	a = renameCandidate(f, a.Asset.AssetID, "现行剧本", "", "新标签")
	if p := candidateQuery(t, f, req); len(p.Items) != 0 || p.State != prev || !p.Complete {
		t.Fatal("indexed old metadata must not pass current authority", p)
	}
	req.Filter.Text = "剧本"
	req.Filter.Tags = []string{"新标签"}
	if p := candidateQuery(t, f, req); len(p.Items) != 0 || p.State != prev || !p.Complete || p.Truncated {
		t.Fatal("projection coverage must not imply current metadata freshness", p)
	}
	f.log.add("ledger.metadata_committed", a.Asset.AssetID, a.Description.Revision)
	if _, err := f.db.Exec(`CREATE TRIGGER fail_gram BEFORE INSERT ON query_candidate_grams BEGIN SELECT RAISE(ABORT, 'injected posting failure'); END`); err != nil {
		t.Fatal(err)
	}
	if st, err := f.s.CatchUp(t.Context()); err == nil || st != prev {
		t.Fatalf("failed posting write advanced projection: %+v %v", st, err)
	}
	if _, err := f.s.Rebuild(t.Context()); err == nil {
		t.Fatal("injected posting failure should roll back rebuild too")
	}
	var oldPosting int
	if err := f.db.QueryRow(`SELECT count(*) FROM query_candidate_grams WHERE asset_id=? AND gram='镜头'`, a.Asset.AssetID).Scan(&oldPosting); err != nil || oldPosting != 1 {
		t.Fatal("old generation lost its posting on rollback", oldPosting, err)
	}
	if _, err := f.db.Exec(`DROP TRIGGER fail_gram`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.CatchUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	p := candidateQuery(t, f, req)
	if len(p.Items) != 1 || p.Items[0].Revision != a.Description.Revision || p.State.HighWater != 1 {
		t.Fatal("metadata missing after catch-up", p)
	}
	if err := f.db.QueryRow(`SELECT count(*) FROM query_candidate_grams WHERE asset_id=? AND gram='镜头'`, a.Asset.AssetID).Scan(&oldPosting); err != nil || oldPosting != 0 {
		t.Fatal("refresh kept stale postings", oldPosting, err)
	}
	a = newCandidateVersion(f, a)
	if p = candidateQuery(t, f, req); len(p.Items) != 0 || p.State.HighWater != 1 {
		t.Fatal("stale indexed version mixed with current metadata", p)
	}
	f.log.add("version.committed", a.Asset.AssetID, 2)
	if _, err := f.s.CatchUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	p = candidateQuery(t, f, req)
	if len(p.Items) != 1 || p.Items[0].VersionID != a.Latest.VersionID || p.State.HighWater != 2 {
		t.Fatal("version missing after catch-up", p)
	}
	f.rights.Restrict(a.Latest.VersionID, authz.PurposeArchiveReview)
	if hidden := candidateQuery(t, f, req); len(hidden.Items) != 0 || !hidden.Complete || hidden.Truncated {
		t.Fatal("restriction changed completeness or leaked indexed result", hidden)
	}
	f.rights.Clear(a.Latest.VersionID)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	f.open()
	_, err := f.s.Candidates(t.Context(), req)
	code(t, err, errcode.CursorExpired)
	f.build()
	if rebuilt := candidateQuery(t, f, req); !slices.Equal(rebuilt.Items, p.Items) || rebuilt.State.HighWater != p.State.HighWater {
		t.Fatal("deleting and rebuilding index changed authoritative result", rebuilt)
	}
}

func TestCandidateIndexedScopeBudget(t *testing.T) {
	f := setup(t)
	pool := candidateCorpus(f, candidateProjectLimit+1)
	within := renameCandidate(f, pool[candidateProjectLimit-1], "镜头", "")
	outside := renameCandidate(f, pool[candidateProjectLimit], "兰台镜头", "")
	f.build()
	req := CandidateRequest{Who: f.who, Mode: "terms", Filter: Filter{ProjectID: f.project, Text: "镜头"}, Limit: 20}
	p := candidateQuery(t, f, req)
	if p.Complete || !p.Truncated || len(p.Items) != 1 || p.Items[0].AssetID != within.Asset.AssetID || len(exhaustiveCandidateOracle(f, req)) != 2 {
		t.Fatal("bad bounded coverage, or no out-of-scope control", p)
	}
	f.rights.Restrict(outside.Latest.VersionID, authz.PurposeArchiveReview)
	req.Filter.Text = "兰"
	if p = candidateQuery(t, f, req); p.Complete || !p.Truncated || len(p.Items) != 0 {
		t.Fatal("no-match response leaked scope or hidden hit", p)
	}
	delete(f.source.assets, outside.Asset.AssetID)
	delete(f.source.versions, outside.Latest.VersionID)
	f.log.add("trash.purged", outside.Asset.AssetID, outside.Description.Revision+1)
	if _, err := f.s.CatchUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	req.Filter.Text = "镜头"
	if p = candidateQuery(t, f, req); !p.Complete || p.Truncated || len(p.Items) != 1 {
		t.Fatal("exactly the budget is complete after indexed removal", p)
	}
}

func TestCandidateIndexMigrationRequiresRebuild(t *testing.T) {
	f := setup(t)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(f.path); err != nil {
		t.Fatal(err)
	}
	var err error
	f.db, err = sqlite.Open(t.Context(), f.path, sqlite.Options{})
	if err != nil {
		t.Fatal(err)
	}
	exec := func(stmt string, args ...any) {
		t.Helper()
		if _, err := f.db.ExecContext(t.Context(), stmt, args...); err != nil {
			t.Fatal(err)
		}
	}
	ms := migrations.For(ownership.Index)
	for _, m := range ms[:2] {
		exec(m.SQL)
	}
	a := f.add(f.project, "镜头")
	document, err := json.Marshal(itemOf(a))
	if err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO query_assets(asset_id,project_id,latest_version_id,document_json,search_text) VALUES(?,?,?,?,?)`,
		a.Asset.AssetID, f.project, a.Latest.VersionID, document, "镜头")
	exec(`UPDATE query_state SET generation=7,high_water=1,rebuild_start=1`)
	f.log.add("version.committed", a.Asset.AssetID, 1)
	for _, m := range ms[2:] {
		exec(m.SQL)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	f.open()
	if p := f.search(Filter{ProjectID: f.project, Text: "镜头"}); len(p.Items) != 1 || p.State.Generation != 7 {
		t.Fatal("migration discarded the existing directory projection", p)
	}
	req := CandidateRequest{Who: f.who, Mode: "terms", Filter: Filter{ProjectID: f.project, Text: "镜头"}}
	_, err = f.s.Candidates(t.Context(), req)
	code(t, err, errcode.CursorExpired)
	st, err := f.s.CatchUp(t.Context())
	code(t, err, errcode.CursorExpired)
	if st.Generation != 7 || st.HighWater != 1 {
		t.Fatal("migration altered the committed projection state", st)
	}
	f.build()
	if p := candidateQuery(t, f, req); len(p.Items) != 1 || p.State.Generation != 8 || p.State.HighWater != 1 || !p.Complete {
		t.Fatal("rebuild did not publish the new generation", p)
	}
}

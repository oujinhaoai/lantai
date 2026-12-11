package query

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/oujinhaoai/lantai/internal/catalog/manifest"
	"github.com/oujinhaoai/lantai/internal/commands"
	"github.com/oujinhaoai/lantai/internal/contract/commit"
	"github.com/oujinhaoai/lantai/internal/contract/errcode"
	"github.com/oujinhaoai/lantai/internal/contract/event"
	"github.com/oujinhaoai/lantai/internal/contract/ids"
	"github.com/oujinhaoai/lantai/internal/events"
)

type relation struct {
	SourceAsset   ids.ID
	SourceVersion ids.ID
	Use           manifest.Use
}
type projection struct {
	Item      Item
	Relations []relation
}
type revisionKey struct {
	Stream string
	ID     ids.ID
}

func searchText(i Item) string {
	fields := []string{i.Slug, i.Title, i.Summary}
	fields = append(fields, i.Tags...)
	fields = append(fields, i.Subjects...)
	return strings.ToLower(norm.NFC.String(strings.Join(fields, "\n")))
}

// scan 从权威版本登记枚举，不扫描未 committed 的磁盘目录。每个文件由 catalog
// 校验摘要；任何文件缺失/损坏都终止构建，不能发布一份悄悄少了对象的“成功”索引。
func (s *Service) scan(ctx context.Context) (map[ids.ID]projection, error) {
	out := map[ids.ID]projection{}
	var after ids.ID
	for {
		versions, err := s.reader.Versions(ctx, after, 256)
		if err != nil {
			return nil, err
		}
		if len(versions) == 0 {
			break
		}
		for _, v := range versions {
			if v.VersionID <= after {
				return nil, errors.New("query: authoritative version enumeration did not advance")
			}
			after = v.VersionID
			if roots, ok := s.reader.(commit.ReferenceRoots); ok {
				live, err := roots.RetainsReferences(ctx, v.AssetID, v.VersionID)
				if err != nil {
					return nil, err
				}
				if !live {
					continue
				}
			}
			p, ok := out[v.AssetID]
			if !ok {
				a, err := s.catalog.ReadProjection(ctx, v.AssetID)
				if err != nil {
					return nil, err
				}
				a.Latest = v
				p.Item = itemOf(a)
			}
			if v.VersionNumber > p.Item.VersionNumber {
				p.Item.VersionID = v.VersionID
				p.Item.VersionNumber = v.VersionNumber
			}
			doc, err := s.catalog.ReadProjectionVersion(ctx, v.AssetID, v.VersionID)
			if err != nil {
				return nil, err
			}
			uses, err := s.effectiveUses(ctx, v.AssetID, v.VersionID, doc.Manifest.Content.Uses)
			if err != nil {
				return nil, err
			}
			for _, use := range uses {
				p.Relations = append(p.Relations, relation{v.AssetID, v.VersionID, use})
			}
			out[v.AssetID] = p
		}
	}
	return out, nil
}

// refresh 重读整个资产；事件 payload 只是定位提示，绝不作为可见事实。只按
// 资产读取权威版本登记（不建立第二份清单），代价与该资产的版本数相关，与
// 全库规模无关。
func (s *Service) refresh(ctx context.Context, asset ids.ID) (projection, error) {
	p := projection{}
	var after int64
	for {
		versions, err := s.reader.AssetVersions(ctx, asset, after, 256)
		if err != nil {
			return projection{}, err
		}
		if len(versions) == 0 {
			break
		}
		for _, v := range versions {
			if v.VersionNumber <= after || v.AssetID != asset {
				return projection{}, errors.New("query: authoritative asset version enumeration did not advance")
			}
			after = v.VersionNumber
			if roots, ok := s.reader.(commit.ReferenceRoots); ok {
				live, err := roots.RetainsReferences(ctx, v.AssetID, v.VersionID)
				if err != nil {
					return projection{}, err
				}
				if !live {
					continue
				}
			}
			if p.Item.AssetID == "" {
				a, err := s.catalog.ReadProjection(ctx, asset)
				if err != nil {
					return projection{}, err
				}
				a.Latest = v
				p.Item = itemOf(a)
			}
			if v.VersionNumber > p.Item.VersionNumber {
				p.Item.VersionID = v.VersionID
				p.Item.VersionNumber = v.VersionNumber
			}
			doc, err := s.catalog.ReadProjectionVersion(ctx, v.AssetID, v.VersionID)
			if err != nil {
				return projection{}, err
			}
			uses, err := s.effectiveUses(ctx, v.AssetID, v.VersionID, doc.Manifest.Content.Uses)
			if err != nil {
				return projection{}, err
			}
			for _, use := range uses {
				p.Relations = append(p.Relations, relation{v.AssetID, v.VersionID, use})
			}
		}
	}
	if p.Item.AssetID == "" {
		return p, errcode.New(errcode.NotFound, "")
	}
	return p, nil
}

// affected 返回需要对账的资产；不同事件族的修订分别记录，因为项目登记与
// 说明修订并非同一修订序列，不能仅凭 aggregate_id/global_seq 推断业务顺序。
func affected(e event.Envelope) (ids.ID, error) {
	var p struct {
		AssetID    ids.ID `json:"asset_id"`
		TargetID   ids.ID `json:"target_id"`
		TargetKind string `json:"target_kind"`
	}
	relevant := e.AggregateType == "asset" || strings.HasPrefix(e.EventType, "trash.") && (e.EventType == "trash.created" || e.EventType == "trash.restored" || e.EventType == "trash.purged") || e.EventType == "version.committed" || e.EventType == "rights.asserted" || (e.EventType == "ledger.metadata_committed" && e.AggregateType == "asset")
	if !relevant {
		return "", nil
	}
	if e.SchemaVersion != 1 {
		return "", errcode.New(errcode.SchemaInvalid, "unsupported projection event schema")
	}
	if err := json.Unmarshal(e.Payload, &p); err != nil {
		return "", errcode.Wrap(errcode.SchemaInvalid, "invalid projection event payload", err)
	}
	if e.AggregateType == "asset" {
		return e.AggregateID, nil
	}
	if !p.AssetID.Valid() {
		return "", errcode.New(errcode.SchemaInvalid, "projection event is missing asset_id")
	}
	return p.AssetID, nil
}

func streamKey(e event.Envelope) revisionKey {
	return revisionKey{e.EventType + ":" + e.AggregateType, e.AggregateID}
}

// readThrough 固定终点，避免持续有新事件时构建无法结束。事件缺失窗口必须
// 由 events 返回 CURSOR_EXPIRED；不能跳过丢失历史后声称快照已覆盖该水位。
func (s *Service) readThrough(ctx context.Context, after, through int64, apply func(events.Entry) error) error {
	for after < through {
		p, err := s.events.Read(ctx, after, 256)
		if err != nil {
			return err
		}
		if p.HighWater <= after {
			return errors.New("query: event scan did not advance")
		}
		for _, e := range p.Entries {
			if e.GlobalSeq > through {
				break
			}
			if err := apply(e); err != nil {
				return err
			}
		}
		after = p.HighWater
	}
	return nil
}

// Rebuild 先固定事件起点 S，再扫权威文件/台账，重放 (S,E] 后在 index 的一次
// 事务里替换全部投影与消费水位。读者要么看到上一代，要么看到完整新代。
// 文件扫描期间的新提交（含排在已扫 ID 前的预留版本）由重放补入。
func (s *Service) Rebuild(ctx context.Context) (State, error) {
	s.build.Lock()
	defer s.build.Unlock()
	if err := s.registerRetention(ctx); err != nil {
		return State{}, err
	}
	lctx, h, err := s.gate.Acquire(ctx, commands.Request{})
	if err != nil {
		return State{}, err
	}
	defer h.Release()
	start, err := s.events.HighWater(lctx)
	if err != nil {
		return State{}, err
	}
	all, err := s.scan(lctx)
	if err != nil {
		return State{}, err
	}
	end, err := s.events.HighWater(lctx)
	if err != nil {
		return State{}, err
	}
	revisions := map[revisionKey]int64{}
	var seen []events.Entry
	err = s.readThrough(lctx, start, end, func(e events.Entry) error {
		asset, err := affected(e.Envelope)
		if err != nil {
			return err
		}
		k := streamKey(e.Envelope)
		if revisions[k] < e.Envelope.AggregateRevision {
			if asset != "" {
				p, err := s.refresh(lctx, asset)
				if errcode.CodeOf(err) == errcode.NotFound {
					delete(all, asset)
				} else if err != nil {
					return err
				} else {
					all[asset] = p
				}
			}
			revisions[k] = e.Envelope.AggregateRevision
		}
		seen = append(seen, e)
		return nil
	})
	if err != nil {
		return State{}, err
	}
	// 扫描与重放期间读者继续看上一代；只有整代替换事务持有读者锁。
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(lctx, nil)
	if err != nil {
		return State{}, err
	}
	defer tx.Rollback()
	old, err := readState(lctx, tx)
	if err != nil {
		return State{}, err
	}
	for _, table := range []string{"query_candidate_grams", "query_assets", "query_relations", "query_revisions", "query_processed_events"} {
		if _, err = tx.ExecContext(lctx, `DELETE FROM `+table); err != nil {
			return State{}, err
		}
	}
	for _, p := range all {
		if err = putProjection(lctx, tx, p); err != nil {
			return State{}, err
		}
	}
	for k, r := range revisions {
		if err = putRevision(lctx, tx, k, r); err != nil {
			return State{}, err
		}
	}
	for _, e := range seen {
		if err = putSeen(lctx, tx, e); err != nil {
			return State{}, err
		}
	}
	st := State{Generation: old.Generation + 1, HighWater: end, RebuildStart: start}
	if _, err = tx.ExecContext(lctx, `UPDATE query_state SET generation=?,high_water=?,rebuild_start=?,candidate_grams_ready=1 WHERE singleton=1`, st.Generation, st.HighWater, st.RebuildStart); err != nil {
		return State{}, err
	}
	if err = tx.Commit(); err != nil {
		return State{}, err
	}
	h.Release()
	return st, s.acknowledgeRetention(ctx, st)
}

// CatchUp 消费至调用时的事件高水位。每页事件（最多 256 条）先在读者锁外读取
// 权威事实并计算投影，同一页内同一资产只刷新一次；随后在 index 的一个事务里
// 提交投影、按事件 ID 去重、对象修订与消费水位。页与页之间释放读者锁，追赶
// 期间的搜索总看到某个已提交页边界上的完整状态，不会被整段追赶阻塞。重试
// 可以重复读权威事实，但不会跳过未写入状态。
func (s *Service) CatchUp(ctx context.Context) (State, error) {
	s.build.Lock()
	defer s.build.Unlock()
	if err := s.registerRetention(ctx); err != nil {
		return State{}, err
	}
	// 维护期间拒绝增量写入，即使没有待消费事件；每页提交前再各自取得写入口。
	lctx, h, err := s.gate.Acquire(ctx, commands.Request{})
	if err != nil {
		return State{}, err
	}
	st, gramsReady, err := readIndexState(lctx, s.db)
	if err == nil && (st.Generation == 0 || !gramsReady) {
		err = expired("index requires a full rebuild")
	}
	var end int64
	if err == nil {
		end, err = s.events.HighWater(lctx)
	}
	h.Release()
	if err != nil {
		return st, err
	}
	for st.HighWater < end {
		next, err := s.catchUpPage(ctx, st, end)
		if err != nil {
			return st, err
		}
		st = next
	}
	return st, s.acknowledgeRetention(ctx, st)
}

type catchUpStep struct {
	entry events.Entry
	key   revisionKey
	bump  bool
}

// catchUpPage 处理 st.HighWater 之后的一页事件。只有持有 s.build 的写者修改
// index，所以去重与修订可以在事务外读取；写入只在 s.mu 内的一个事务中完成。
func (s *Service) catchUpPage(ctx context.Context, st State, end int64) (State, error) {
	lctx, h, err := s.gate.Acquire(ctx, commands.Request{})
	if err != nil {
		return st, err
	}
	defer h.Release()
	page, err := s.events.Read(lctx, st.HighWater, 256)
	if err != nil {
		return st, err
	}
	if page.HighWater <= st.HighWater {
		return st, errors.New("query: event scan did not advance")
	}
	revisions := map[revisionKey]int64{}
	seen := map[ids.ID]bool{}
	refresh := map[ids.ID]bool{}
	var steps []catchUpStep
	for _, e := range page.Entries {
		if e.GlobalSeq > end {
			break
		}
		if seen[e.Envelope.EventID] {
			continue
		}
		var done int
		if err := s.db.QueryRowContext(lctx, `SELECT count(*) FROM query_processed_events WHERE event_id=?`, e.Envelope.EventID).Scan(&done); err != nil {
			return st, err
		}
		if done != 0 {
			continue
		}
		asset, err := affected(e.Envelope)
		if err != nil {
			return st, err
		}
		k := streamKey(e.Envelope)
		rev, ok := revisions[k]
		if !ok {
			err = s.db.QueryRowContext(lctx, `SELECT revision FROM query_revisions WHERE aggregate_type=? AND aggregate_id=?`, k.Stream, k.ID).Scan(&rev)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return st, err
			}
		}
		step := catchUpStep{entry: e, key: k}
		if rev < e.Envelope.AggregateRevision {
			step.bump = true
			rev = e.Envelope.AggregateRevision
			if asset != "" {
				refresh[asset] = true
			}
		}
		revisions[k] = rev
		seen[e.Envelope.EventID] = true
		steps = append(steps, step)
	}
	updated := make([]projection, 0, len(refresh))
	var removed []ids.ID
	for asset := range refresh {
		p, err := s.refresh(lctx, asset)
		switch {
		case errcode.CodeOf(err) == errcode.NotFound:
			removed = append(removed, asset)
		case err != nil:
			return st, err
		default:
			updated = append(updated, p)
		}
	}
	next := min(page.HighWater, end)
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(lctx, nil)
	if err != nil {
		return st, err
	}
	defer tx.Rollback()
	for _, asset := range removed {
		if err = deleteProjection(lctx, tx, asset); err != nil {
			return st, err
		}
	}
	for _, p := range updated {
		if err = putProjection(lctx, tx, p); err != nil {
			return st, err
		}
	}
	for _, step := range steps {
		if step.bump {
			if err = putRevision(lctx, tx, step.key, step.entry.Envelope.AggregateRevision); err != nil {
				return st, err
			}
		}
		if err = putSeen(lctx, tx, step.entry); err != nil {
			return st, err
		}
	}
	if _, err = tx.ExecContext(lctx, `UPDATE query_state SET high_water=? WHERE singleton=1`, next); err != nil {
		return st, err
	}
	if err = tx.Commit(); err != nil {
		return st, err
	}
	st.HighWater = next
	return st, nil
}

func putRevision(ctx context.Context, tx *sql.Tx, k revisionKey, r int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO query_revisions(aggregate_type,aggregate_id,revision) VALUES(?,?,?) ON CONFLICT(aggregate_type,aggregate_id) DO UPDATE SET revision=max(revision,excluded.revision)`, k.Stream, k.ID, r)
	return err
}
func putSeen(ctx context.Context, tx *sql.Tx, e events.Entry) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO query_processed_events(event_id,global_seq) VALUES(?,?) ON CONFLICT(event_id) DO NOTHING`, e.Envelope.EventID, e.GlobalSeq)
	return err
}
func deleteProjection(ctx context.Context, tx *sql.Tx, asset ids.ID) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM query_candidate_grams WHERE asset_id=?`, asset); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM query_relations WHERE source_asset_id=?`, asset); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM query_assets WHERE asset_id=?`, asset)
	return err
}
func putProjection(ctx context.Context, tx *sql.Tx, p projection) error {
	raw, err := json.Marshal(p.Item)
	if err != nil {
		return err
	}
	if err = deleteProjection(ctx, tx, p.Item.AssetID); err != nil {
		return err
	}
	text := searchText(p.Item)
	if _, err = tx.ExecContext(ctx, `INSERT INTO query_assets(asset_id,project_id,latest_version_id,document_json,search_text) VALUES(?,?,?,?,?)`, p.Item.AssetID, p.Item.ProjectID, p.Item.VersionID, raw, text); err != nil {
		return err
	}
	if err = putCandidateGrams(ctx, tx, p.Item, text); err != nil {
		return err
	}
	for _, r := range p.Relations {
		if _, err = tx.ExecContext(ctx, `INSERT INTO query_relations(source_asset_id,source_version_id,target_instance_id,target_asset_id,target_version_id,relation) VALUES(?,?,?,?,?,?)`, r.SourceAsset, r.SourceVersion, r.Use.InstanceID, r.Use.AssetID, r.Use.VersionID, r.Use.Relation); err != nil {
			return err
		}
	}
	return nil
}

// The real provenance adapter provides the corrected graph. The manifest
// fallback supports immutable-only readers without inventing another authority.
func (s *Service) effectiveUses(ctx context.Context, asset, version ids.ID, frozen []manifest.Use) ([]manifest.Use, error) {
	if source, ok := s.rights.(interface {
		EffectiveUses(context.Context, ids.ID, ids.ID) ([]manifest.Use, error)
	}); ok {
		return source.EffectiveUses(ctx, asset, version)
	}
	return frozen, nil
}

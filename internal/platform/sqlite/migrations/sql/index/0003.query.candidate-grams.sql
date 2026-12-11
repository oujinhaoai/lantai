-- The existing directory projection stays readable, but cannot prove posting
-- coverage until a full rebuild publishes both in the same transaction.
ALTER TABLE query_state ADD COLUMN candidate_grams_ready INTEGER NOT NULL DEFAULT 0 CHECK (candidate_grams_ready IN (0, 1));

CREATE TABLE query_candidate_grams (
 project_id TEXT NOT NULL,
 gram TEXT NOT NULL,
 asset_id TEXT NOT NULL,
 PRIMARY KEY(project_id, gram, asset_id)
) WITHOUT ROWID;
CREATE INDEX query_candidate_grams_asset ON query_candidate_grams(asset_id);

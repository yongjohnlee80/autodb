-- 000006 — audit search indexes: the two filters of an audit search that had
-- no index to read by. See postgres/000006_update_audit_search_indexes.sql for
-- what each is.
--
-- Additive: a binary before this script reads and writes audit_log as before.
-- The two builds take time in proportion to the log.

CREATE INDEX IF NOT EXISTS idx_audit_action_created ON audit_log(action, created_at, id);
CREATE INDEX IF NOT EXISTS idx_audit_user_created ON audit_log(user_id, created_at, id);

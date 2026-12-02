-- Reverts 000006_update_audit_search_indexes.sql: the two indexes go. An audit
-- search still answers without them, by reading the log.

DROP INDEX IF EXISTS idx_audit_user_created;
DROP INDEX IF EXISTS idx_audit_action_created;

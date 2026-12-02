-- 000006 — audit search indexes: the two filters of an audit search that had
-- no index to read by.
--
-- idx_audit_action_created  audit_log by action, in time order within one. A
--                           search for an action reads that action's rows and
--                           no others; the remote activity page is such a
--                           search, for three actions.
-- idx_audit_user_created    the same for a user.
--
-- Both end in created_at, id, the listing's order, so a page is read off the
-- index and nothing is sorted. Without them, a search for an action or a user
-- with fewer rows than one page read the whole log to learn there were no more.
--
-- Additive: a binary before this script reads and writes audit_log as before.
-- The two builds take time in proportion to the log. The index on the
-- partitioned table is built on every partition, and a partition made later
-- gets it too.

CREATE INDEX IF NOT EXISTS idx_audit_action_created ON audit_log(action, created_at, id);
CREATE INDEX IF NOT EXISTS idx_audit_user_created ON audit_log(user_id, created_at, id);

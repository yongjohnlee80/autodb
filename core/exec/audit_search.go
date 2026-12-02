package exec

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/yongjohnlee80/golib/dao"

	"github.com/yongjohnlee80/autodb/core/meta"
)

// The audit log, searched: the admin's view of everything the server
// recorded, narrowed the way history is — connection, workspace, user, time,
// and here actions — in the query, a keyset page at a time.
//
// ROWS BEFORE SCHEMA SCRIPT 000003 NAME NO CONNECTION. The audit log had no
// connection column; the connection was only in detail's prose, and parsing
// prose is what correlated columns exist to avoid, so those rows are not
// backfilled. A connection or workspace filter therefore cannot match them,
// and the page says from when it can (ConnFilterSince) rather than presenting
// a partial answer as the whole.

// AuditFilter narrows an audit search; every field optional, combined with AND.
type AuditFilter struct {
	ConnID, WorkspaceID, UserID int64
	From, To                    time.Time // [From, To)
	Actions                     []string
	Limit                       int
	Before                      *AuditCursor
}

// AuditCursor is a position in the listing's order: newest first by when the
// row was written, then by id.
type AuditCursor struct {
	CreatedAt int64 // unix seconds, as stored
	ID        int64
}

// AuditRow is one audit row, resolved for display.
type AuditRow struct {
	ID        int64
	UserID    int64
	User      string
	IP        string
	Action    string
	Detail    string
	ConnID    int64 // 0: about no connection, or written before 000003
	Conn      string
	TxID      string
	AttemptID string
	CreatedAt time.Time
}

// AuditPage is one page of an audit search.
type AuditPage struct {
	Rows []AuditRow
	Next *AuditCursor // nil at the end
	// ConnFilterSince is when the audit log began recording connections
	// (000003's applied_at): a connection or workspace filter covers rows
	// from then on. Zero if the store does not record it.
	ConnFilterSince time.Time
}

// SearchAudit is one page of the audit rows f keeps, newest first — for an
// admin only: the audit log is every user's.
func (e *Engine) SearchAudit(ctx context.Context, token string, f AuditFilter) (AuditPage, error) {
	if _, err := e.auth.RequireAdmin(ctx, token); err != nil {
		return AuditPage{}, err
	}
	return e.searchAudit(ctx, f)
}

// RemoteActivityActions are the remote connection events: a device
// enrolled, a device at a new address, a refused connection.
var RemoteActivityActions = []string{"remote_device_enrolled", "remote_new_ip", "remote_access_denied"}

// SearchRemoteActivity is the audit search over the remote connection events
// only. An admin sees all three kinds, anyone's; anyone else sees their own
// device enrollments and new addresses, and nothing else: the filter's user
// is theirs whatever was asked, and a refusal (remote_access_denied) is not
// theirs to see. f.Actions narrows within what the caller may see.
func (e *Engine) SearchRemoteActivity(ctx context.Context, token string, f AuditFilter) (AuditPage, error) {
	ident, err := e.auth.ValidateToken(ctx, token)
	if err != nil {
		return AuditPage{}, err
	}
	allowed := RemoteActivityActions
	if ident.Role() != meta.RoleAdmin {
		allowed = RemoteActivityActions[:2]
		f.UserID = ident.UserID()
	}
	var actions []string
	for _, a := range allowed {
		if len(f.Actions) == 0 || slices.Contains(f.Actions, a) {
			actions = append(actions, a)
		}
	}
	if len(actions) == 0 {
		return AuditPage{}, nil
	}
	f.Actions = actions
	f.ConnID, f.WorkspaceID = 0, 0
	return e.searchAudit(ctx, f)
}

// searchAudit is one page of the audit rows f keeps, for a caller already
// authorized to see them.
//
// EVERY STATEMENT IT SENDS READS ONE INDEX IN THE LISTING'S ORDER, and stops
// when it has a page. The audit log is the store's largest table, so a
// statement that reads it in time order, or sorts what it found, takes longer
// as the log grows: a search for three rare actions over two million rows
// read all of them, for minutes, to return a handful.
//
// Two rules keep that so:
//
//   - One filter leads each statement, and it is an equality: the connection
//     if the search names one, else the action, else the user; each has an
//     index that continues in the listing's order (auditLeadIndexes). The
//     other filters are checked on the rows that index gives (auditCheck).
//     Which filter leads is decided here and not by the store, because SQLite
//     keeps no statistics on this table and cannot tell which index reads
//     less. A connection leads because it did before the action and user
//     indexes existed, so no search by connection reads more than it did.
//   - A list of values for the leading filter (a workspace's connections,
//     several actions) is asked one value at a time. No index gives the rows
//     of several values in time order, so asked as a list SQLite collects
//     every matching row and sorts them, on every page. Each value gives its
//     own newest rows, a page of them, and the page returned is the newest of
//     those.
//
// WHAT A SEARCH WITH TWO FILTERS STILL READS. The leading filter's rows are
// read newest first until a page of them passes the others. Where the leading
// filter has many rows and a checking one keeps few, that is many rows for
// one page: a connection and a rare action, or a common action and a user
// with few rows. Neither reads more than it did before the action and user
// indexes, and neither order of the two is right for both. An index on both
// columns is what would make such a search exact.
func (e *Engine) searchAudit(ctx context.Context, f AuditFilter) (AuditPage, error) {
	var page AuditPage
	var err error
	if page.ConnFilterSince, _, err = e.store.ScriptAppliedAt(ctx, 3); err != nil {
		return AuditPage{}, err
	}
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultHistoryLimit
	}
	limit = min(limit, MaxHistoryLimit)

	var connIDs []any
	if f.ConnID != 0 {
		connIDs = []any{f.ConnID}
	}
	if f.WorkspaceID != 0 {
		links, err := e.store.WorkspaceConns.OnCtx(ctx).With(meta.WcWsID, f.WorkspaceID).Select()
		if err != nil {
			return AuditPage{}, err
		}
		in := make([]any, 0, len(links))
		for _, l := range links {
			if f.ConnID == 0 || l.ConnectionID == f.ConnID {
				in = append(in, l.ConnectionID)
			}
		}
		if connIDs = distinct(in); len(connIDs) == 0 {
			return page, nil // no connection is in it, so no row can be
		}
	}
	actions := make([]any, len(f.Actions))
	for i, a := range f.Actions {
		actions[i] = a
	}
	actions = distinct(actions)

	// lead is the filter each statement reads by, and leads its values: one
	// statement each. With no lead, one statement reads the log in time order.
	var lead meta.AuditField
	leads := []any{nil}
	switch {
	case len(connIDs) > 0:
		lead, leads = meta.AuditConnID, connIDs
	case len(actions) > 0:
		lead, leads = meta.AuditAction, actions
	case f.UserID != 0:
		lead, leads = meta.AuditUserID, []any{f.UserID}
	}
	var opts []dao.QueryOption
	if e.hookAuditQuery != nil {
		opts = append(opts, dao.WithHooks(e.hookAuditQuery))
	}
	var rows []*meta.AuditEntry
	for _, v := range leads {
		q := e.store.Audit.OnCtx(ctx, opts...).OrderBy(dao.Desc(meta.AuditByCreatedAt), dao.Desc(meta.AuditByID))
		if lead != "" {
			q = q.With(lead, v)
		}
		if lead != meta.AuditAction && len(actions) > 0 {
			q = q.WithPredicate(e.auditCheck(meta.AuditAction, actions))
		}
		if lead != meta.AuditUserID && f.UserID != 0 {
			q = q.WithPredicate(e.auditCheck(meta.AuditUserID, []any{f.UserID}))
		}
		if !f.From.IsZero() {
			q = q.WithPredicate(dao.Gte(string(meta.AuditCreatedAt), f.From.Unix()))
		}
		if !f.To.IsZero() {
			q = q.WithPredicate(dao.Lt(string(meta.AuditCreatedAt), f.To.Unix()))
		}
		if c := f.Before; c != nil {
			q = q.WithPredicate(dao.Or(
				dao.Lt(string(meta.AuditCreatedAt), c.CreatedAt),
				dao.And(dao.Eq(string(meta.AuditCreatedAt), c.CreatedAt), dao.Lt(string(meta.AuditID), c.ID)),
			))
		}
		got, err := q.Limit(uint64(limit + 1)).Select()
		if err != nil {
			return AuditPage{}, err
		}
		rows = append(rows, got...)
	}
	if len(leads) > 1 {
		// Each value's rows came newest first; a row has one value, so none
		// came twice. The newest of them all are the page.
		slices.SortFunc(rows, func(a, b *meta.AuditEntry) int {
			if c := cmp.Compare(b.CreatedAt, a.CreatedAt); c != 0 {
				return c
			}
			return cmp.Compare(b.ID, a.ID)
		})
	}
	if len(rows) > limit {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		page.Next = &AuditCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	names := map[int64]string{}
	conns := map[int64]string{}
	for _, r := range rows {
		row := AuditRow{ID: r.ID, UserID: r.UserID, User: e.userName(ctx, names, r.UserID),
			IP: r.IP, Action: r.Action, Detail: r.Detail, ConnID: r.ConnID,
			TxID: r.TxID, AttemptID: r.AttemptID, CreatedAt: time.Unix(r.CreatedAt, 0)}
		if r.ConnID != 0 {
			row.Conn = e.connName(ctx, conns, r.ConnID)
		}
		page.Rows = append(page.Rows, row)
	}
	return page, nil
}

// auditLeadIndexes names the index a statement of searchAudit reads by, for
// each filter that can lead one, and for none. Each continues in created_at
// order after its filter's column, so the listing's order is the index's.
var auditLeadIndexes = map[meta.AuditField]string{
	"":               "idx_audit_created",
	meta.AuditConnID: "idx_audit_conn_created",
	meta.AuditAction: "idx_audit_action_created", // schema script 000006
	meta.AuditUserID: "idx_audit_user_created",   // schema script 000006
}

// auditCheck is a filter of searchAudit that does not lead its statement: col
// is one of vs, checked on the rows the leading filter's index gives.
//
// PostgreSQL is given the plain condition and chooses by its statistics.
// SQLite is told not to choose: with two indexes that each match one
// condition and no statistics, it cannot know which reads fewer rows, and the
// wrong one reads a whole action's or user's history to find one
// connection's rows. A unary plus on the column is its way to be told a
// condition is not for an index (engine.Name.UnaryPlusDisqualifiesIndexTerms).
// The values are the column's own type: an action's text, a user's id.
func (e *Engine) auditCheck(col meta.AuditField, vs []any) dao.Predicate {
	if !e.store.Engine().UnaryPlusDisqualifiesIndexTerms() {
		return dao.In(string(col), vs)
	}
	return dao.Raw("+"+string(col)+" IN (?"+strings.Repeat(", ?", len(vs)-1)+")", vs...)
}

// distinct is vs without its repeats, in its order.
func distinct(vs []any) []any {
	seen := make(map[any]bool, len(vs))
	out := vs[:0:0]
	for _, v := range vs {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

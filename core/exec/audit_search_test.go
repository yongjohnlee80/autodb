package exec

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yongjohnlee80/golib/dao"

	"github.com/yongjohnlee80/autodb/core/auth"
	"github.com/yongjohnlee80/autodb/core/engine"
	"github.com/yongjohnlee80/autodb/core/meta"
)

// audit_search_test.go holds the audit search: every row about a connection
// names it, the filters run in the query, it is an admin's, and its pages are
// the listing.

func auditRow(t *testing.T, f *fixture, connID, createdAt int64, action string) int64 {
	t.Helper()
	id, err := f.store.Audit.OnCtx(context.Background()).
		Set(meta.AuditUserID, rootIdent(t, f).UserID()).Set(meta.AuditIP, testIP).
		Set(meta.AuditAction, action).Set(meta.AuditDetail, "d").Set(meta.AuditCreatedAt, createdAt).
		Set(meta.AuditTxID, "").Set(meta.AuditConnID, connID).Insert()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func auditIDs(p AuditPage) []int64 {
	out := make([]int64, len(p.Rows))
	for i, r := range p.Rows {
		out[i] = r.ID
	}
	return out
}

// The writers name the connection a row is about — the column every
// connection and workspace filter reads.
func TestEveryAuditRowAboutAConnectionNamesIt(t *testing.T) {
	onBothStores(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		other, err := f.eng.CreateConnection(ctx, f.rootTok, "other", "sqlite",
			fmt.Sprintf("file:aud%d?mode=memory&cache=shared", fixtureSeq.Add(1)), testIP)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.eng.RenameConnection(ctx, f.rootTok, other, "other2", testIP); err != nil {
			t.Fatal(err)
		}
		uid, err := f.svc.CreateUser(ctx, f.rootTok, "ann", "ann-passphrase-long", "editor", testIP)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.svc.AddGrant(ctx, f.rootTok, uid, other, "reader", testIP); err != nil {
			t.Fatal(err)
		}
		ws, err := f.eng.CreateWorkspace(ctx, f.rootTok, "prod", testIP)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.eng.AttachConnection(ctx, f.rootTok, ws, other, testIP); err != nil {
			t.Fatal(err)
		}
		if _, err := f.eng.Execute(ctx, f.rootTok, other, "SELECT 1", testIP); err != nil {
			t.Fatal(err)
		}
		for _, action := range []string{"connection_created", "connection_rename", "grant_added", "workspace_attach", "exec", "exec_result"} {
			rows := f.audits(t, action)
			found := false
			for _, r := range rows {
				if r.ConnID == other {
					found = true
				}
			}
			if !found {
				t.Errorf("no %q audit row names connection %d (rows: %d)", action, other, len(rows))
			}
		}
	})
}

func TestAuditSearchFiltersByConnectionWorkspaceActionAndUser(t *testing.T) {
	onBothStores(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		a := auditRow(t, f, f.connID, 100, "exec")
		b := auditRow(t, f, f.connID+1000, 101, "grant_added")
		search := func(flt AuditFilter) []int64 {
			t.Helper()
			flt.From = time.Unix(1, 0)
			flt.To = time.Unix(1000, 0) // only the rows written here, not the fixture's own
			p, err := f.eng.SearchAudit(ctx, f.rootTok, flt)
			if err != nil {
				t.Fatal(err)
			}
			return auditIDs(p)
		}
		if got := search(AuditFilter{ConnID: f.connID}); len(got) != 1 || got[0] != a {
			t.Errorf("by connection: %v, want [%d]", got, a)
		}
		if got := search(AuditFilter{Actions: []string{"grant_added"}}); len(got) != 1 || got[0] != b {
			t.Errorf("by action: %v, want [%d]", got, b)
		}
		ws, err := f.eng.CreateWorkspace(ctx, f.rootTok, "prod", testIP)
		if err != nil {
			t.Fatal(err)
		}
		if got := search(AuditFilter{WorkspaceID: ws}); len(got) != 0 {
			t.Errorf("an empty workspace: %v, want none", got)
		}
		if err := f.eng.AttachConnection(ctx, f.rootTok, ws, f.connID, testIP); err != nil {
			t.Fatal(err)
		}
		if got := search(AuditFilter{WorkspaceID: ws}); len(got) != 1 || got[0] != a {
			t.Errorf("by workspace: %v, want [%d]", got, a)
		}
		if got := search(AuditFilter{UserID: rootIdent(t, f).UserID() + 999}); len(got) != 0 {
			t.Errorf("by a user who wrote nothing: %v, want none", got)
		}
		p, err := f.eng.SearchAudit(ctx, f.rootTok, AuditFilter{})
		if err != nil || p.ConnFilterSince.IsZero() {
			t.Errorf("ConnFilterSince %v (%v): the connection filter's start is not reported", p.ConnFilterSince, err)
		}
	})
}

// The audit log is every user's, so only an admin reads it.
func TestAuditSearchIsForAnAdmin(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if _, err := f.svc.CreateUser(ctx, f.rootTok, "rita", "rita-passphrase-long", "reader", testIP); err != nil {
		t.Fatal(err)
	}
	tok, _, err := f.svc.Login(ctx, "rita", "rita-passphrase-long", testIP)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.eng.SearchAudit(ctx, tok, AuditFilter{}); !errors.Is(err, auth.ErrDenied) {
		t.Errorf("a reader's audit search: %v, want ErrDenied", err)
	}
}

// [From, To), newest first by created_at then id, and pages that lose nothing
// across a tie — with a row whose id disagrees with its time.
func TestAuditSearchPagesAndRange(t *testing.T) {
	onBothStores(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		var rows []int64
		for i := 0; i < 5; i++ {
			rows = append(rows, auditRow(t, f, 0, int64(600+i/2), "login"))
		}
		early := auditRow(t, f, 0, 500, "login") // highest id, earliest time
		_ = auditRow(t, f, 0, 700, "login")      // at To: out
		want := []int64{rows[4], rows[3], rows[2], rows[1], rows[0], early}
		var got []int64
		var cur *AuditCursor
		for pages := 0; ; pages++ {
			if pages > 10 {
				t.Fatal("paging does not terminate")
			}
			p, err := f.eng.SearchAudit(ctx, f.rootTok, AuditFilter{From: time.Unix(500, 0), To: time.Unix(700, 0), Limit: 2, Before: cur})
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, auditIDs(p)...)
			if p.Next == nil {
				break
			}
			cur = p.Next
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("paged audit %v, want %v", got, want)
		}
	})
}

// auditStatements keeps each statement an audit search sends.
type auditStatements struct {
	dao.NopHook
	got []dao.QueryInfo
}

func (h *auditStatements) BeforeExec(_ context.Context, q *dao.QueryInfo) error {
	h.got = append(h.got, dao.QueryInfo{SQL: q.SQL, Args: slices.Clone(q.Args)})
	return nil
}

// auditFiller writes n rows of one action, user and connection straight into
// the store, at created_at from+1..from+n: a log large enough that a statement
// which reads all of it shows.
func auditFiller(t *testing.T, f *fixture, n int, action string, userID, connID, from int64) {
	t.Helper()
	q := `INSERT INTO audit_log (user_id, ip, action, detail, created_at, tx_id, attempt_id, conn_id)
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		SELECT ?, '', ?, 'd', ? + i, '', '', ? FROM n`
	args := []any{n, userID, action, from, connID}
	if f.store.Engine() == engine.Postgres {
		q = `INSERT INTO audit_log (user_id, ip, action, detail, created_at, tx_id, attempt_id, conn_id)
			SELECT $1::bigint, '', $2::text, 'd', $3::bigint + i, '', '', $4::bigint FROM generate_series(1, $5::bigint) AS i`
		args = []any{userID, action, from, connID, n}
	}
	if _, err := f.store.Conn().ExecContext(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

// sqlitePlan is how SQLite would run st: one line per step.
func sqlitePlan(t *testing.T, f *fixture, st dao.QueryInfo) []string {
	t.Helper()
	rows, err := f.store.Conn().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+st.SQL, st.Args...)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN %s: %v", st.SQL, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id, parent, unused int64
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// postgresRowsRead runs st and answers how many rows its scans read: the rows
// they returned and the rows they read and dropped.
func postgresRowsRead(t *testing.T, f *fixture, st dao.QueryInfo) (read float64, plan string) {
	t.Helper()
	rows, err := f.store.Conn().QueryContext(context.Background(), "EXPLAIN (ANALYZE, FORMAT JSON) "+st.SQL, st.Args...)
	if err != nil {
		t.Fatalf("EXPLAIN %s: %v", st.SQL, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan += line
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var doc []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(plan), &doc); err != nil || len(doc) != 1 {
		t.Fatalf("EXPLAIN's answer (%v): %s", err, plan)
	}
	var walk func(n map[string]any)
	walk = func(n map[string]any) {
		num := func(k string) float64 { v, _ := n[k].(float64); return v }
		if kind, _ := n["Node Type"].(string); strings.HasSuffix(kind, "Scan") {
			loops := max(num("Actual Loops"), 1)
			read += loops * (num("Actual Rows") + num("Rows Removed by Filter") + num("Rows Removed by Index Recheck"))
		}
		kids, _ := n["Plans"].([]any)
		for _, k := range kids {
			if kn, ok := k.(map[string]any); ok {
				walk(kn)
			}
		}
	}
	walk(doc[0].Plan)
	return read, plan
}

// An audit search reads its page off an index: every statement reads its
// leading filter's index in the listing's order and stops when it has a page.
// A statement that reads the log in time order, or sorts what it found, grows
// with the log: two million rows read, for minutes, for a remote activity page
// of a few.
//
// SQLite is asked for each statement's plan, which must be one step: a read of
// the index its leading filter has. PostgreSQL chooses by statistics, so it is
// asked what each statement read, against a log of sixty thousand rows in
// three partitions.
//
// The shapes are those whose leading filter decides what is read. A checking
// filter that keeps few of a leading filter's many rows still reads those rows
// (searchAudit says which searches), and no shape here is one.
func TestAnAuditSearchReadsAPageNotTheLog(t *testing.T) {
	onBothStores(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		root := rootIdent(t, f).UserID()
		other, err := f.eng.CreateConnection(ctx, f.rootTok, "other", "sqlite",
			fmt.Sprintf("file:audplan%d?mode=memory&cache=shared", fixtureSeq.Add(1)), testIP)
		if err != nil {
			t.Fatal(err)
		}
		ws, err := f.eng.CreateWorkspace(ctx, f.rootTok, "both", testIP)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []int64{f.connID, other} {
			if err := f.eng.AttachConnection(ctx, f.rootTok, ws, c, testIP); err != nil {
				t.Fatal(err)
			}
		}
		// The log: one busy connection's statements by one user, and a few
		// rows of three rare actions by another user on another connection,
		// at three times: long ago, forty days ago and today. On PostgreSQL
		// that is three partitions, as a store in use has: the default one and
		// two months', each with the indexes its parent has.
		const filler = 20000
		const rareUser = 7777
		rare := []string{"remote_device_enrolled", "remote_new_ip", "remote_access_denied"}
		now := time.Now().Unix()
		for _, from := range []int64{10_000, now - 40*86400, now - 86400} {
			auditFiller(t, f, filler, "exec", root, f.connID, from)
			for i, action := range rare {
				auditFiller(t, f, 2, action, rareUser, other, from+filler+int64(100*i))
			}
		}
		if f.store.Engine() == engine.Postgres {
			for _, at := range []int64{now - 40*86400, now} {
				if err := f.store.RollPartitions(ctx, time.Unix(at, 0)); err != nil {
					t.Fatal(err)
				}
			}
			parts, err := f.store.PartitionNames(ctx, "audit_log")
			if err != nil || len(parts) < 3 {
				t.Fatalf("control: the log is in partitions %v (%v), want the default one and two months' at least", parts, err)
			}
			if _, err := f.store.Conn().ExecContext(ctx, "ANALYZE audit_log"); err != nil {
				t.Fatal(err)
			}
		}
		const limit = 5
		cases := []struct {
			name       string
			flt        AuditFilter
			lead       meta.AuditField
			statements int // per page
		}{
			{"no filter", AuditFilter{}, "", 1},
			{"a connection", AuditFilter{ConnID: other}, meta.AuditConnID, 1},
			{"a workspace of two connections", AuditFilter{WorkspaceID: ws}, meta.AuditConnID, 2},
			{"three rare actions", AuditFilter{Actions: rare}, meta.AuditAction, 3},
			{"the commonest action", AuditFilter{Actions: []string{"exec"}}, meta.AuditAction, 1},
			{"a user with few rows", AuditFilter{UserID: rareUser}, meta.AuditUserID, 1},
			{"a user and two actions", AuditFilter{UserID: rareUser, Actions: rare[:2]}, meta.AuditAction, 2},
			{"a connection, an action and a user", AuditFilter{ConnID: other, UserID: rareUser, Actions: rare[:1]}, meta.AuditConnID, 1},
			{"an action in a time range", AuditFilter{Actions: rare[2:], From: time.Unix(10_000, 0), To: time.Unix(40_000, 0)}, meta.AuditAction, 1},
		}
		for _, c := range cases {
			hook := &auditStatements{}
			f.eng.hookAuditQuery = hook
			flt := c.flt
			flt.Limit = limit
			first, err := f.eng.SearchAudit(ctx, f.rootTok, flt)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			pages := 1
			if first.Next != nil { // the second page: the same statements, from a position
				flt.Before = first.Next
				if _, err := f.eng.SearchAudit(ctx, f.rootTok, flt); err != nil {
					t.Fatalf("%s, second page: %v", c.name, err)
				}
				pages = 2
			}
			f.eng.hookAuditQuery = nil
			if len(hook.got) != pages*c.statements {
				t.Errorf("%s: %d statements over %d page(s), want %d a page: one for each value of the leading filter",
					c.name, len(hook.got), pages, c.statements)
			}
			for _, st := range hook.got {
				if f.store.Engine() == engine.SQLite {
					index := regexp.MustCompile(`^(SEARCH|SCAN) audit_log USING INDEX ` + auditLeadIndexes[c.lead] + `\b`)
					if plan := sqlitePlan(t, f, st); len(plan) != 1 || !index.MatchString(plan[0]) {
						t.Errorf("%s: the plan is %q, want one read of %s and nothing else\n%s",
							c.name, plan, auditLeadIndexes[c.lead], st.SQL)
					}
					continue
				}
				// A statement asks for limit+1 rows. Reading a few times that
				// is a page; reading the filler is the log.
				if read, plan := postgresRowsRead(t, f, st); read > 20*(limit+1) {
					t.Errorf("%s: the statement read %.0f rows of a log of %d to return at most %d\n%s\n%s",
						c.name, read, 3*filler, limit+1, st.SQL, plan)
				}
			}
		}
	})
}

// Several values of the leading filter are asked one at a time, and the page
// is the newest rows of them all: in the listing's order, across values and
// across a tie, with nothing lost or repeated from page to page. A value named
// twice is asked once.
func TestAuditSearchPagesAcrossSeveralActionsAndConnections(t *testing.T) {
	onBothStores(t, func(t *testing.T, f *fixture) {
		ctx := context.Background()
		other, err := f.eng.CreateConnection(ctx, f.rootTok, "other", "sqlite",
			fmt.Sprintf("file:audmerge%d?mode=memory&cache=shared", fixtureSeq.Add(1)), testIP)
		if err != nil {
			t.Fatal(err)
		}
		outside := other + 1000
		type row struct {
			id, at int64
			action string
			conn   int64
		}
		var rows []row
		add := func(conn, at int64, action string) {
			rows = append(rows, row{auditRow(t, f, conn, at, action), at, action, conn})
		}
		// Interleaved in time, with ties across actions and connections, and
		// ids that disagree with the times.
		add(f.connID, 305, "a")
		add(other, 300, "b")
		add(f.connID, 305, "b")
		add(outside, 305, "a")
		add(other, 301, "c")
		add(f.connID, 300, "a")
		add(other, 305, "c")
		add(f.connID, 299, "d")
		add(other, 305, "a")
		// The newest rows are one action's on one connection, more of them
		// than a page: each value has to be asked for a whole page, not a share.
		add(f.connID, 306, "a")
		add(f.connID, 307, "a")
		add(f.connID, 308, "a")
		want := func(keep func(row) bool) []int64 {
			var kept []row
			for _, r := range rows {
				if keep(r) {
					kept = append(kept, r)
				}
			}
			slices.SortFunc(kept, func(x, y row) int {
				if c := cmp.Compare(y.at, x.at); c != 0 {
					return c
				}
				return cmp.Compare(y.id, x.id)
			})
			out := make([]int64, len(kept))
			for i, r := range kept {
				out[i] = r.id
			}
			return out
		}
		paged := func(flt AuditFilter) []int64 {
			t.Helper()
			flt.From, flt.To, flt.Limit = time.Unix(200, 0), time.Unix(400, 0), 2
			var got []int64
			for pages := 0; ; pages++ {
				if pages > 20 {
					t.Fatal("paging does not terminate")
				}
				p, err := f.eng.SearchAudit(ctx, f.rootTok, flt)
				if err != nil {
					t.Fatal(err)
				}
				if len(p.Rows) > flt.Limit {
					t.Fatalf("a page of %d rows, over its limit of %d", len(p.Rows), flt.Limit)
				}
				got = append(got, auditIDs(p)...)
				if p.Next == nil {
					return got
				}
				flt.Before = p.Next
			}
		}
		abc := func(r row) bool { return r.action != "d" }
		if got, w := paged(AuditFilter{Actions: []string{"a", "b", "c", "a"}}), want(abc); fmt.Sprint(got) != fmt.Sprint(w) {
			t.Errorf("three actions, one named twice: %v, want %v", got, w)
		}
		ws, err := f.eng.CreateWorkspace(ctx, f.rootTok, "both", testIP)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []int64{f.connID, other} {
			if err := f.eng.AttachConnection(ctx, f.rootTok, ws, c, testIP); err != nil {
				t.Fatal(err)
			}
		}
		inWs := func(r row) bool { return r.conn == f.connID || r.conn == other }
		if got, w := paged(AuditFilter{WorkspaceID: ws}), want(inWs); fmt.Sprint(got) != fmt.Sprint(w) {
			t.Errorf("a workspace of two connections: %v, want %v", got, w)
		}
		wsAC := func(r row) bool { return inWs(r) && (r.action == "a" || r.action == "c") }
		if got, w := paged(AuditFilter{WorkspaceID: ws, Actions: []string{"c", "a"}}), want(wsAC); fmt.Sprint(got) != fmt.Sprint(w) {
			t.Errorf("a workspace and two actions: %v, want %v", got, w)
		}
		// A connection and a workspace are both kept: the connection, if the
		// workspace has it, and nothing if it does not.
		onOther := func(r row) bool { return r.conn == other }
		if got, w := paged(AuditFilter{WorkspaceID: ws, ConnID: other}), want(onOther); fmt.Sprint(got) != fmt.Sprint(w) {
			t.Errorf("a workspace and one of its connections: %v, want %v", got, w)
		}
		if got := paged(AuditFilter{WorkspaceID: ws, ConnID: outside}); len(got) != 0 {
			t.Errorf("a workspace and a connection outside it: %v, want none", got)
		}
	})
}

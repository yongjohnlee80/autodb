package tui

import (
	"context"
	"fmt"
	"time"

	tuidecl "github.com/yongjohnlee80/golib/tui/decl"
)

// MANAGERS — the lists an operator administers: connections, users, tokens,
// addresses, workspaces.
//
// Each is a dialog over a table model the host fills, with its actions as
// buttons beside it and a status line on its help. A manager's rows and every
// call it makes are pinned to the connection generation it was opened under:
// a row id captured before a reconnect must not be acted on after it, so a
// call over a superseded connection fails rather than landing on another
// server's row. A call that succeeds reloads the manager, and the explorer,
// which shows the same objects.

// manager is one administered list.
type manager[T any] struct {
	model      *tuidecl.ListModel
	rows       []T
	all        []T           // unfiltered answer, for views that hide historical rows
	project    func([]T) []T // loop-owned presentation filter; nil means every row
	after      func()        // loop-owned hook after a refreshed model, for paired views
	bound      *Bound
	status     string // the source its help line reads
	load       func(ctx context.Context, b *Bound) ([]T, error)
	beforeLoad func(context.Context) // test seam for a worker held before its pinned load
	completed  func(shown bool)      // test seam: a reload's answer reached the loop; shown, or dropped as not the newest's
	noticed    func(shown bool)      // test seam: a load's slow notice reached the loop; shown, or dropped
	row        func(T) tuidecl.Row
	reloads    uint64 // the newest reload's sequence; an older answer is dropped
}

// defaultListSlowAfter is how long a manager's load may take before its help
// line says the server has not answered yet. The load goes on, and its answer
// is shown when it comes: a list that needs a minute still arrives, and the
// operator has been told what they are waiting for. Before, "loading…" stayed
// with nothing to tell a slow answer from one that would never come, for the
// minutes a remote activity search read a whole audit log.
const defaultListSlowAfter = 30 * time.Second

// slowAfter is how long one manager load may take before it is called slow.
func (h *Host) slowAfter() time.Duration {
	if h.listSlowAfter > 0 {
		return h.listSlowAfter
	}
	return defaultListSlowAfter
}

func newManager[T any](status string, load func(context.Context, *Bound) ([]T, error), row func(T) tuidecl.Row, roles ...string) *manager[T] {
	return &manager[T]{model: tuidecl.NewListModel(roles...), status: status, load: load, row: row}
}

// at is row i, if there is one — a table's currentIndex.
func (m *manager[T]) at(i int) (T, bool) {
	var zero T
	if i < 0 || i >= len(m.rows) {
		return zero, false
	}
	return m.rows[i], true
}

// abandon gives up m's loads still out: their answers and their slow notices
// are no longer m's to show. It is for managers that share one help line,
// when another of them takes it.
func (m *manager[T]) abandon() { m.reloads++ }

// openManager pins m to the current connection and loads it.
func openManager[T any](h *Host, m *manager[T]) {
	m.bound = h.session.Bind()
	reloadManager(h, m, "")
}

// reloadManager lists m's rows again, under its pinned connection, and then
// shows done on m's help line: what the call that asked for the reload
// answered, which "loading…" stands in for meanwhile. A load the server has
// not answered within slowAfter says so beside "loading…", and goes on.
//
// ONLY THE NEWEST RELOAD'S ANSWER IS SHOWN. Two reloads on one connection run
// at once — a filter then a clear, next then prev — and their answers can
// arrive in either order. The state a reload is for (the page, the filter,
// the next cursor its after-hook reads) is the newest one, so an older answer
// arriving last would pair its rows with the newer page's cursor. Each reload
// takes a sequence number, and an answer that is not the newest's changes
// nothing: not the rows, not the status, not the after-hook's state.
func reloadManager[T any](h *Host, m *manager[T], done string) {
	m.reloads++
	seq := m.reloads
	bound := m.bound
	load := m.load // the scope is loop-owned and may change before the worker starts
	before := m.beforeLoad
	type listed struct {
		rows []T
		err  error
	}
	h.set(m.status, "loading…")
	// answered is the loop's: set by the answer, read by the timer's post.
	answered := false
	after := h.slowAfter()
	slow := time.AfterFunc(after, func() {
		if h.ctx.Err() != nil {
			return // the program stopped; nobody is waiting
		}
		h.p.Post(func() {
			// Not once it answered, and not on a help line that is another
			// load's now: a newer reload's, or another manager's (abandon).
			shown := !answered && seq == m.reloads && bound == m.bound
			if shown {
				h.set(m.status, fmt.Sprintf("loading… the server has not answered in %s", after))
			}
			if m.noticed != nil {
				m.noticed(shown)
			}
		})
	})
	do(h, func(ctx context.Context) listed {
		if before != nil {
			before(ctx)
		}
		rows, err := load(ctx, bound)
		return listed{rows: rows, err: err}
	}, func(l listed) {
		answered = true
		slow.Stop()
		shown := false
		if m.completed != nil {
			defer func() { m.completed(shown) }()
		}
		if seq != m.reloads {
			return // a newer reload was asked for, or the help line was given up (abandon)
		}
		if bound != m.bound || bound.Gen() != h.session.Gen() || bound.IdentityEpoch() != h.session.IdentityEpoch() {
			return // reopened, or over a connection that is gone
		}
		shown = true
		if l.err != nil {
			h.set(m.status, WireErrorMessage(l.err))
			return
		}
		m.all = l.rows
		m.reproject()
		h.set(m.status, done)
	})
}

func (m *manager[T]) reproject() {
	m.rows = m.all
	if m.project != nil {
		m.rows = m.project(m.all)
	}
	out := make([]tuidecl.Row, len(m.rows))
	for i, r := range m.rows {
		out[i] = m.row(r)
	}
	m.model.Reset(out)
	if m.after != nil {
		m.after()
	}
}

// managerCall runs what under m's pinned connection, says how it went on
// m's help line, and reloads m and the explorer when it went well.
func managerCall[T any](h *Host, m *manager[T], what string, fn func(context.Context, *Bound) error) {
	managerCallSaying(h, m, what, func(ctx context.Context, b *Bound) (string, error) {
		return what + ": ok", fn(ctx, b)
	})
}

// managerCallSaying is managerCall for a call whose success has more to say
// than "ok": fn returns the line shown once the rows are back.
func managerCallSaying[T any](h *Host, m *manager[T], what string, fn func(context.Context, *Bound) (string, error)) {
	bound := m.bound
	if bound == nil {
		return
	}
	type answered struct {
		said string
		err  error
	}
	do(h, func(ctx context.Context) answered {
		said, err := fn(ctx, bound)
		return answered{said, err}
	}, func(a answered) {
		if bound != m.bound || bound.Gen() != h.session.Gen() || bound.IdentityEpoch() != h.session.IdentityEpoch() {
			h.set(m.status, what+": the connection changed — nothing was done here")
			return
		}
		if a.err != nil {
			h.set(m.status, what+": "+WireErrorMessage(a.err))
			return
		}
		reloadManager(h, m, a.said)
		h.reloadExplorer()
	})
}

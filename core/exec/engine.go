package exec

import (
	"context"
	"errors"
	"fmt"
	"github.com/yongjohnlee80/autodb/core/engine"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yongjohnlee80/golib/dao"
	golibpg "github.com/yongjohnlee80/golib/dao/postgres"

	"github.com/yongjohnlee80/autodb/core/admission"
	"github.com/yongjohnlee80/autodb/core/auth"
	"github.com/yongjohnlee80/autodb/core/meta"
	"github.com/yongjohnlee80/autodb/core/timeouts"
)

// DefaultMaxRows is the read-result page size unless overridden.
const DefaultMaxRows = 500

// Bounds for stored strings and the outcome-record deadline (raised in
// review: bound SQL/audit/error sizes; keep recording alive after
// caller cancellation).
const (
	// maxAuditSQLBytes bounds the SQL text STORED in an audit or history
	// record. It is deliberately NOT the execution cap: letting a bigger
	// statement run is not a reason to store more of every statement
	// (design doc G4 — "audit-side bounding stays separate").
	//
	// The consequence is worth stating plainly rather than leaving to be
	// discovered: while the two limits were both 8 KiB the stored script was
	// necessarily the whole statement, and now it is not. A statement between
	// this bound and the execution cap is recorded as a bounded PREFIX. What
	// the audit trail still guarantees is that nothing ran unrecorded — every
	// execution has a durable attempt record — not that the record reproduces
	// the statement in full.
	maxAuditSQLBytes = 8 * 1024
	maxErrorBytes    = 2 * 1024
	recordTimeout    = timeouts.Record
)

// Session defaults, matching the config package's.
const (
	DefaultMaxSessionsPerUser = 8
	DefaultMaxSessionsGlobal  = 256
	DefaultSessionIdleTimeout = timeouts.SessionIdle

	// Target-pool and transaction defaults: core/timeouts owns the values,
	// so an engine built without options is bounded exactly as a defaulted
	// daemon is.
	DefaultPoolMaxConnIdleTime  = timeouts.BackendIdle
	DefaultPoolMaxConnLifetime  = timeouts.BackendLifetime
	DefaultIdleInTxTimeout      = timeouts.IdleInTransaction
	DefaultMaxTxDuration        = timeouts.MaxTransaction
	DefaultDebugIdleInTxTimeout = timeouts.IdleInTransaction
	DefaultMaxTxDurationCeiling = timeouts.MaxTransactionCeiling
)

// DefaultMaxStatementBytes is the default execution size cap, matching
// config.DefaultMaxStatementBytes. It is a refusal boundary rather than a
// performance knob: an oversized statement is refused BEFORE it runs, so the
// engine never executes a tail it declined to consider. It is not a promise
// that the stored record reproduces the statement — see maxAuditSQLBytes.
const DefaultMaxStatementBytes = 64 * 1024

// Engine is the execution core: one instance per process over one meta
// store + auth service. Callers authenticate with session tokens; identity
// and authority are re-resolved by core/auth on every call.
type Engine struct {
	store *meta.Store
	auth  *auth.Service

	mu    sync.Mutex
	conns map[int64]dao.DataConn
	// exposure lets wire finalizations run concurrently, but serializes each
	// against exposure transitions (exposure_gate.go). Unlike a sync.RWMutex, both
	// of its acquisitions take a context.
	exposure *exposureGate
	// opening reserves a connID while its driver is connecting, so the open
	// happens outside e.mu without two callers racing to publish two pools.
	// beginDraining REVOKES a reservation by deleting it: the open in flight
	// then closes what it built and starts again (target).
	opening map[int64]chan struct{}
	// lifecycle serializes every admin write to pool budgets, pool membership
	// or a connection's drain mark, from its first authoritative read to its
	// last live publication (lifecycleOp). Never taken by a statement.
	lifecycle sync.Mutex
	// hookAfterDrainCheck runs inside target's check→effect window. Test-only
	// (the mandate to inject each competing transition inside that
	// window, rather than run it alongside and hope).
	hookAfterDrainCheck func()
	// hookBeforePublish runs after target's open and before it takes e.mu to
	// publish the result. hookInLifecycleOp runs at a named step inside a
	// lifecycle write, between its store work and its live effect. Test-only
	// race-window controls, like hookAfterDrainCheck.
	hookBeforePublish func(dao.DataConn)
	hookInLifecycleOp func(step string)
	// udfCache is the reader analysis stage's per-connection user-routine set
	// (reader_analysis.go), guarded by udfMu.
	udfMu    sync.Mutex
	udfCache map[int64]*udfSet
	// hookAuditQuery sees each statement an audit search sends, as it is sent.
	// Test-only: a cell asks the store how it would run each one.
	hookAuditQuery dao.Hook
	// hookRawDispatch, when set, observes every SimpleQuery dispatch with the
	// EXACT bytes handed to the wire. Cells use it to prove the gate ran on the
	// same text that was dispatched and that refused buffers dispatch nothing.
	hookRawDispatch func(sqlText string)
	// hookSessionSQL observes SQL operations on a proxied backend with their
	// owner. It is test-only evidence for namespaces PostgreSQL cannot catalog,
	// notably savepoints; client relay and autodb control work stay distinct.
	hookSessionSQL func(sessionSQLOrigin, string)
	// hookBeginProxiedTx injects transaction-establishment failures after a real
	// wire session is pinned. It keeps the raw producer's completed-attempt
	// failure path observable without replacing the pinned transport.
	hookBeginProxiedTx func(context.Context, golibpg.PinnedConn, dao.TxOptions) (dao.ContextTxConn, error)
	// hookWrapPinned, when set, substitutes the value whose ParameterStatusReporter
	// capability OpenWireSessionWith consults (tests: a wrapper without the
	// capability, or with an incomplete set) so row 3.1's fail-closed arms can be
	// observed without a real target that lacks them.
	hookWrapPinned func(golibpg.PinnedConn) any
	// hookAfterTxAdmit runs inside beginTx's admit->publish window, after
	// transaction admission is held and before anything reaches the target.
	// Test-only: it is how the shutdown interleaving is driven deterministically.
	hookAfterTxAdmit func()
	// hookCursorWire substitutes the handle a cursor page runs on, and
	// hookCursorRecord fails a page's outcome write: test-only, so a cell can
	// fail a page at each step without a target that misbehaves.
	hookCursorWire   func(golibpg.PinnedConn) golibpg.PinnedConn
	hookCursorRecord func() error
	// hookBeforeWireAdmit pauses a wire open after its durable exposure read
	// but before its registry reservation. Test-only race-window control.
	hookBeforeWireAdmit func()
	// hookAdmitStep reports each step of a wire login's finalization
	// (admitStep* in wire_session.go) with that step's context, so a cell can
	// stall, panic or race at a named point. Test-only.
	hookAdmitStep func(ctx context.Context, step string)
	// hookStanding answers a wire login's standing re-check in place of the
	// auth service, so a cell can make the store fail. Test-only.
	hookStanding func() (auth.StandingVerdict, error)
	// hookReceiveOffered fires after a receive offer's demand ask has run (tests).
	hookReceiveOffered func(id SessionID)
	// admitFinalize is timeouts.AdmitFinalize; a cell shortens it so a stalled
	// step does not cost the cell ten seconds.
	admitFinalize time.Duration
	// hookAuditFail makes an audit write fail (a bounded one, or the clamp's
	// inside its transaction), so a cell can prove what happens to an
	// obligation whose record did not land. Nil in production.
	hookAuditFail func(action string) error
	// backendReset replaces the reset a closing session runs before its
	// backend may go back to the pool. It is empty in production, where the
	// full plan runs; a test fills it with a plan that is missing one step so
	// the leak that step exists to stop becomes observable. A FIELD rather
	// than a package variable for the same reason as the quiesce bounds
	// below: parallel tests reassigning a shared variable is a data race.
	//
	// ATOMIC because the plan is now read from a goroutine this package does
	// not own: pgxpool calls AfterRelease on its own goroutine, so the hook in
	// dsn.go reads this while the test that installed the plan is still
	// running and may already be clearing it. A plain slice field was a race
	// even though every production write happens once, at construction.
	backendReset atomic.Pointer[[]resetStep]
	// closeQuiesce is how long a close waits for an in-flight statement. It
	// is a FIELD rather than a package variable so a test can shorten it on
	// its own engine: a shared variable that parallel tests reassign is a
	// data race, which is how this one started life.
	closeQuiesce time.Duration
	// txQuiesce is the same bound for the TIMEOUT sweep. A field for the
	// same reason as closeQuiesce: a shared package variable that parallel
	// tests reassign is a data race, which is how the first one started.
	txQuiesce time.Duration
	// Demotion race hooks are nil in production. They let tests place the
	// foreground and janitor on opposite sides of the slot boundary without
	// relying on scheduler timing.
	hookBeforeDemotionQuiesce func()
	hookDemotionOwned         func(teardown bool)
	hookDemotionCloseOwned    func()
	// hookQuiesceJoined fires between a successful join and the teardown
	// claim inside quiesce — the exact window a foreground statement can
	// claim the slot first and turn the claim into ErrSessionBusy
	// contention. Nil in production; a test seam only.
	hookQuiesceJoined func()

	history bool
	// ownerEpoch stamps every attempt; see WithOwnerEpoch.
	ownerEpoch string
	// unknowns is the recent unknowns this process produced, for the counts.
	unknowns unknownLog
	// idle is the statement and wire gates an idle shutdown decides under.
	idle    idleGates
	maxRows int
	now     func() time.Time

	// pendingResidentCap holds the registry-scoped memory cap until every
	// option has run. See WithResidentBudget.
	pendingResidentCap int64
	// pendingDefaultPoolMax sizes the default pool once it is built, after
	// every option. See WithDefaultPoolMax.
	pendingDefaultPoolMax int

	// profile is the capability profile admission runs against
	// (per-connection and per-grant profile sources arrive with the
	// session engine; today every surface runs the one profile.
	profile Profile
	// maxStatementBytes is the execution size cap ([exec]
	// max_statement_bytes).
	maxStatementBytes int

	// sessions is the ExecSession registry. It has its own
	// mutex; see session.go for the published lock order.
	sessions *sessionRegistry
	// staged holds the bounds the construction options set. It is the SEED
	// for the published policy and is never read after New returns -- every
	// runtime read goes through currentPolicy, so a reload cannot be shadowed
	// by a field somebody read directly out of the Engine.
	staged enginePolicy
	// policy is the live, reloadable set. Atomic because the janitor reads it
	// on one goroutine while an operator may be replacing it on another.
	policy atomic.Pointer[enginePolicy]
	// policyGuard serialises reloads on this engine.
	policyGuard sync.Mutex
	// janitorSweep is the interval StartJanitor was given, kept so a reload
	// can refuse a deadline shorter than the gap between sweeps. Atomic for
	// the same reason.
	janitorSweep atomic.Int64
	// cancels maps a client's BackendKeyData pair to the session it may
	// cancel. See cancel_registry.go.
	cancels *cancelRegistry

	// reconcile is the outcome reconciler's cross-pass state: per-tx_id
	// exclusion and retry backoff.
	reconcile *reconciler
	// Background work the ENGINE owns — today the checkout-triggered
	// reconciliation. Bound to the engine's own lifetime rather than
	// detached, so Close can stop it and WAIT before closing the pools it
	// uses; a detached goroutine could otherwise reopen a pool that Close
	// had just shut.
	bgCtx    context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup
	// onLog reports problems with no caller to return them to — a failed
	// audit on a teardown path, say. nil discards.
	onLog func(string)

	// Target-pool bounds. Defaults are set in New; a
	// connection row may lower poolMaxConns for itself but never raise it.
	poolMaxConns int
	// pools owns the connection pools: which connection is in which, and each
	// pool's socket ledger (pools.go). It replaces the one instance-wide
	// budget, which couldn't say "these targets share a server, that one has
	// its own". poolMaxConns now sizes only connections outside every pool.
	pools               *poolSet
	poolMaxConnIdleTime time.Duration
	poolMaxConnLifetime time.Duration
}

// Option configures an Engine at New time.
type Option func(*Engine)

// WithHistory toggles script-history recording (config [history].enabled —
// the audit log is always on regardless).
func WithHistory(enabled bool) Option { return func(e *Engine) { e.history = enabled } }

// WithMaxRows overrides the read page size. A nonpositive value is a
// construction-time programming error and panics (the golib fail-fast idiom;
// raised in review — fail loudly, not silently).
func WithMaxRows(n int) Option {
	return func(e *Engine) {
		if n <= 0 {
			panic(fmt.Sprintf("exec.WithMaxRows: page size must be positive, got %d", n))
		}
		e.maxRows = n
	}
}

// WithWaiterQueued is called each time a front-door login joins its pool's line,
// after its arrival has asked for a reclamation (tests). A cell outside this
// package waits on it instead of sleeping and hoping the login got there.
func WithWaiterQueued(fn func()) Option {
	return func(e *Engine) { e.sessions.hookWaiterQueued = func(uint64) { fn() } }
}

// WithWaiterLeft is called when a queued request gives up while still in line
// (its caller cancelled or its wait expired), with the line's depth once it has
// left (tests). A cell outside this package asserts on it that a departed
// client's login left the line before any capacity came back.
func WithWaiterLeft(fn func(depth int)) Option {
	return func(e *Engine) { e.sessions.hookWaiterLeft = fn }
}

// WithReceiveOffered is called when a session has opened its receive offer and
// the demand ask that offer makes has run (tests). A cell outside this package
// waits on it to know a holder was askable, and was judged, before it lets that
// holder's client speak.
func WithReceiveOffered(fn func(id SessionID)) Option {
	return func(e *Engine) { e.hookReceiveOffered = fn }
}

// WithNow injects a clock (tests).
func WithNow(now func() time.Time) Option { return func(e *Engine) { e.now = now } }

// WithProfile sets the engine's capability profile. The
// default is ProfileV1Compat. An unknown profile is not silently corrected to
// the default — it is kept, and every statement is refused by it, because a
// misconfigured surface must fail closed rather than quietly become the
// permissive one.
// WithProfile sets the capability profile NEW connections are created with,
// and the fallback for a row whose profile column is empty.
//
// The default is ProfileSession. It was ProfileV1Compat, which is the
// behaviour that predates profiles and refuses every control statement -- and
// a connection exposed through the front door on it authenticates, opens a
// session, and refuses the client's first statement, because SET is the
// opening move of pgjdbc, psql and every GUI client. v1compat remains
// SELECTABLE and remains what existing rows carry; it is no longer what a new
// connection is born as.
func WithProfile(p Profile) Option { return func(e *Engine) { e.profile = p } }

// WithMaxStatementBytes caps the size of one executable statement
// (`[exec] max_statement_bytes`). A non-positive value keeps the default.
// WithSessionLimits bounds open sessions per user and in total ([exec]
// max_sessions_per_user / max_sessions_global). Non-positive values keep the
// defaults; config validation is what refuses an explicit 0, so a caller
// cannot disable the bound by passing one here either.
func WithSessionLimits(perUser, global int) Option {
	return func(e *Engine) {
		if perUser > 0 && global > 0 {
			e.sessions = newSessionRegistry(perUser, global)
		}
	}
}

// WithDefaultPoolMax sizes the default connection pool until LoadPools reads
// the store's. For an engine that never loads pools (embedded, or a cell), it
// is the budget every pgx connection shares. Below meta.MinPoolConns it is
// ignored, like any budget the ledger would refuse.
func WithDefaultPoolMax(n int) Option {
	return func(e *Engine) { e.pendingDefaultPoolMax = n }
}

// WithResidentBudget bounds the total memory reserved by open wire sessions
// (default 1 GiB).
//
// APPLIED AFTER EVERY OPTION HAS RUN, not here, and that is deliberate:
// WithSessionLimits REPLACES the registry, so a caller who passed the two in
// the other order would have this silently discarded. (was: WithLeaseCap
// beside it; the front-door lease limit is each pool's front-door share.)
func WithResidentBudget(bytes int64) Option {
	return func(e *Engine) {
		if bytes > 0 {
			e.pendingResidentCap = bytes
		}
	}
}

// WithSessionIdleTimeout sets how long a session may sit unused before it is
// reaped. A non-positive value keeps the default.
func WithSessionIdleTimeout(d time.Duration) Option {
	return func(e *Engine) {
		if d > 0 {
			e.staged.sessionIdle = d
		}
	}
}

// WithTxLimits bounds an open transaction: the idle-in-transaction deadline
// and the maximum duration. Non-positive values keep the defaults, because
// these are production-safety bounds and "unset" must never mean "none".
func WithTxLimits(idleInTx, maxTx time.Duration) Option {
	return func(e *Engine) {
		if idleInTx > 0 {
			e.staged.tx.idleInTx = idleInTx
		}
		if maxTx > 0 {
			e.staged.tx.maxTx = maxTx
		}
	}
}

// WithDebugTxLimits sets the longer idle bound for debug-profile connections
// and the install-wide ceiling any per-connection override is capped by.
func WithDebugTxLimits(debugIdle, ceiling time.Duration) Option {
	return func(e *Engine) {
		if debugIdle > 0 {
			e.staged.debugIdle = debugIdle
		}
		if ceiling > 0 {
			e.staged.maxTxCeiling = ceiling
		}
	}
}

// WithPoolLimits bounds each TARGET pool.
//
// maxConns is the install-wide ceiling: a connection row may ask for fewer,
// never more. idle and lifetime retire pooled connections — idle returns
// budget to the target between bursts, lifetime bounds how long a physical
// connection persists at all, which is what lets a server-side change take
// effect without restarting the daemon.
//
// Non-positive values leave the existing bound in place rather than removing
// it: "unbounded" must never be something a caller reaches by passing zero.
// DefaultPoolMaxConns is 2 × cores. Pinned transaction
// connections exhaust a pool sized for statement throughput, because a
// session holding a transaction occupies a physical connection for as long as
// it stays open.
func DefaultPoolMaxConns() int { return 2 * runtime.NumCPU() }

func WithPoolLimits(maxConns int, idle, lifetime time.Duration) Option {
	return func(e *Engine) {
		if maxConns > 0 {
			e.poolMaxConns = maxConns
		}
		if idle > 0 {
			e.poolMaxConnIdleTime = idle
		}
		if lifetime > 0 {
			e.poolMaxConnLifetime = lifetime
		}
	}
}

// WithLogger receives operational problems that have no caller to return to.
func WithLogger(fn func(string)) Option { return func(e *Engine) { e.onLog = fn } }

func WithMaxStatementBytes(n int) Option {
	return func(e *Engine) {
		if n > 0 {
			e.maxStatementBytes = n
		}
	}
}

// New builds the Engine.
func New(store *meta.Store, authSvc *auth.Service, opts ...Option) *Engine {
	e := &Engine{
		store: store, auth: authSvc,
		conns:   map[int64]dao.DataConn{},
		opening: map[int64]chan struct{}{},
		history: true, maxRows: DefaultMaxRows, now: time.Now,
		profile: ProfileSession, maxStatementBytes: DefaultMaxStatementBytes,
		sessions:      newSessionRegistry(DefaultMaxSessionsPerUser, DefaultMaxSessionsGlobal),
		exposure:      newExposureGate(),
		admitFinalize: timeouts.AdmitFinalize,
		staged: enginePolicy{
			sessionIdle:  DefaultSessionIdleTimeout,
			tx:           defaultTxLimits(),
			debugIdle:    DefaultDebugIdleInTxTimeout,
			maxTxCeiling: DefaultMaxTxDurationCeiling,
		},
		poolMaxConns: DefaultPoolMaxConns(), closeQuiesce: closeQuiesceTimeout, txQuiesce: quiesceTimeout, poolMaxConnIdleTime: DefaultPoolMaxConnIdleTime,
		poolMaxConnLifetime: DefaultPoolMaxConnLifetime,
		reconcile:           newReconciler(),
		cancels:             newCancelRegistry(),
	}
	e.bgCtx, e.bgCancel = context.WithCancel(context.Background())
	for _, o := range opts {
		o(e)
	}
	if e.ownerEpoch == "" {
		// Never empty: an empty owner is what a row from before 000003 carries,
		// and recovery settles those. See WithOwnerEpoch.
		e.ownerEpoch = newAttemptID()
	}
	// Stamped LAST for the same reason as the caps below: WithSessionLimits
	// builds a fresh registry, so a reclaimer installed before it would be
	// silently dropped and demand reclamation would never fire.
	e.sessions.onDemand = e.demandReclaim
	// The pools are built after the options, because exec.pool_max_conns
	// (WithPoolLimits) sizes connections outside every pool, and handed to the
	// registry here for the same reason as onDemand above.
	e.pools = newPoolSet(e.poolMaxConns)
	e.sessions.pools = e.pools
	if n := e.pendingDefaultPoolMax; n > 0 {
		_ = e.pools.setPool(&meta.ConnectionPool{ID: meta.DefaultPoolID, Name: "default", MaxConns: int64(n)})
	}
	// The registry-scoped memory cap is stamped LAST, because
	// WithSessionLimits builds a fresh registry and would otherwise drop it.
	if e.pendingResidentCap > 0 {
		e.sessions.residentCap = e.pendingResidentCap
	}
	// Generation ZERO is the configured policy: the one the daemon was started
	// with, before any operator has reloaded anything. A durable override, when
	// there is one, arrives later through LoadDurablePolicy and carries its own
	// generation.
	published := e.staged
	e.policy.Store(&published)
	return e
}

// currentPolicy is the ONLY way the running engine reads its bounds.
//
// Never nil: New publishes before returning, so every Engine that exists has a
// policy. A nil check here would be a check for a state that cannot occur, and
// the zero value it would have to fall back to is an unbounded transaction.
func (e *Engine) currentPolicy() *enginePolicy { return e.policy.Load() }

// janitorEvery reports the sweep interval, or zero before StartJanitor runs.
func (e *Engine) janitorEvery() time.Duration { return time.Duration(e.janitorSweep.Load()) }

// Close releases every cached target connection.
func (e *Engine) Close() error {
	// Engine-owned background work first: stop it and WAIT. It uses the
	// pools this function is about to close, so leaving it running would
	// race a checkout against a pool teardown — and a checkout that wins
	// REOPENS the pool that was just closed.
	e.bgCancel()
	// THE LINE CLOSES WHEN SHUTDOWN BEGINS, NOT WHEN IT FINISHES. The outcome
	// says the instance is shutting down, and it is: from this instant. Closing
	// it after the wait below would leave requests joining a line, and being
	// admitted from it, for however long a background worker takes to stop --
	// onto pools this function is about to close.
	if e.sessions != nil {
		e.sessions.closeLine()
	}
	e.bgWG.Wait()
	// Then sessions, for the same reason conn.delete closes them first: a
	// pool closed under a live session is the undefined behaviour the design
	// closes.
	e.CloseAllSessions(context.Background(), "engine-shutdown")
	e.mu.Lock()
	defer e.mu.Unlock()
	var errs []error
	for id, c := range e.conns {
		// Bounded, because a pool Close waits for every acquired connection
		// and a transaction still pinned would block it forever. Sessions
		// were closed above, so this should return immediately — and if it
		// does not, saying so beats a daemon that never exits and gives an
		// operator nothing to look at.
		done := make(chan error, 1)
		go func(c dao.DataConn) { done <- c.Close() }(c)
		select {
		case err := <-done:
			if err != nil {
				errs = append(errs, fmt.Errorf("conn %d: %w", id, err))
			}
		case <-time.After(closeTimeout):
			errs = append(errs, fmt.Errorf("conn %d: pool close timed out after %s — a transaction "+
				"is still holding a connection", id, closeTimeout))
		}
		delete(e.conns, id)
	}
	return errors.Join(errs...)
}

// closeTimeout bounds one pool's close during engine shutdown.
const closeTimeout = timeouts.EngineClose

// Result is one execution's outcome.
type Result struct {
	Verb  string
	Class Class

	// Read results: column names + up to the page size of rows; More
	// reports truncation (cursor protocol is M5's concern).
	Columns []string
	Rows    [][]any
	More    bool

	// Write/DDL results.
	Affected int64

	Duration time.Duration
}

func classToAction(c Class) auth.Action {
	switch c {
	case ClassRead:
		return auth.ActionRead
	case ClassWrite:
		return auth.ActionWrite
	case ClassControl:
		// Stateful controls re-enter run on token-backed sessions. PostgreSQL
		// permits LOCK TABLE inside a read-only transaction, so this floor is
		// the boundary that stops a reader taking production locks. The wire
		// stateful route bypasses run and owns the equivalent check in
		// wireControl.
		return auth.ActionDDL
	default:
		return auth.ActionDDL
	}
}

// Execute runs one statement through the full path: resolve token →
// classify → authorize → guard → run → record. Reads return a page of rows
// (Result.More reports truncation); writes/DDL return Result.Affected.
func (e *Engine) Execute(ctx context.Context, token string, connID int64, sqlText, ip string) (*Result, error) {
	return e.run(ctx, token, connID, sqlText, ip, nil, nil, "")
}

// ExecuteStream runs a read statement, invoking onRow for every row instead
// of paging (Result.Rows stays nil). Writes/DDL behave exactly like Execute.
func (e *Engine) ExecuteStream(ctx context.Context, token string, connID int64, sqlText, ip string, onRow func(row []any) error) (*Result, error) {
	if onRow == nil {
		return nil, errors.New("exec: ExecuteStream requires an onRow callback")
	}
	return e.run(ctx, token, connID, sqlText, ip, onRow, nil, "")
}

// run is the one execution pipeline. pinned is the session's transaction when
// one is open and nil otherwise — the ONLY difference a transaction makes is
// where the statement lands. Classification, admission, authorization, the
// guard and the audit are identical either way, because a session changes
// where a statement runs and never whether it is allowed to.
func (e *Engine) run(ctx context.Context, token string, connID int64, sqlText, ip string, onRow func([]any) error, pinned dao.TxConn, txID string) (*Result, error) {
	// The statement gate: an idle shutdown's decision counts this statement
	// from here until it returns, its terminal recorded (idle_shutdown.go).
	leave, err := e.enterStatement()
	if err != nil {
		return nil, err
	}
	defer leave()
	// Provenance first: an invalid token gets no classification, no
	// existence information, and a user-0 audit trail.
	ident, err := e.auth.ValidateToken(ctx, token)
	if err != nil {
		if aerr := e.auth.Audit(ctx, 0, ip, "exec_rejected",
			fmt.Sprintf("conn %d: %v", connID, err)); aerr != nil {
			return nil, aerr
		}
		return nil, err
	}

	// Minimum-grant check BEFORE the connection row is fetched or the
	// statement classified: an ungranted authenticated user must not learn
	// whether a connection exists or which engine it runs (found in
	// review). Read is the floor for any execution.
	if _, err := e.auth.Authorize(ctx, token, connID, auth.ActionRead); err != nil {
		return nil, e.reject(ctx, ident, connID, ip, sqlText, err)
	}

	connRow, err := e.store.Connections.OnCtx(ctx).With(meta.ConnID, connID).Get()
	if errors.Is(err, dao.ErrNoRows) {
		return nil, e.reject(ctx, ident, connID, ip, sqlText, auth.ErrDenied)
	}
	if err != nil {
		return nil, err
	}

	// Reject oversized scripts BEFORE classification or execution: the
	// audit/history record must equal exactly what ran — never execute an
	// unaudited tail.
	admitErr, opErr := e.runSizeAdmission(admission.PhysPooled, sqlText)
	if opErr != nil {
		return nil, opErr
	}
	if admitErr != nil {
		return nil, e.reject(ctx, ident, connID, ip, sqlText, admitErr)
	}

	stmt, err := classifyFor(sqlText, connRow.Engine)
	if err != nil {
		return nil, e.reject(ctx, ident, connID, ip, sqlText, err)
	}
	// ADMISSION, in the legacy order. The chain is SPLIT at the drive's
	// I/O boundary, because that is where the legacy order put it: the
	// intake bound and the capability profile run BEFORE the actual-class
	// authorization (an unsupported statement must answer with the
	// PROFILE's refusal even from a caller without the class grant), and
	// the reader analysis and WHERE guard run AFTER the unit's policy is
	// resolved (the reader stage needs the fresh read-only verdict).
	preErr, opErr := e.runPrePolicyAdmission(ctx,
		admissionInputs{connRow: connRow, phys: admission.PhysPooled, pinnedSet: pinned != nil},
		stmt, sqlText)
	if opErr != nil {
		return nil, opErr
	}
	if preErr != nil {
		return nil, e.reject(ctx, ident, connID, ip, sqlText, preErr)
	}

	// Full authorization for the statement's actual class — the token-level
	// grant lookup, which stays DRIVE-side: it is engine I/O against the
	// caller's grants, not a policy snapshot check. A denial must NOT
	// discard the caller's identity — the rejection audits under the real
	// user.
	authorized, err := e.auth.Authorize(ctx, token, connID, classToAction(stmt.Class))
	if err != nil {
		return nil, e.reject(ctx, ident, connID, ip, sqlText, err)
	}
	// The unit's policy, resolved fresh here as it is at every other unit.
	unitPol, uperr := e.tokenUnitPolicy(ctx, token, connID)
	if uperr != nil {
		return nil, e.reject(ctx, ident, connID, ip, sqlText, uperr)
	}
	ident = authorized

	// The policy-dependent stages, through the same declared machinery.
	postErr, opErr := e.runPostPolicyAdmission(ctx,
		admissionInputs{connRow: connRow, phys: admission.PhysPooled, pinnedSet: pinned != nil},
		unitPol, stmt, sqlText)
	if opErr != nil {
		return nil, opErr
	}
	if postErr != nil {
		return nil, e.reject(ctx, ident, connID, ip, sqlText, postErr)
	}

	var target dao.DataConn
	if pinned == nil {
		target, err = e.target(ctx, connID, connRow)
		if err != nil {
			if aerr := e.auth.AuditConn(ctx, connID, ident.UserID(), ip, "exec_conn_failed",
				fmt.Sprintf("conn %d: %v", connID, err)); aerr != nil {
				return nil, aerr
			}
			return nil, err
		}
	}

	// Durable attempt record BEFORE the target runs: a crash, timeout, or
	// cancellation mid-statement must still leave evidence that this user
	// ran this script.
	attemptID, err := e.recordAttempt(ctx, ident, connRow.ID, ip, sqlText, txID)
	if err != nil {
		return nil, err
	}

	// THE AUTOCOMMIT READ-ONLY WRAP (F3a). See wrapReadOnly.
	if pinned == nil && unitPol.ReadOnly {
		wrapped, release, werr := e.wrapReadOnly(ctx, target, ident, connID, ip, sqlText,
			unitPol, admission.PhysPooled)
		if werr != nil {
			return nil, e.rejectRecordedAttempt(ctx, ident, connID, ip, sqlText, attemptID, werr)
		}
		if release != nil {
			defer release()
		}
		if wrapped != nil {
			pinned = wrapped
		}
	}
	res := &Result{Verb: stmt.Verb, Class: stmt.Class}
	start := e.now()
	var runErr error
	var rowCount int64
	switch {
	case pinned != nil && stmt.Class == ClassRead:
		// On a pinned transaction the grammar was verified once at BEGIN
		// so the per-statement verify-transaction MySQL needs
		// on the pool would be both redundant and wrong — it would open a
		// nested transaction inside the session's.
		rowCount, runErr = e.queryOn(ctx, pinned, sqlText, res, onRow)
	case pinned != nil:
		runErr = e.execOn(ctx, pinned, sqlText, res)
		rowCount = res.Affected
	case stmt.Class == ClassRead:
		rowCount, runErr = e.runQuery(ctx, target, connRow.Engine, sqlText, res, onRow)
	default:
		runErr = e.runExec(ctx, target, connRow.Engine, sqlText, res)
		rowCount = res.Affected
	}
	res.Duration = e.now().Sub(start)

	// Outcome append runs on an internal bounded context so a cancelled
	// caller context cannot suppress the record; a history failure is
	// surfaced but never erases the durable attempt audit.
	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if err := e.recordOutcome(recCtx, ident, connRow.ID, ip, attemptID, res.Duration, rowCount, runErr, txID); err != nil {
		return nil, err
	}
	if runErr != nil {
		return nil, fmt.Errorf("exec: statement failed: %w", runErr)
	}
	if stmt.Class == ClassDDL {
		e.invalidateRoutines(connID) // a routine may have been defined or dropped
	}
	return res, nil
}

// reject audits a refused execution attempt and returns the refusal.
//
// On its own bounded context, detached from the caller's, as every outcome is:
// a refusal that has been DECIDED is recorded, whatever the caller did next. On
// the caller's context a cancellation arriving between the decision and the
// write would suppress it, and the refusal would leave no trace.
func (e *Engine) reject(ctx context.Context, ident auth.Identity, connID int64, ip, sqlText string, cause error) error {
	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	detail := fmt.Sprintf("conn %d: %v: %s", connID, cause, truncate(sqlText, maxAuditSQLBytes))
	if err := e.auth.AuditRecordCtx(recCtx, auth.AuditRecord{UserID: ident.UserID(), IP: ip,
		Action: "exec_rejected", Detail: detail, ConnID: connID}); err != nil {
		return err
	}
	return cause
}

// rejectRecordedAttempt records the terminal refusal and advances the history
// row atomically.
//
// The disposition is `refused`; the status stays `error`, which is what every
// reader before dispositions saw for a refusal (the statement did not execute,
// and the exec_rejected action told the two apart). The terminal goes through
// settleTx, so a repeated refusal is a no-op and a refusal of an attempt that
// already ended another way is a conflict — reported beside the refusal, which
// is still the caller's answer.
func (e *Engine) rejectRecordedAttempt(ctx context.Context, ident auth.Identity, connID int64, ip, sqlText string, att Attempt, cause error) error {
	recCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	errText := truncate(cause.Error(), maxErrorBytes)
	detail := fmt.Sprintf("conn %d: %v: %s", connID, cause, truncate(sqlText, maxAuditSQLBytes))
	var conflict error
	if err := dao.RunTx(recCtx, func(tx *dao.Transaction) error {
		if e.history && att.HistID != 0 {
			settled, serr := e.settleTx(tx, ident.UserID(), ip, connID, att, meta.DispositionRefused,
				map[meta.HistoryField]any{meta.HistStatus: StatusError, meta.HistError: errText})
			if errors.Is(serr, ErrDispositionConflict) {
				conflict = serr
				return nil // commit: the conflict's own audit row is in tx
			}
			if serr != nil {
				return serr
			}
			if !settled {
				return nil // an identical repeat: its audit row is already there
			}
		}
		return e.auth.AuditTxRecord(tx, auth.AuditRecord{UserID: ident.UserID(), IP: ip,
			Action: "exec_rejected", Detail: detail, AttemptID: att.ID, ConnID: connID})
	}); err != nil {
		return err
	}
	if conflict != nil {
		return fmt.Errorf("%w (and recording it: %w)", cause, conflict)
	}
	return cause
}

// recordAttempt writes the pre-execution audit row and, when history is on,
// the pending history row; it returns that row's id (0 when history is off).
func (e *Engine) recordAttempt(ctx context.Context, ident auth.Identity, connID int64, ip, sqlText, txID string) (Attempt, error) {
	return e.recordAttemptTagged(ctx, nil, ident, connID, ip, sqlText, txID, "")
}

// recordAttemptTagged is recordAttempt with a session tag appended to the audit
// detail — "session <id> app <label>" for wire units (matrix claim
// 3.1:application_name#session-audit), empty for token units.
func (e *Engine) recordAttemptTagged(ctx context.Context, s *session, ident auth.Identity, connID int64, ip, sqlText, txID, tag string) (Attempt, error) {
	// The session's own record of what it is doing, kept here because this is
	// the single point every attempted statement passes through. nil on the
	// sessionless token path.
	if s != nil {
		s.noteStatement(sqlText)
	}
	script := truncate(sqlText, maxAuditSQLBytes)
	// The identity is minted HERE, the one point every attempted statement
	// passes through, and nowhere else: this is the dispatch decision.
	att := Attempt{ID: newAttemptID()}
	err := dao.RunTx(ctx, func(tx *dao.Transaction) error {
		if err := e.auth.AuditTxRecord(tx, auth.AuditRecord{UserID: ident.UserID(), IP: ip,
			Action: "exec", Detail: fmt.Sprintf("conn %d: %s%s", connID, script, auditTagSuffix(tag)),
			TxID: txID, AttemptID: att.ID, ConnID: connID}); err != nil {
			return err
		}
		if !e.history {
			return nil
		}
		var terr error
		att.HistID, terr = e.store.History.On(tx).
			Set(meta.HistUserID, ident.UserID()).Set(meta.HistConnID, connID).
			Set(meta.HistIP, ip).Set(meta.HistScript, script).
			Set(meta.HistStartedAt, e.now().Unix()).
			Set(meta.HistDurationMS, int64(0)).Set(meta.HistRowCount, int64(0)).
			Set(meta.HistStatus, StatusRunning).Set(meta.HistError, "").
			Set(meta.HistTxID, txID).
			Set(meta.HistAttemptID, att.ID).Set(meta.HistAttemptOwner, e.ownerEpoch).
			Insert()
		if terr != nil {
			return fmt.Errorf("exec: recording attempt: %w", terr)
		}
		return nil
	})
	return att, err
}

// recordOutcome appends the result audit row and advances the pending history
// row to what is KNOWN now.
//
// The old version wrote `status = "ok"` for every statement that did not
// error. Inside a transaction that is a claim the engine cannot support: the
// statement ran, but whether its effect survives is decided later, by the
// COMMIT, and possibly by a different process after a crash. It is
// ok-pending-commit until the boundary says otherwise, and the
// transaction's terminal is what resolves it — see resolveHistory.
func (e *Engine) recordOutcome(ctx context.Context, ident auth.Identity, connID int64, ip string, att Attempt, dur time.Duration, rows int64, runErr error, txID string) error {
	status, errText := StatusOK, ""
	switch {
	case runErr != nil:
		status, errText = StatusError, truncate(runErr.Error(), maxErrorBytes)
	case txID != "":
		status = StatusPendingCommit
	}
	return e.writeOutcome(ctx, ident, connID, ip, att, dur, rows, status, errText, txID)
}

// writeOutcome records an attempt's outcome under an explicit status. The raw
// wire producer uses it to record a statement that RAN and was then discarded
// by the target's implicit-transaction rollback as StatusRolledBack — neither
// ok (its effect is gone) nor error (it did not fail).
func (e *Engine) writeOutcome(ctx context.Context, ident auth.Identity, connID int64, ip string, att Attempt, dur time.Duration, rows int64, status HistStatus, errText, txID string) error {
	return e.writeOutcomeTagged(ctx, ident, connID, ip, att, dur, rows, status, errText, txID, "")
}

// writeOutcomeTagged is writeOutcome with the session tag on the audit line.
func (e *Engine) writeOutcomeTagged(ctx context.Context, ident auth.Identity, connID int64, ip string, att Attempt, dur time.Duration, rows int64, status HistStatus, errText, txID, tag string) error {
	return e.writeOutcomeSuspended(ctx, ident, connID, ip, att, dur, rows, status, errText, txID, tag, false)
}

// writeOutcomeSuspended is writeOutcomeTagged plus the SUSPENSION axis.
//
// Separate from status, because they answer different questions: status says
// what became of the EFFECT, this says whether the statement finished. A
// suspended INSERT ... RETURNING inside a transaction is both suspended and
// pending commit, and one token cannot carry both.
//
// The default is false through writeOutcomeTagged, which is correct for every
// caller that cannot suspend: only an Execute with a row limit can, and a
// simple Query or a completing Execute is finished by definition.
func (e *Engine) writeOutcomeSuspended(ctx context.Context, ident auth.Identity, connID int64, ip string, att Attempt, dur time.Duration, rows int64, status HistStatus, errText, txID, tag string, suspended bool) error {
	// Completion is observed for every status but outcome_unresolvable, which
	// the extended path writes only when it saw no CommandComplete. The
	// simple-query path knows per statement and says so: writeOutcomeObserved.
	return e.writeOutcomeObserved(ctx, ident, connID, ip, att, dur, rows, status, errText, txID, tag, suspended,
		status != StatusUnresolvable)
}

// writeOutcomeObserved is writeOutcomeSuspended told whether the attempt's
// completion was observed — see dispositionFor.
func (e *Engine) writeOutcomeObserved(ctx context.Context, ident auth.Identity, connID int64, ip string, att Attempt, dur time.Duration, rows int64, status HistStatus, errText, txID, tag string, suspended, completionObserved bool) error {
	disp, err := dispositionFor(status, completionObserved)
	if err != nil {
		return err
	}
	var conflict error
	settledHere := !e.history || att.HistID == 0
	if err := dao.RunTx(ctx, func(tx *dao.Transaction) error {
		// The history row FIRST: it decides whether this is the terminal at
		// all. Only the write that made the attempt terminal gets an
		// exec_result, so a retried terminal adds no second one.
		if e.history && att.HistID != 0 {
			settled, serr := e.settleTx(tx, ident.UserID(), ip, connID, att, disp, map[meta.HistoryField]any{
				meta.HistDurationMS: dur.Milliseconds(), meta.HistRowCount: rows,
				meta.HistStatus: status, meta.HistError: errText,
				meta.HistSuspended: boolToFlag(suspended),
			})
			if errors.Is(serr, ErrDispositionConflict) {
				conflict = serr
				return nil // commit: the conflict's own audit row is in tx
			}
			if serr != nil {
				return serr
			}
			if !settled {
				return nil
			}
			settledHere = true
		}
		// SUSPENDED APPEARS IN THE AUDIT LINE TOO, not only in the history
		// row. The two surfaces answer the same question for different
		// readers, and an audit line that said `ok` for a page while the
		// history row knew better would be the original defect with one extra
		// place to look.
		return e.auth.AuditTxRecord(tx, auth.AuditRecord{UserID: ident.UserID(), IP: ip,
			Action: "exec_result",
			Detail: fmt.Sprintf("conn %d (%s%s, %d row(s), %dms)%s%s", connID, status,
				suspendedSuffix(suspended), rows, dur.Milliseconds(),
				errSuffix(errText), auditTagSuffix(tag)),
			TxID: txID, AttemptID: att.ID, ConnID: connID})
	}); err != nil {
		return err
	}
	if disp == meta.DispositionUnknown && settledHere && e.history {
		// The unobserved tail: its end was never seen. As loud as a dead
		// owner's, and counted with them.
		e.unknowns.note(att.ID)
		e.logf("WARNING: statement attempt %s settled as unknown — %s", att.ID, errText)
	}
	return conflict
}

// boolToFlag is the 0/1 house representation for a boolean column.
func boolToFlag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// suspendedSuffix marks a page in the audit line. Empty for everything that
// finished, so no existing line changes shape.
func suspendedSuffix(suspended bool) string {
	if suspended {
		return " suspended"
	}
	return ""
}

func errSuffix(errText string) string {
	if errText == "" {
		return ""
	}
	return ": " + errText
}

// truncate bounds a stored string, marking any elision (raised in
// review: bound SQL/audit/error sizes).
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("… [truncated, %d bytes total]", len(s))
}

// runQuery executes a read and fills Columns plus either a bounded page
// (maxRows, More on truncation) or the onRow stream.
//
// Per-physical-session grammar guarantees differ by engine:
// postgres verifies every physical connection at establish time via the
// pgxpool PrepareConn hook (pgPrepareConnVerify), so statements run in
// plain autocommit — which keeps transaction-prohibited DDL executable;
// mysql has no per-connect seam in database/sql, so each statement runs
// inside a transaction (one pinned session) verified by its dialect
// first; sqlite's grammar is fixed.
func (e *Engine) runQuery(ctx context.Context, target dao.DataConn, engineName engine.Name, sqlText string, res *Result, onRow func([]any) error) (int64, error) {
	v, perStatement := dialectFor(engineName).(PerStatementGrammarVerifier)
	if !perStatement {
		// This target's grammar is established once — at connect, or by not
		// being changeable at all — so the statement runs in plain autocommit.
		// That is not only cheaper: it is what keeps transaction-prohibited
		// DDL executable.
		return e.queryOn(ctx, target, sqlText, res, onRow)
	}
	tx, err := target.Begin(ctx)
	if err != nil {
		return 0, err
	}
	if err := v.VerifyStatementGrammar(ctx, tx); err != nil {
		_ = tx.Rollback()
		return 0, err
	}
	n, qerr := e.queryOn(ctx, tx, sqlText, res, onRow)
	if qerr != nil {
		_ = tx.Rollback()
		return n, qerr
	}
	return n, tx.Commit()
}

// queryOn runs the read on q (a pool for sqlite, a pinned TxConn otherwise)
// and fully consumes the rows before returning.
func (e *Engine) queryOn(ctx context.Context, q dao.Querier, sqlText string, res *Result, onRow func([]any) error) (int64, error) {
	rows, err := q.QueryContext(ctx, sqlText)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	cols, err := dao.Columns(rows)
	if err != nil {
		return 0, err
	}
	res.Columns = cols

	var count int64
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return count, err
		}
		if onRow != nil {
			count++
			if err := onRow(vals); err != nil {
				return count, err
			}
			continue
		}
		if len(res.Rows) == e.maxRows {
			// The sentinel row proves truncation but was not delivered, so
			// it is not counted.
			res.More = true
			break
		}
		count++
		res.Rows = append(res.Rows, vals)
	}
	return count, rows.Err()
}

// runExec executes a write/DDL statement, with the same per-engine session
// guarantees as runQuery. Postgres runs in autocommit (checkout-verified
// connections) so VACUUM / CREATE DATABASE / CONCURRENTLY forms work; MySQL
// pins a verified transaction — none of the accepted verbs are
// transaction-prohibited there, and DDL's implicit commit makes the trailing
// COMMIT a harmless no-op.
func (e *Engine) runExec(ctx context.Context, target dao.DataConn, engineName engine.Name, sqlText string, res *Result) error {
	v, perStatement := dialectFor(engineName).(PerStatementGrammarVerifier)
	if !perStatement {
		return e.execOn(ctx, target, sqlText, res)
	}
	tx, err := target.Begin(ctx)
	if err != nil {
		return err
	}
	if err := v.VerifyStatementGrammar(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := e.execOn(ctx, tx, sqlText, res); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// execOn runs the statement on x (pool or pinned TxConn).
func (e *Engine) execOn(ctx context.Context, x dao.Execer, sqlText string, res *Result) error {
	r, err := x.ExecContext(ctx, sqlText)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err == nil {
		res.Affected = n
	}
	return nil
}

// auditTagSuffix renders a session tag for an audit line, or nothing.
func auditTagSuffix(tag string) string {
	if tag == "" {
		return ""
	}
	return " [" + tag + "]"
}

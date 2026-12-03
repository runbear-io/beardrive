package webapp

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MetaStore is the hub's metadata persistence, split into one typed repository
// per entity. It holds ONLY the control plane — accounts, tokens, projects,
// orgs, invites, shares, devices. File content and the append-only journals
// live in the object store and never touch this; ephemeral state (one-time
// login and device codes, rate-limit buckets) stays in memory.
//
// A deployment chooses the backend: `file` (JSON on disk, the zero-dependency
// default) or `sql` (SQLite locally, Postgres/Supabase in production). The
// service structs (BuiltinAuth, OrgDB, …) keep their in-memory maps, mutexes,
// and business logic and persist each change through these repos — so reads
// stay in memory and writes are a single record apiece, which every backend
// implements as one real row.
type MetaStore interface {
	Accounts() AccountRepo
	Projects() ProjectRepo
	Orgs() OrgRepo
	Shares() ShareRepo
	MCP() MCPRepo
	Devices() DeviceRepo
	Reads() ReadRepo
	SessionReads() SessionReadRepo
	Pending() PendingRepo
	Apps() AppRepo
	Close() error
}

/*
PendingGrant is one piece of short-lived, single-use sign-in state: a

	pending `bdrive login`, an OAuth state nonce, an MCP consent code.

	Payload is OPAQUE to the store. Those three have nothing in common except a
	key, a deadline and single use, so encoding what each holds here would put
	several owners' shapes into one schema and buy nothing; each owner marshals
	its own.
*/
type PendingGrant struct {
	Kind    string // who owns it: "cli", "oauth-state", "mcp-code"
	Key     string // unique within the kind
	Payload []byte
	Expires time.Time
}

/*
PendingRepo persists those grants.

	This exists because every flow that uses them spans MORE THAN ONE REQUEST —
	`bdrive login` is mint, approve, poll; an OAuth sign-in is redirect and
	callback — and until now each hop had to land on the same PROCESS, because
	the state was a map inside it. That is a coin flip per hop behind two
	instances, and it is the real blocker on raising max_instance_count, not
	the journal (docs/hub-load-prd.md Phase 3).

	Expiry is enforced on READ, not by a sweeper: an expired grant must be
	refused whether or not anything has pruned lately. Prune only reclaims
	space.
*/
type PendingRepo interface {
	Put(g PendingGrant) error
	// Get reads without consuming — the device-flow poll reads the same grant
	// until a human approves it.
	Get(kind, key string) (PendingGrant, bool, error)
	// Take reads and deletes as ONE step. Single use has to be atomic, or two
	// pollers win the same code.
	Take(kind, key string) (PendingGrant, bool, error)
	Delete(kind, key string) error
	Prune(now time.Time) error
}

// AccountRepo persists accounts, device tokens, and the (singleton) signup
// policy. Load returns everything at open; every other method is one record.
type AccountRepo interface {
	Load() (users []*authUser, tokens []authToken, policy *authPolicy, err error)
	PutAccount(u *authUser) error
	DeleteAccount(id string) error
	PutToken(t authToken) error
	DeleteToken(hash string) error
	PutPolicy(p authPolicy) error
}

type ProjectRepo interface {
	Load() ([]Project, error)
	Put(p Project) error
	Delete(id string) error
}

type OrgRepo interface {
	Load() (orgs []Org, invites []OrgInvite, err error)
	PutOrg(o Org) error
	DeleteOrg(id string) error
	PutInvite(i OrgInvite) error
	DeleteInvite(token string) error
}

// AppRepo persists apps — org-owned principals for servers — and their keys.
// A key is stored as its digest; the plaintext exists once, in the answer
// that minted it.
type AppRepo interface {
	Load() ([]App, []AppKey, error)
	PutApp(a App) error
	DeleteApp(id string) error // and its keys
	PutKey(k AppKey) error
	// TouchKey records a key's last use only while the key still exists: a
	// use that races a revocation must not write the key back.
	TouchKey(id string, at time.Time) error
	DeleteKey(id string) error
}

type ShareRepo interface {
	Load() ([]Share, error)
	Put(s Share) error
	Delete(token string) error
}

// MCPRepo persists the two rows the MCP door needs: OAuth clients that
// registered themselves (RFC 7591 dynamic registration — an MCP client
// arrives knowing nothing about this hub, so the hub has to hand it an
// identity) and the grants those clients hold.
//
// Both in one repo because neither is useful without the other and MetaStore
// is an interface every backend must implement in full: two methods for one
// feature is two migrations for every future backend.
type MCPRepo interface {
	LoadGrants() ([]MCPGrant, error)
	PutGrant(g MCPGrant) error
	DeleteGrant(id string) error
	LoadClients() ([]MCPClient, error)
	PutClient(c MCPClient) error
}

type DeviceRepo interface {
	Load() ([]DeviceInfo, error)
	Put(d DeviceInfo) error
	// Delete removes one account's row for one device id. Rows are keyed by
	// (account, id), and this is how an offboarded account's hub-wide claim on
	// a machine is released — see DeviceRegistry.Release.
	Delete(user, id string) error
}

// ReadRepo persists read-telemetry buckets (see ReadStat). Unlike the other
// repos it is batch-oriented: reads are telemetry, and the ledger flushes many
// dirty buckets at once — one file rewrite / one SQL transaction per flush,
// not one write per bucket.
type ReadRepo interface {
	Load() ([]ReadStat, error)
	PutBatch(stats []ReadStat) error // upsert by (project, path, day, kind, actor)
	DeleteBatch(keys []ReadStatKey) error
}

// ---- atomic multi-process operations (optional) -------------------------
//
// A hub is more than one process, and each holds its own in-memory registry.
// A check made against that copy ("is this the last owner?", "is this name
// free?", "does this link still exist?") can be stale by the time the write
// lands, so the invariants below are re-checked by the STORE, inside the same
// transaction (SQL) or flock (file) as the write. They are optional
// capabilities rather than interface methods so a read-only or wrapping repo
// (the desktop's project list, test doubles that embed an interface) keeps
// compiling and keeps the single-process behaviour it always had.

var (
	// ErrLastOwner refuses a write that would leave an org with no owner.
	ErrLastOwner = errors.New("an organization must keep at least one owner")
	// ErrShareNotFound refuses re-dating a share link that no longer exists.
	ErrShareNotFound = errors.New("no such share link")
)

// ownerGuardedOrgRepo writes one membership row (role "" removes it) and
// refuses with ErrLastOwner when the row is an owner today and the write would
// leave the org with none — counted from the store, under the write's lock.
type ownerGuardedOrgRepo interface {
	PutMemberGuarded(org, email, role string, joined time.Time) error
}

// orgCreator inserts o unless an org with its id already exists.
type orgCreator interface {
	CreateOrgIfAbsent(o Org) (created bool, err error)
}

// projectCreator inserts a new project unless its (org, name) is taken, and
// answers the id that holds the name either way.
type projectCreator interface {
	CreateProjectIfAbsent(p Project) (id string, created bool, err error)
}

// shareExpiryUpdater re-dates an existing share and fails ErrShareNotFound
// for one that is gone — never an upsert that writes a revoked link back.
type shareExpiryUpdater interface {
	UpdateExpiry(token string, expires time.Time) error
}

// readAdder is the additive flush: each delta's Count is ADDED to its stored
// bucket and the later Last kept, so hub processes flushing the same bucket
// all count. PutBatch stays the absolute write retention folds need.
type readAdder interface {
	AddBatch(deltas []ReadStat) error
}

// deviceHeartbeatWriter updates last_seen for an existing device row without
// bumping meta_version('devices'), so per-minute heartbeats do not force every
// hub process to reload device_rows under lock.
type deviceHeartbeatWriter interface {
	TouchLastSeen(user, id string, at time.Time) error
}

var (
	_ ownerGuardedOrgRepo   = (*fileOrgRepo)(nil)
	_ ownerGuardedOrgRepo   = (*sqlOrgRepo)(nil)
	_ orgCreator            = (*fileOrgRepo)(nil)
	_ orgCreator            = (*sqlOrgRepo)(nil)
	_ projectCreator        = (*fileProjectRepo)(nil)
	_ projectCreator        = (*sqlProjectRepo)(nil)
	_ shareExpiryUpdater    = (*fileShareRepo)(nil)
	_ shareExpiryUpdater    = (*sqlShareRepo)(nil)
	_ readAdder             = (*fileReadRepo)(nil)
	_ readAdder             = (*sqlReadRepo)(nil)
	_ deviceHeartbeatWriter = (*sqlDeviceRepo)(nil)
)

// SessionReadRepo persists which paths one agent session read (see
// SessionRead). Deliberately its OWN repo rather than a session column on
// read_stats: ReadLedger loads every read_stats row into one map at boot and
// ReadLedger.Heat linearly scans that whole map on every heat request,
// hub-wide — so multiplying its row count by session cardinality would slow
// the Dashboard for projects that never ran an agent. These rows never enter
// that map; they are queried by primary key and pruned by date.
type SessionReadRepo interface {
	PutBatch(reads []SessionRead) error // upsert by (project, session, device, path)
	ListBySession(project, session, device string) ([]SessionRead, error)
	PruneBefore(t time.Time) error
}

// ---- cheap change detection ---------------------------------------------

// Versioned is the optional "has anything moved?" check on a repository: a
// token that changes whenever anything the repo stores changes.
//
// Every registry re-reads its whole store on every authorization read (see
// ProjectDB.refresh) — that is a correctness floor, not a cache, and it stays.
// This is the same read made cheap: one os.Stat, or one primary-key lookup,
// instead of a full JSON parse or nine unfiltered SELECTs on every
// authenticated request. It is NOT a TTL: a token that moved is always
// followed by the full re-read, so the staleness window rounds 12-14 closed
// stays closed.
//
// A repo that cannot answer — no implementation, or an error — is treated as
// changed, so the fallback is exactly the unconditional re-read that was
// always there. An implementation must never return an empty token.
type Versioned interface {
	Version() (string, error)
}

// versionGate is the per-registry half of that check. It remembers the token
// of the last SUCCESSFUL load, so a load that failed never leaves the registry
// marked fresh. Callers hold the registry's own mutex — refresh() already does.
type versionGate struct {
	token    string
	valid    bool
	localGen uint64
	reads    coalescedRead
	loadMu   sync.Mutex
}

// noteMutation records a local in-memory/repo write under mu so an overlapping
// unlocked syncLoad never overwrites newer state with an older snapshot.
func (g *versionGate) noteMutation() { g.localGen++ }

// syncLoad checks whether repo moved since the last load and, if stale, runs
// loadFn outside mu (serialized by loadMu) before swapping state under mu.
// Callers hold mu on entry and keep holding mu on return. If loadFn returns
// err == nil and apply returns true, token is recorded as fresh.
func (g *versionGate) syncLoad(repo any, mu *sync.Mutex, loadFn func() (apply func() bool, err error)) error {
	for attempt := 0; attempt < 8; attempt++ {
		token, stale := g.stale(repo, mu)
		if !stale {
			return nil
		}
		mu.Unlock()
		g.loadMu.Lock()
		mu.Lock()
		if g.valid && token != "" && g.token == token {
			g.loadMu.Unlock()
			return nil
		}
		startGen := g.localGen
		mu.Unlock()

		apply, err := loadFn()
		var postTok string
		var postErr error
		if err == nil && token != "" {
			if v, ok := repo.(Versioned); ok {
				postTok, postErr = v.Version()
			}
		}

		mu.Lock()
		if err != nil {
			g.loadMu.Unlock()
			return err
		}
		// Reject the snapshot if either a local goroutine mutated the registry or
		// another process bumped the store version while loadFn ran outside mu.
		if g.localGen != startGen || (token != "" && (postErr != nil || postTok != token)) {
			g.invalidate()
			g.loadMu.Unlock()
			continue
		}
		if apply == nil || apply() {
			g.fresh(token)
		}
		g.loadMu.Unlock()
		return nil
	}
	g.invalidate()
	return fmt.Errorf("concurrent mutations during reload")
}

// stale reports whether repo may have changed since the last successful load,
// and returns the token to record once that load succeeds.
//
// mu is the registry's own lock, which the caller holds. It is released while
// the token is read, so a slow store no longer queues every authorization read
// on the hub behind one query; it is held again before anything the registry
// owns is touched. The read is coalesced (see coalescedRead) and still starts
// after this call does, so a change committed before the call is always seen.
func (g *versionGate) stale(repo any, mu *sync.Mutex) (token string, stale bool) {
	v, ok := repo.(Versioned)
	if !ok {
		return "", true
	}
	mu.Unlock()
	cur, err := g.reads.do(v.Version)
	mu.Lock()
	if err != nil || cur == "" {
		return "", true // can't tell → re-read, and record nothing
	}
	if g.valid && cur == g.token {
		return cur, false
	}
	return cur, true
}

// coalescedRead shares one version read among the callers waiting for it.
//
// A caller never takes the answer of a read that was already in flight when
// it arrived — that read may have started before a change the caller has to
// see. It joins the NEXT read instead, which starts once the current one ends.
// However many requests ask at once, at most two reads per registry are
// outstanding, and every caller's answer is from a read that began after it
// asked.
type coalescedRead struct {
	mu   sync.Mutex
	busy bool
	next *readCall
}

type readCall struct {
	done  chan struct{}
	token string
	err   error
}

func (c *coalescedRead) do(read func() (string, error)) (string, error) {
	c.mu.Lock()
	if !c.busy {
		c.busy = true
		c.mu.Unlock()
		call := &readCall{done: make(chan struct{})}
		c.run(call, read)
		return call.token, call.err
	}
	if c.next == nil {
		c.next = &readCall{done: make(chan struct{})}
	}
	call := c.next
	c.mu.Unlock()
	<-call.done
	return call.token, call.err
}

// run performs one read, then starts the read the callers who arrived during
// it are waiting for.
func (c *coalescedRead) run(call *readCall, read func() (string, error)) {
	call.token, call.err = read()
	close(call.done)
	c.mu.Lock()
	next := c.next
	c.next = nil
	c.busy = next != nil
	c.mu.Unlock()
	if next != nil {
		go c.run(next, read)
	}
}

// fresh records the token of a load that succeeded.
func (g *versionGate) fresh(token string) {
	if token != "" {
		g.token, g.valid = token, true
	}
}

// versionBefore reads repo's Version token before a constructor Load so the gate
// starts valid when nothing changed during boot without masking concurrent writes.
func versionBefore(repo any) string {
	v, ok := repo.(Versioned)
	if !ok {
		return ""
	}
	tok, err := v.Version()
	if err != nil {
		return ""
	}
	return tok
}

// invalidate forces the next stale() to answer true, for a caller that just
// learned (from a store-side refusal) that its copy is behind.
func (g *versionGate) invalidate() {
	g.valid = false
	g.localGen++
}

// ---- what a metadata store will hold ------------------------------------

// storable refuses text that no metadata backend can hold faithfully, so all
// three agree on which requests succeed.
//
// The three disagreed on eighteen inputs. A NUL cannot go in a Postgres text
// column at all (SQLSTATE 22021), while sqlite keeps it and the file backend
// keeps it. Invalid UTF-8 is worse than a disagreement on the file backend —
// the default: encoding/json substitutes U+FFFD per bad byte and reports
// SUCCESS, so the running hub and its database hold different records, nothing
// is logged, and two inputs that differ in memory fold onto one key on disk.
//
// Refusing is the decision rather than storing verbatim, for two reasons. It
// is what the doors already enforce (printableOnly, hasControlChars,
// journal.SafePath), so there is one rule instead of three. And it means a hub
// cannot change what it accepts by changing its database — the property that
// let row 14 look clean for seven rounds while the backends diverged.
//
// It replaces the assertion in the retired TestSec_DB_NULBytesDoNotTruncateRecords
// ("a NUL must round-trip verbatim"), which Postgres cannot implement without
// moving this whole layer to bytea. See TestSec_DB_EveryBackendAgreesWhichTextIsStorable.
func storable(vals ...string) error {
	for _, v := range vals {
		if strings.IndexByte(v, 0) >= 0 {
			return fmt.Errorf("metadata text may not contain a NUL byte: %q", v)
		}
		if !utf8.ValidString(v) {
			return fmt.Errorf("metadata text must be valid UTF-8: %q", v)
		}
	}
	return nil
}

// storableMap checks a map's keys and values — the grant and membership maps,
// where the KEY is the account an authorization decision keys on.
func storableMap(m map[string]string) error {
	for k, v := range m {
		if err := storable(k, v); err != nil {
			return err
		}
	}
	return nil
}

func checkAccount(u *authUser) error {
	return storable(u.ID, u.Email, u.Name, u.Pass, u.Status)
}

func checkToken(t authToken) error { return storable(t.Hash, t.User, t.Device) }

func checkProject(p Project) error {
	if err := storable(p.ID, p.Name, p.Org, p.Description, p.Icon,
		p.Creator, p.Template, p.Default); err != nil {
		return err
	}
	if err := storableMap(p.Perms); err != nil {
		return err
	}
	// Folder rules reach the store through normPrefix, which already refuses
	// control bytes — this is the same belt-and-braces check the grants above
	// get, at the boundary where a NUL stops being a validation question and
	// starts being a Postgres error on a text column.
	for _, f := range p.Folders {
		if err := storable(f.Prefix, f.Default); err != nil {
			return err
		}
		if err := storableMap(f.Perms); err != nil {
			return err
		}
	}
	return nil
}

func checkOrg(o Org) error {
	if err := storable(o.ID, o.Name); err != nil {
		return err
	}
	return storableMap(o.Members)
}

func checkInvite(i OrgInvite) error { return storable(i.Token, i.Org, i.Creator) }

func checkShare(s Share) error { return storable(s.Token, s.Project, s.Path, s.Creator) }

func checkDevice(d DeviceInfo) error {
	return storable(d.ID, d.Name, d.OS, d.User, d.IP)
}

func checkReadStat(s ReadStat) error {
	return storable(s.Project, s.Path, s.Day, s.Kind, s.Actor)
}

func checkSessionRead(s SessionRead) error {
	return storable(s.Project, s.Session, s.Path, s.Device)
}

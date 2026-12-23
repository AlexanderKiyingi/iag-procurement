// Package chainstore keeps approval chains as data, so who approves, in what
// order, from what amount, can change without a code change or a redeploy.
//
// A service declares its chains in code as Defaults: what it does today. On
// startup Seed writes each one as version 1 if the chain is not stored yet, and
// never overwrites a stored chain. After that the stored chain wins.
//
// Changing a chain is two steps. Draft saves a new version beside the active
// one; Confirm makes it active and retires the old one. A chain that moves money
// needs a second person to confirm. Every step is logged in
// approval_chain_changes.
//
// Requests pin the version they were submitted on: Pin returns "key@N", which a
// service stores as the request's State.ChainKey. The engine holds every active
// and retired version, so a request keeps walking its own version after the
// chain changes. The plain key still resolves to the active version, so states
// saved before pinning keep working.
package chainstore

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
)

// SchemaSQL creates the tables. Services with their own migrator copy it into a
// migration; others call EnsureSchema at startup. Both are idempotent.
//
//go:embed schema.sql
var SchemaSQL string

// DB is what the store needs from a pool. *pgxpool.Pool satisfies it.
type DB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Default is a chain as the service's code defines it today.
type Default struct {
	Chain approvalchain.Chain
	// MovesMoney makes every change to the chain wait for a second person.
	// It comes from code only and can never be turned off through the API.
	MovesMoney bool
	// RequiredDesks are desks the service's own code acts on (a "finance" desk
	// that triggers the payment, say). A draft that drops one is refused.
	RequiredDesks []approvalchain.DeskKey
	// SkippableDesks are desks a request may leave out, as the service allows
	// today. Stored with the seeded version; editable afterwards.
	SkippableDesks []approvalchain.DeskKey
	// Measures names the values other than the amount that this service
	// supplies in Options.Measures. A draft using any other measure is refused,
	// because a desk on a value nobody sends would never engage.
	Measures []string
}

// definition is the default as the version-1 definition it seeds.
func (d Default) definition() Definition {
	def := FromChain(d.Chain)
	def.MovesMoney = d.MovesMoney
	skip := map[string]bool{}
	for _, k := range d.SkippableDesks {
		skip[string(k)] = true
	}
	for i := range def.Desks {
		def.Desks[i].Skippable = skip[def.Desks[i].Key]
	}
	return def
}

// Errors the HTTP layer maps to status codes.
var (
	ErrUnknownChain   = errors.New("chainstore: no such approval chain")
	ErrNoDraft        = errors.New("chainstore: this chain has no change waiting to be confirmed")
	ErrInvalid        = errors.New("chainstore: the chain is not valid")
	ErrSameConfirmer  = errors.New("chainstore: this chain moves money, so a different person must confirm the change")
	ErrMayNotConfirm  = errors.New("chainstore: you may not confirm changes to a chain that moves money")
	ErrBlankActor     = errors.New("chainstore: who is making the change is unknown")
	errNotInitialised = errors.New("chainstore: store not initialised")
)

// Option tunes a Store.
type Option func(*Store)

// WithRefresh sets how often Engine checks for changes made by other replicas.
// Zero checks on every call.
func WithRefresh(d time.Duration) Option { return func(s *Store) { s.refresh = d } }

// WithClock replaces time.Now, for tests.
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

// Store is one service's chains.
type Store struct {
	db       DB
	service  string
	defaults map[string]Default
	order    []string
	refresh  time.Duration
	now      func() time.Time

	mu        sync.Mutex
	engine    *approvalchain.Engine
	active    map[string]Definition
	stamp     int64
	checkedAt time.Time
	warnings  []string
}

// New validates the defaults and returns a store. It does not touch the
// database; call EnsureSchema (if needed) and Seed next.
func New(db DB, service string, defaults []Default, opts ...Option) (*Store, error) {
	service = strings.TrimSpace(service)
	if db == nil || service == "" {
		return nil, errors.New("chainstore: a database and a service name are required")
	}
	s := &Store{db: db, service: service, defaults: map[string]Default{}, refresh: 15 * time.Second, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	chains := make([]approvalchain.Chain, 0, len(defaults))
	for _, d := range defaults {
		key := strings.TrimSpace(d.Chain.Key)
		if strings.Contains(key, "@") {
			return nil, fmt.Errorf("chainstore: chain key %q may not contain @", key)
		}
		if _, dup := s.defaults[key]; dup {
			return nil, fmt.Errorf("chainstore: chain %q declared twice", key)
		}
		s.defaults[key] = d
		s.order = append(s.order, key)
		chains = append(chains, d.Chain)
		if err := s.checkRules(key, d.definition()); err != nil {
			return nil, err
		}
	}
	if _, err := approvalchain.NewRegistry(chains...); err != nil {
		return nil, fmt.Errorf("chainstore: default chains: %w", err)
	}
	return s, nil
}

// Service is the owning service's name.
func (s *Store) Service() string { return s.service }

// EnsureSchema creates the tables if they are missing.
func (s *Store) EnsureSchema(ctx context.Context) error {
	for _, stmt := range strings.Split(SchemaSQL, ";\n\n") {
		if strings.TrimSpace(stripComments(stmt)) == "" {
			continue
		}
		if _, err := s.db.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("chainstore: schema: %w", err)
		}
	}
	return nil
}

func stripComments(stmt string) string {
	var b strings.Builder
	for _, line := range strings.Split(stmt, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "--") {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// Seed stores each default chain as version 1 when the chain is not stored
// yet. A stored chain is never overwritten; its moves-money flag can only be
// turned on from code, never off.
func (s *Store) Seed(ctx context.Context) error {
	for _, key := range s.order {
		d := s.defaults[key]
		if err := s.seedOne(ctx, key, d); err != nil {
			return err
		}
	}
	_, err := s.Reload(ctx)
	return err
}

func (s *Store) seedOne(ctx context.Context, key string, d Default) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	def := d.definition()
	tag, err := tx.Exec(ctx, `
		INSERT INTO approval_chains (service, chain_key, version, status, label, terminal_label,
			allow_auto_approve, no_successive_approver, no_repeat_approver, moves_money,
			note, drafted_by, confirmed_by, confirmed_at)
		SELECT $1, $2, 1, 'active', $3, $4, $5, $6, $7, $8, 'As the service ran before chains were stored', 'system', 'system', now()
		WHERE NOT EXISTS (SELECT 1 FROM approval_chains WHERE service = $1 AND chain_key = $2)`,
		s.service, key, def.Label, def.TerminalLabel, def.AllowAutoApprove,
		def.NoSuccessiveApprover, def.NoRepeatApprover, def.MovesMoney)
	if err != nil {
		return fmt.Errorf("chainstore: seed %s: %w", key, err)
	}
	if tag.RowsAffected() == 1 {
		if err := insertDesks(ctx, tx, s.service, key, 1, def.Desks); err != nil {
			return err
		}
		if err := s.logChange(ctx, tx, key, 1, "seeded", "system", "", map[string]any{"chain": def}); err != nil {
			return err
		}
	} else if d.MovesMoney {
		if _, err := tx.Exec(ctx, `UPDATE approval_chains SET moves_money = TRUE
			WHERE service = $1 AND chain_key = $2 AND NOT moves_money`, s.service, key); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// Engine returns the engine over every stored version, reloading when another
// replica has changed a chain since the last check.
func (s *Store) Engine(ctx context.Context) (*approvalchain.Engine, error) {
	s.mu.Lock()
	fresh := s.engine != nil && s.now().Sub(s.checkedAt) < s.refresh
	eng := s.engine
	stamp := s.stamp
	s.mu.Unlock()
	if fresh {
		return eng, nil
	}
	if eng != nil {
		cur, err := s.currentStamp(ctx)
		if err == nil && cur == stamp {
			s.mu.Lock()
			s.checkedAt = s.now()
			s.mu.Unlock()
			return eng, nil
		}
		if err != nil {
			// Keep serving the last good engine: approvals must not stop because
			// one freshness check failed.
			return eng, nil
		}
	}
	return s.Reload(ctx)
}

func (s *Store) currentStamp(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM approval_chain_changes WHERE service = $1`, s.service).Scan(&n)
	return n, err
}

// Reload re-reads every stored version and rebuilds the engine.
//
// An active version that no longer builds fails the reload (the last good
// engine keeps serving). A retired one that no longer builds is left out and
// reported in Warnings, so one bad old version cannot stop every approval.
func (s *Store) Reload(ctx context.Context) (*approvalchain.Engine, error) {
	stamp, err := s.currentStamp(ctx)
	if err != nil {
		return nil, err
	}
	defs, err := s.load(ctx, `c.status IN ('active', 'retired')`)
	if err != nil {
		return nil, err
	}
	var chains []approvalchain.Chain
	active := map[string]Definition{}
	var warnings []string
	for _, d := range defs {
		pinned := d.toChain(PinnedKey(d.Key, d.Version))
		if _, err := approvalchain.NewRegistry(pinned); err != nil {
			if d.Status == StatusActive {
				return nil, fmt.Errorf("chainstore: active chain %s v%d: %w", d.Key, d.Version, err)
			}
			warnings = append(warnings, fmt.Sprintf("%s v%d left out: %v", d.Key, d.Version, err))
			continue
		}
		chains = append(chains, pinned)
		if d.Status == StatusActive {
			chains = append(chains, d.toChain(d.Key))
			active[d.Key] = d
		}
	}
	reg, err := approvalchain.NewRegistry(chains...)
	if err != nil {
		return nil, err
	}
	eng := approvalchain.NewEngine(reg)
	s.mu.Lock()
	s.engine, s.active, s.stamp, s.checkedAt, s.warnings = eng, active, stamp, s.now(), warnings
	s.mu.Unlock()
	return eng, nil
}

// Warnings lists retired versions the last reload had to leave out.
func (s *Store) Warnings() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.warnings...)
}

// PinnedKey is the engine key of one version: "requisition@3".
func PinnedKey(key string, version int) string { return key + "@" + strconv.Itoa(version) }

// SplitKey undoes PinnedKey. A plain key returns version 0.
func SplitKey(k string) (string, int) {
	i := strings.LastIndex(k, "@")
	if i < 0 {
		return k, 0
	}
	v, err := strconv.Atoi(k[i+1:])
	if err != nil {
		return k, 0
	}
	return k[:i], v
}

// Pin returns the key a new request should store: the active version of the
// chain, pinned.
func (s *Store) Pin(ctx context.Context, key string) (string, error) {
	if _, err := s.Engine(ctx); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.active[strings.TrimSpace(key)]
	if !ok {
		return "", ErrUnknownChain
	}
	return PinnedKey(d.Key, d.Version), nil
}

// Active returns the active version of every chain, in the order the service
// declared them, for apps that draw trackers and buttons.
func (s *Store) Active(ctx context.Context) ([]Definition, error) {
	if _, err := s.Engine(ctx); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Definition, 0, len(s.active))
	for _, k := range s.order {
		if d, ok := s.active[k]; ok {
			out = append(out, d)
		}
	}
	return out, nil
}

// ActiveOne returns the active version of one chain.
func (s *Store) ActiveOne(ctx context.Context, key string) (Definition, error) {
	all, err := s.Active(ctx)
	if err != nil {
		return Definition{}, err
	}
	key, _ = SplitKey(strings.TrimSpace(key))
	for _, d := range all {
		if d.Key == key {
			return d, nil
		}
	}
	return Definition{}, ErrUnknownChain
}

// Version returns one stored version, whatever its status. A request's tracker
// uses it to draw the version the request is pinned to.
func (s *Store) Version(ctx context.Context, key string, version int) (Definition, error) {
	defs, err := s.load(ctx, `c.chain_key = $2 AND c.version = $3`, key, version)
	if err != nil {
		return Definition{}, err
	}
	if len(defs) == 0 {
		return Definition{}, ErrUnknownChain
	}
	return defs[0], nil
}

// AdminView is one chain as the admin screen shows it.
type AdminView struct {
	Key           string      `json:"key"`
	Active        Definition  `json:"active"`
	Draft         *Definition `json:"draft,omitempty"`
	MovesMoney    bool        `json:"movesMoney"`
	RequiredDesks []string    `json:"requiredDesks,omitempty"`
	Measures      []string    `json:"measures"`
}

// Chains lists every chain with its active version and any waiting draft.
func (s *Store) Chains(ctx context.Context) ([]AdminView, error) {
	defs, err := s.load(ctx, `c.status IN ('active', 'draft')`)
	if err != nil {
		return nil, err
	}
	byKey := map[string]*AdminView{}
	for _, d := range defs {
		v := byKey[d.Key]
		if v == nil {
			v = &AdminView{Key: d.Key}
			byKey[d.Key] = v
		}
		d := d
		if d.Status == StatusDraft {
			v.Draft = &d
		} else {
			v.Active = d
			v.MovesMoney = d.MovesMoney
		}
	}
	out := make([]AdminView, 0, len(byKey))
	for _, k := range s.order {
		v, ok := byKey[k]
		if !ok {
			continue
		}
		def := s.defaults[k]
		for _, r := range def.RequiredDesks {
			v.RequiredDesks = append(v.RequiredDesks, string(r))
		}
		v.Measures = append([]string{approvalchain.MeasureAmount}, def.Measures...)
		out = append(out, *v)
		delete(byKey, k)
	}
	// Chains stored by an older build that no longer declares them: still
	// shown, so nothing in the database is invisible.
	rest := make([]string, 0, len(byKey))
	for k := range byKey {
		rest = append(rest, k)
	}
	sort.Strings(rest)
	for _, k := range rest {
		out = append(out, *byKey[k])
	}
	return out, nil
}

// Draft saves a change to a chain as a new version waiting to be confirmed,
// replacing any draft already waiting.
func (s *Store) Draft(ctx context.Context, key string, in Definition, actor, note string) (Definition, error) {
	key = strings.TrimSpace(key)
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return Definition{}, ErrBlankActor
	}
	if _, ok := s.defaults[key]; !ok {
		return Definition{}, ErrUnknownChain
	}
	in = in.normalised()
	if err := s.validate(key, in); err != nil {
		return Definition{}, err
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Definition{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	var activeVersion int
	var money bool
	if err := tx.QueryRow(ctx, `SELECT version, moves_money FROM approval_chains
		WHERE service = $1 AND chain_key = $2 AND status = 'active' FOR UPDATE`, s.service, key).Scan(&activeVersion, &money); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Definition{}, ErrUnknownChain
		}
		return Definition{}, err
	}
	var replaced int
	if err := tx.QueryRow(ctx, `SELECT version FROM approval_chains WHERE service = $1 AND chain_key = $2 AND status = 'draft' FOR UPDATE`,
		s.service, key).Scan(&replaced); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Definition{}, err
	}
	if replaced > 0 {
		if _, err := tx.Exec(ctx, `UPDATE approval_chains SET status = 'discarded'
			WHERE service = $1 AND chain_key = $2 AND version = $3`, s.service, key, replaced); err != nil {
			return Definition{}, err
		}
		if err := s.logChange(ctx, tx, key, replaced, "discarded", actor, "Replaced by a newer draft", nil); err != nil {
			return Definition{}, err
		}
	}
	var next int
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) + 1 FROM approval_chains
		WHERE service = $1 AND chain_key = $2`, s.service, key).Scan(&next); err != nil {
		return Definition{}, err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO approval_chains (service, chain_key, version, status, label, terminal_label,
			allow_auto_approve, no_successive_approver, no_repeat_approver, moves_money, note, drafted_by, drafted_at)
		VALUES ($1, $2, $3, 'draft', $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		s.service, key, next, in.Label, in.TerminalLabel, in.AllowAutoApprove,
		in.NoSuccessiveApprover, in.NoRepeatApprover, money, strings.TrimSpace(note), actor, s.now()); err != nil {
		return Definition{}, err
	}
	if err := insertDesks(ctx, tx, s.service, key, next, in.Desks); err != nil {
		return Definition{}, err
	}
	before, err := s.versionTx(ctx, tx, key, activeVersion)
	if err != nil {
		return Definition{}, err
	}
	in.Key, in.Version = key, next
	if err := s.logChange(ctx, tx, key, next, "drafted", actor, note, map[string]any{"from": before, "to": in}); err != nil {
		return Definition{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Definition{}, err
	}
	return s.Version(ctx, key, next)
}

// Confirm makes the waiting draft the active version. On a chain that moves
// money the confirmer must not be the person who drafted it, and must be
// allowed to confirm money chains (mayConfirmMoney).
func (s *Store) Confirm(ctx context.Context, key, actor, note string, mayConfirmMoney bool) (Definition, error) {
	key = strings.TrimSpace(key)
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return Definition{}, ErrBlankActor
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return Definition{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var version int
	var money bool
	var drafter string
	if err := tx.QueryRow(ctx, `SELECT version, moves_money, drafted_by FROM approval_chains
		WHERE service = $1 AND chain_key = $2 AND status = 'draft' FOR UPDATE`, s.service, key).Scan(&version, &money, &drafter); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Definition{}, ErrNoDraft
		}
		return Definition{}, err
	}
	if money {
		if !mayConfirmMoney {
			return Definition{}, ErrMayNotConfirm
		}
		if strings.EqualFold(drafter, actor) {
			return Definition{}, ErrSameConfirmer
		}
	}
	draft, err := s.versionTx(ctx, tx, key, version)
	if err != nil {
		return Definition{}, err
	}
	// The service may have been redeployed with new rules since the draft was
	// saved: check again rather than activate something it cannot run.
	if _, ok := s.defaults[key]; ok {
		if err := s.validate(key, draft); err != nil {
			return Definition{}, err
		}
	}
	var from int
	if err := tx.QueryRow(ctx, `UPDATE approval_chains SET status = 'retired'
		WHERE service = $1 AND chain_key = $2 AND status = 'active' RETURNING version`, s.service, key).Scan(&from); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return Definition{}, err
	}
	if _, err := tx.Exec(ctx, `UPDATE approval_chains SET status = 'active', confirmed_by = $4, confirmed_at = $5
		WHERE service = $1 AND chain_key = $2 AND version = $3`, s.service, key, version, actor, s.now()); err != nil {
		return Definition{}, err
	}
	if err := s.logChange(ctx, tx, key, version, "confirmed", actor, note, map[string]any{"retired": from, "draftedBy": drafter}); err != nil {
		return Definition{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Definition{}, err
	}
	if _, err := s.Reload(ctx); err != nil {
		return Definition{}, err
	}
	return s.Version(ctx, key, version)
}

// Discard drops the waiting draft.
func (s *Store) Discard(ctx context.Context, key, actor, note string) error {
	key = strings.TrimSpace(key)
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return ErrBlankActor
	}
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var version int
	if err := tx.QueryRow(ctx, `UPDATE approval_chains SET status = 'discarded'
		WHERE service = $1 AND chain_key = $2 AND status = 'draft' RETURNING version`, s.service, key).Scan(&version); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoDraft
		}
		return err
	}
	if err := s.logChange(ctx, tx, key, version, "discarded", actor, note, nil); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Change is one line of a chain's history.
type Change struct {
	ID      int64           `json:"id"`
	Version int             `json:"version"`
	Action  string          `json:"action"`
	Actor   string          `json:"actor"`
	Note    string          `json:"note,omitempty"`
	Detail  json.RawMessage `json:"detail,omitempty"`
	At      time.Time       `json:"at"`
}

// History lists a chain's changes, newest first.
func (s *Store) History(ctx context.Context, key string, limit int) ([]Change, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.Query(ctx, `SELECT id, version, action, actor, note, detail, at
		FROM approval_chain_changes WHERE service = $1 AND chain_key = $2
		ORDER BY id DESC LIMIT $3`, s.service, strings.TrimSpace(key), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Change{}
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.ID, &c.Version, &c.Action, &c.Actor, &c.Note, &c.Detail, &c.At); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) logChange(ctx context.Context, tx pgx.Tx, key string, version int, action, actor, note string, detail any) error {
	raw := []byte("{}")
	if detail != nil {
		b, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		raw = b
	}
	_, err := tx.Exec(ctx, `INSERT INTO approval_chain_changes (service, chain_key, version, action, actor, note, detail, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, s.service, key, version, action, actor, strings.TrimSpace(note), raw, s.now())
	return err
}

func insertDesks(ctx context.Context, tx pgx.Tx, service, key string, version int, desks []DeskDef) error {
	for i, d := range desks {
		if _, err := tx.Exec(ctx, `
			INSERT INTO approval_chain_desks (service, chain_key, version, position, desk, label, holder_groups,
				role_patterns, measure, min_value, required_perm, action_label, status_label, scope_by, allow_requester, skippable)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)`,
			service, key, version, i+1, d.Key, d.Label, nonNil(d.Groups), nonNil(d.RolePatterns), d.Measure,
			d.MinValue, d.RequiredPerm, d.ActionLabel, d.StatusLabel, d.ScopeBy, d.AllowRequester, d.Skippable); err != nil {
			return fmt.Errorf("chainstore: desk %s: %w", d.Key, err)
		}
	}
	return nil
}

func nonNil(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func (s *Store) versionTx(ctx context.Context, q querier, key string, version int) (Definition, error) {
	defs, err := s.loadWith(ctx, q, `c.chain_key = $2 AND c.version = $3`, key, version)
	if err != nil {
		return Definition{}, err
	}
	if len(defs) == 0 {
		return Definition{}, ErrUnknownChain
	}
	return defs[0], nil
}

func (s *Store) load(ctx context.Context, where string, args ...any) ([]Definition, error) {
	return s.loadWith(ctx, s.db, where, args...)
}

// loadWith reads chains matching where ($1 is always the service; name
// columns as c.<column>) with their desks, ordered by key and version.
func (s *Store) loadWith(ctx context.Context, q querier, where string, args ...any) ([]Definition, error) {
	all := append([]any{s.service}, args...)
	rows, err := q.Query(ctx, `
		SELECT c.chain_key, c.version, c.status, c.label, c.terminal_label, c.allow_auto_approve,
		       c.no_successive_approver, c.no_repeat_approver, c.moves_money, c.note,
		       c.drafted_by, c.drafted_at, c.confirmed_by, c.confirmed_at,
		       d.desk, d.label, d.holder_groups, d.role_patterns, d.measure, d.min_value::float8,
		       d.required_perm, d.action_label, d.status_label, d.scope_by, d.allow_requester, d.skippable
		FROM approval_chains c
		LEFT JOIN approval_chain_desks d
		  ON d.service = c.service AND d.chain_key = c.chain_key AND d.version = c.version
		WHERE c.service = $1 AND `+where+`
		ORDER BY c.chain_key, c.version, d.position`, all...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Definition
	for rows.Next() {
		var d Definition
		var desk struct {
			key, label, measure, perm, action, status, scope *string
			groups, patterns                                 []string
			min                                              *float64
			allowReq, skippable                              *bool
		}
		if err := rows.Scan(&d.Key, &d.Version, &d.Status, &d.Label, &d.TerminalLabel, &d.AllowAutoApprove,
			&d.NoSuccessiveApprover, &d.NoRepeatApprover, &d.MovesMoney, &d.Note,
			&d.DraftedBy, &d.DraftedAt, &d.ConfirmedBy, &d.ConfirmedAt,
			&desk.key, &desk.label, &desk.groups, &desk.patterns, &desk.measure, &desk.min,
			&desk.perm, &desk.action, &desk.status, &desk.scope, &desk.allowReq, &desk.skippable); err != nil {
			return nil, err
		}
		n := len(out)
		if n == 0 || out[n-1].Key != d.Key || out[n-1].Version != d.Version {
			d.Desks = []DeskDef{}
			out = append(out, d)
			n++
		}
		if desk.key != nil {
			out[n-1].Desks = append(out[n-1].Desks, DeskDef{
				Key: *desk.key, Label: *desk.label, Groups: desk.groups, RolePatterns: desk.patterns,
				Measure: *desk.measure, MinValue: *desk.min, RequiredPerm: *desk.perm,
				ActionLabel: *desk.action, StatusLabel: *desk.status, ScopeBy: *desk.scope,
				AllowRequester: *desk.allowReq, Skippable: *desk.skippable,
			})
		}
	}
	return out, rows.Err()
}

// Skippable lists the desks of a chain a request may leave out. key may be
// pinned ("requisition@2"), in which case that version's desks answer.
func (s *Store) Skippable(ctx context.Context, key string) ([]string, error) {
	base, v := SplitKey(strings.TrimSpace(key))
	var (
		d   Definition
		err error
	)
	if v > 0 {
		d, err = s.Version(ctx, base, v)
	} else {
		d, err = s.ActiveOne(ctx, base)
	}
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, k := range d.Desks {
		if k.Skippable && k.MinValue <= 0 {
			out = append(out, k.Key)
		}
	}
	return out, nil
}

// validate checks a definition against the engine and the service's rules.
func (s *Store) validate(key string, d Definition) error {
	if _, err := approvalchain.NewRegistry(d.toChain(key)); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return s.checkRules(key, d)
}

func (s *Store) checkRules(key string, d Definition) error {
	def, ok := s.defaults[key]
	if !ok {
		return nil
	}
	have := map[string]bool{}
	for _, desk := range d.Desks {
		have[desk.Key] = true
	}
	for _, r := range def.RequiredDesks {
		if !have[string(r)] {
			return fmt.Errorf("%w: desk %q is required by the service and cannot be removed", ErrInvalid, r)
		}
	}
	allowed := map[string]bool{"": true, approvalchain.MeasureAmount: true}
	for _, m := range def.Measures {
		allowed[strings.TrimSpace(m)] = true
	}
	for _, desk := range d.Desks {
		if desk.Skippable && desk.MinValue > 0 {
			return fmt.Errorf("%w: desk %q has a minimum, so it cannot also be skippable", ErrInvalid, desk.Key)
		}
		if !allowed[strings.TrimSpace(desk.Measure)] {
			return fmt.Errorf("%w: desk %q uses measure %q, which this service does not supply", ErrInvalid, desk.Key, desk.Measure)
		}
	}
	return nil
}

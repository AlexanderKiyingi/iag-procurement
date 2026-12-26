package chainstore

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
)

// Tests need CHAINSTORE_TEST_DATABASE_URL; they skip without it. Each test uses
// its own service name, so one database serves them all.
func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("CHAINSTORE_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("CHAINSTORE_TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func paymentChain() approvalchain.Chain {
	return approvalchain.Chain{
		Key:              "payment",
		TerminalLabel:    "Paid",
		NoRepeatApprover: true,
		Desks: []approvalchain.Desk{
			{Key: "accounts", Label: "Accounts Assistant", Groups: []string{"accounts-assistant"}, StatusLabel: "Accounts Assistant Approved"},
			{Key: "cfo", Label: "CFO", Groups: []string{"finance-cfo"}, MinAmount: 5_000_000, StatusLabel: "CFO Approved"},
			{Key: "finance", Label: "Finance", Groups: []string{"finance"}, ActionLabel: "Make payment", StatusLabel: "Paid"},
		},
	}
}

func newStore(t *testing.T, service string, opts ...Option) *Store {
	t.Helper()
	pool := testPool(t)
	ctx := context.Background()
	opts = append([]Option{WithRefresh(0)}, opts...)
	s, err := New(pool, service, []Default{
		{Chain: paymentChain(), MovesMoney: true, RequiredDesks: []approvalchain.DeskKey{"finance"}},
		{Chain: approvalchain.Chain{Key: "quote", Desks: []approvalchain.Desk{
			{Key: "manager", Groups: []string{"sales-manager"}, Measure: "discount_pct", MinAmount: 15},
			{Key: "lead", Groups: []string{"sales-lead"}},
		}}, Measures: []string{"discount_pct"}},
	}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"approval_chain_changes", "approval_chain_desks", "approval_chains"} {
		if _, err := pool.Exec(ctx, "DELETE FROM "+tbl+" WHERE service = $1", service); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSeedWritesVersionOneOnceAndNeverOverwrites(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, "t-seed")
	if err := s.EnsureSchema(ctx); err != nil {
		t.Fatal("EnsureSchema must be idempotent:", err)
	}
	if k, _ := s.Pin(ctx, "payment"); k != "payment@1" {
		t.Fatalf("pin = %q", k)
	}
	edited := FromChain(paymentChain())
	edited.Desks[1].MinValue = 1_000_000
	if _, err := s.Draft(ctx, "payment", edited, "alice@iag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Confirm(ctx, "payment", "bob@iag", "", true); err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	d, _ := s.ActiveOne(ctx, "payment")
	if d.Version != 2 || d.Desks[1].MinValue != 1_000_000 {
		t.Fatalf("seed overwrote the stored chain: v%d min %v", d.Version, d.Desks[1].MinValue)
	}
	if !d.MovesMoney {
		t.Fatal("moves money lost")
	}
	h, _ := s.History(ctx, "payment", 0)
	if len(h) != 3 || h[2].Action != "seeded" || h[1].Action != "drafted" || h[0].Action != "confirmed" {
		t.Fatalf("history = %+v", h)
	}
}

func TestMoneyChainNeedsASecondPerson(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, "t-money")
	def := FromChain(paymentChain())
	def.Desks[1].Groups = []string{"finance-cfo", "finance-director"}
	if _, err := s.Draft(ctx, "payment", def, "alice@iag", "director may sign too"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Confirm(ctx, "payment", "ALICE@iag", "", true); !errors.Is(err, ErrSameConfirmer) {
		t.Fatalf("drafter confirmed own change: %v", err)
	}
	if _, err := s.Confirm(ctx, "payment", "bob@iag", "", false); !errors.Is(err, ErrMayNotConfirm) {
		t.Fatalf("unauthorised confirm: %v", err)
	}
	if d, _ := s.ActiveOne(ctx, "payment"); d.Version != 1 {
		t.Fatal("an unconfirmed draft must not change the active chain")
	}
	if _, err := s.Confirm(ctx, "payment", "bob@iag", "ok", true); err != nil {
		t.Fatal(err)
	}
	// A chain that moves no money may be confirmed by whoever drafted it.
	q := FromChain(approvalchain.Chain{Key: "quote", Desks: []approvalchain.Desk{
		{Key: "manager", Groups: []string{"sales-manager"}, Measure: "discount_pct", MinAmount: 10},
		{Key: "lead", Groups: []string{"sales-lead"}},
	}})
	if _, err := s.Draft(ctx, "quote", q, "carol@iag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Confirm(ctx, "quote", "carol@iag", "", false); err != nil {
		t.Fatalf("non-money chain: %v", err)
	}
}

func TestDraftValidation(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, "t-valid")
	def := FromChain(paymentChain())
	def.Desks = def.Desks[:2] // drops "finance"
	if _, err := s.Draft(ctx, "payment", def, "a@iag", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("dropping a required desk: %v", err)
	}
	def = FromChain(paymentChain())
	def.Desks[0].Groups, def.Desks[0].RolePatterns = nil, nil
	if _, err := s.Draft(ctx, "payment", def, "a@iag", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("desk nobody holds: %v", err)
	}
	def = FromChain(paymentChain())
	def.Desks[1].Measure = "litres"
	if _, err := s.Draft(ctx, "payment", def, "a@iag", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown measure: %v", err)
	}
	if _, err := s.Draft(ctx, "nope", def, "a@iag", ""); !errors.Is(err, ErrUnknownChain) {
		t.Fatalf("unknown chain: %v", err)
	}
	if _, err := s.Draft(ctx, "payment", FromChain(paymentChain()), " ", ""); !errors.Is(err, ErrBlankActor) {
		t.Fatalf("blank actor: %v", err)
	}
	if _, err := s.Confirm(ctx, "payment", "b@iag", "", true); !errors.Is(err, ErrNoDraft) {
		t.Fatalf("confirm without draft: %v", err)
	}
}

func TestPinnedRequestsKeepTheirVersion(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, "t-pin")
	eng, _ := s.Engine(ctx)
	key, _ := s.Pin(ctx, "payment")
	old := approvalchain.New(key, "req@iag", approvalchain.Options{Amount: 2_000_000})
	old, err := eng.Submit(old, approvalchain.Actor{ID: "req@iag"})
	if err != nil {
		t.Fatal(err)
	}
	// The CFO now signs from 1M instead of 5M.
	def := FromChain(paymentChain())
	def.Desks[1].MinValue = 1_000_000
	if _, err := s.Draft(ctx, "payment", def, "alice@iag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Confirm(ctx, "payment", "bob@iag", "", true); err != nil {
		t.Fatal(err)
	}
	eng, _ = s.Engine(ctx)
	old, err = eng.Advance(old, approvalchain.Actor{ID: "aa@iag", Groups: []string{"accounts-assistant"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if w, _ := eng.WaitingOn(old); w.Key != "finance" {
		t.Fatalf("a request submitted on v1 should skip the CFO at 2M, waiting on %q", w.Key)
	}
	newKey, _ := s.Pin(ctx, "payment")
	if newKey != "payment@2" {
		t.Fatalf("new pin %q", newKey)
	}
	fresh, _ := eng.Submit(approvalchain.New(newKey, "req@iag", approvalchain.Options{Amount: 2_000_000}), approvalchain.Actor{ID: "req@iag"})
	fresh, _ = eng.Advance(fresh, approvalchain.Actor{ID: "aa@iag", Groups: []string{"accounts-assistant"}}, "")
	if w, _ := eng.WaitingOn(fresh); w.Key != "cfo" {
		t.Fatalf("a request on v2 at 2M should reach the CFO, waiting on %q", w.Key)
	}
	// An unpinned state still resolves to the active version.
	plain, err := eng.Submit(approvalchain.New("payment", "req@iag", approvalchain.Options{Amount: 2_000_000}), approvalchain.Actor{ID: "req@iag"})
	if err != nil || plain.Status != approvalchain.StatusInFlight {
		t.Fatalf("plain key: %v %v", plain.Status, err)
	}
	if v, err := s.Version(ctx, "payment", 1); err != nil || v.Status != StatusRetired {
		t.Fatalf("v1 should be kept as retired: %v %v", v.Status, err)
	}
}

func TestOtherReplicasPickUpChanges(t *testing.T) {
	ctx := context.Background()
	a := newStore(t, "t-replica")
	clock := time.Now()
	b, err := New(a.db, "t-replica", []Default{
		{Chain: paymentChain(), MovesMoney: true, RequiredDesks: []approvalchain.DeskKey{"finance"}},
		{Chain: approvalchain.Chain{Key: "quote", Desks: []approvalchain.Desk{{Key: "lead", Groups: []string{"sales-lead"}}}}, Measures: []string{"discount_pct"}},
	}, WithRefresh(time.Minute), WithClock(func() time.Time { return clock }))
	if err != nil {
		t.Fatal(err)
	}
	if k, _ := b.Pin(ctx, "payment"); k != "payment@1" {
		t.Fatalf("replica pin %q", k)
	}
	def := FromChain(paymentChain())
	def.Label = "changed"
	if _, err := a.Draft(ctx, "payment", def, "alice@iag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Confirm(ctx, "payment", "bob@iag", "", true); err != nil {
		t.Fatal(err)
	}
	if k, _ := b.Pin(ctx, "payment"); k != "payment@1" {
		t.Fatalf("within the refresh window the replica keeps its cache, got %q", k)
	}
	clock = clock.Add(2 * time.Minute)
	if k, _ := b.Pin(ctx, "payment"); k != "payment@2" {
		t.Fatalf("after the window the replica should see v2, got %q", k)
	}
}

func TestDraftReplacesWaitingDraftAndDiscard(t *testing.T) {
	ctx := context.Background()
	s := newStore(t, "t-discard")
	def := FromChain(paymentChain())
	first, err := s.Draft(ctx, "payment", def, "a@iag", "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Draft(ctx, "payment", def, "b@iag", "")
	if err != nil {
		t.Fatal(err)
	}
	if second.Version != first.Version+1 {
		t.Fatalf("versions %d then %d", first.Version, second.Version)
	}
	views, _ := s.Chains(ctx)
	if views[0].Key != "payment" || views[0].Draft == nil || views[0].Draft.Version != second.Version || views[0].Draft.DraftedBy != "b@iag" {
		t.Fatalf("admin view %+v", views[0])
	}
	if err := s.Discard(ctx, "payment", "c@iag", "not now"); err != nil {
		t.Fatal(err)
	}
	if err := s.Discard(ctx, "payment", "c@iag", ""); !errors.Is(err, ErrNoDraft) {
		t.Fatalf("second discard: %v", err)
	}
	if d, _ := s.ActiveOne(ctx, "payment"); d.Version != 1 {
		t.Fatalf("active v%d", d.Version)
	}
}

func TestServicesDoNotSeeEachOther(t *testing.T) {
	ctx := context.Background()
	a := newStore(t, "t-svc-a")
	b := newStore(t, "t-svc-b")
	def := FromChain(paymentChain())
	def.Label = "only in a"
	if _, err := a.Draft(ctx, "payment", def, "x@iag", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Confirm(ctx, "payment", "y@iag", "", true); err != nil {
		t.Fatal(err)
	}
	if d, _ := b.ActiveOne(ctx, "payment"); d.Version != 1 || d.Label == "only in a" {
		t.Fatalf("service b sees service a's chain: %+v", d)
	}
}

func TestSkippableDesks(t *testing.T) {
	ctx := context.Background()
	pool := testPool(t)
	chain := paymentChain()
	chain.Key = "skip"
	s, err := New(pool, "t-skip", []Default{{Chain: chain, SkippableDesks: []approvalchain.DeskKey{"accounts"}}}, WithRefresh(0))
	if err != nil {
		t.Fatal(err)
	}
	_ = s.EnsureSchema(ctx)
	for _, tbl := range []string{"approval_chain_changes", "approval_chain_desks", "approval_chains"} {
		_, _ = pool.Exec(ctx, "DELETE FROM "+tbl+" WHERE service = 't-skip'")
	}
	if err := s.Seed(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.Skippable(ctx, "skip@1")
	if err != nil || len(got) != 1 || got[0] != "accounts" {
		t.Fatalf("skippable = %v %v", got, err)
	}
	def, _ := s.ActiveOne(ctx, "skip")
	def.Desks[1].Skippable = true // the CFO desk has a 5M minimum
	if _, err := s.Draft(ctx, "skip", def, "a@iag", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a banded desk must not be skippable: %v", err)
	}
	if _, err := New(pool, "x", []Default{{Chain: chain, SkippableDesks: []approvalchain.DeskKey{"cfo"}}}); err == nil {
		t.Fatal("a banded default desk must not be skippable")
	}
}

func TestNewRefusesBadDefaults(t *testing.T) {
	pool := testPool(t)
	if _, err := New(pool, "x", []Default{{Chain: approvalchain.Chain{Key: "a@1", Desks: paymentChain().Desks}}}); err == nil {
		t.Fatal("@ in a key must be refused")
	}
	if _, err := New(pool, "x", []Default{{Chain: paymentChain(), RequiredDesks: []approvalchain.DeskKey{"ceo"}}}); err == nil {
		t.Fatal("a required desk missing from the default must be refused")
	}
	if _, err := New(pool, "", nil); err == nil {
		t.Fatal("blank service must be refused")
	}
}

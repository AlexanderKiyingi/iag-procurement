package repo

import (
	"errors"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

// APPROVAL_CHAINS_FROM_DB: desk chains served from platform-go chainstore.
// Requires TEST_DATABASE_URL.

func TestChainStoreSeedsFromMatrixAndPinsVersions(t *testing.T) {
	ctx, f := deskTestPool(t)
	for _, tbl := range []string{"approval_chain_changes", "approval_chain_desks", "approval_chains"} {
		_ = f.exec(ctx, "DELETE FROM "+tbl+" WHERE service = 'procurement'")
	}
	if err := f.p.UseChainStore(ctx); err != nil {
		t.Fatal(err)
	}
	st := f.p.ChainStore()

	// Seeded as version 1 from requisition_approval_desks: same desks, bands,
	// skippable PM desk, money flag.
	req, err := st.ActiveOne(ctx, ChainRequisition)
	if err != nil {
		t.Fatal(err)
	}
	if req.Version != 1 || !req.MovesMoney || len(req.Desks) == 0 {
		t.Fatalf("seeded %+v", req)
	}
	stores, _ := st.ActiveOne(ctx, ChainMaterialStores)
	if stores.MovesMoney {
		t.Fatal("the stores path moves no money")
	}
	sk, err := f.p.SkippableDesks(ctx)
	if err != nil || len(sk[ChainRequisition]) != 1 || sk[ChainRequisition][0] != "pm" {
		t.Fatalf("skippable = %v %v", sk, err)
	}
	reqID, _, requester := f.newRequisition(ctx, 25_000_000)
	if _, err := f.p.OpenDeskChain(ctx, reqID, ChainRequisition, requester, []approvalchain.DeskKey{"gm"}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("skipping gm: %v", err)
	}

	// A requisition opened now is pinned to version 1.
	oldID, _, oldRequester := f.newRequisition(ctx, 6_000_000)
	s, err := f.p.OpenDeskChain(ctx, oldID, ChainRequisition, oldRequester, []approvalchain.DeskKey{"pm"})
	if err != nil {
		t.Fatal(err)
	}
	if s.ChainKey != "requisition@1" {
		t.Fatalf("pinned key = %q", s.ChainKey)
	}

	// Raise the GM band from 5M to 10M, drafted by one person, confirmed by another.
	def := req
	for i := range def.Desks {
		if def.Desks[i].Key == "gm" {
			def.Desks[i].MinValue = 10_000_000
		}
	}
	if _, err := st.Draft(ctx, ChainRequisition, def, "alice@iag", "GM from 10M"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Confirm(ctx, ChainRequisition, "alice@iag", "", true); !errors.Is(err, chainstore.ErrSameConfirmer) {
		t.Fatalf("self-confirm: %v", err)
	}
	if _, err := st.Confirm(ctx, ChainRequisition, "bob@iag", "", true); err != nil {
		t.Fatal(err)
	}

	// The old requisition (6M) still reaches the GM under version 1.
	submit := func(id, who string) approvalchain.State {
		t.Helper()
		s, err := f.p.ApplyDeskTransition(ctx, id, func(e *approvalchain.Engine, st approvalchain.State) (approvalchain.State, error) {
			return e.Submit(st, approvalchain.ActorWithRole(who, "Clerk"))
		})
		if err != nil {
			t.Fatalf("submit: %v", err)
		}
		return s
	}
	submit(oldID, oldRequester)
	s = advance(t, f.p, ctx, oldID, deskActorFor("Accounts Assistant"))
	if s.Desk != "gm" {
		t.Fatalf("v1 requisition at 6M should wait on gm, waits on %q", s.Desk)
	}

	// A new 6M requisition opens on version 2 and skips the GM.
	newID, _, newRequester := f.newRequisition(ctx, 6_000_000)
	s, err = f.p.OpenDeskChain(ctx, newID, ChainRequisition, newRequester, []approvalchain.DeskKey{"pm"})
	if err != nil || s.ChainKey != "requisition@2" {
		t.Fatalf("new pin %q %v", s.ChainKey, err)
	}
	submit(newID, newRequester)
	s = advance(t, f.p, ctx, newID, deskActorFor("Accounts Assistant"))
	if s.Desk == "gm" {
		t.Fatal("v2 requisition at 6M must not reach the GM")
	}

	// Desk queue still finds both, and recipients resolve on a pinned key.
	if _, err := f.p.DeskRecipients(ctx, "requisition@1", "gm", oldRequester); err != nil {
		t.Fatalf("recipients on a pinned chain: %v", err)
	}
}

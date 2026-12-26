package repo

import (
	"context"
	"fmt"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

// The desk chains move onto platform-go's chainstore when
// APPROVAL_CHAINS_FROM_DB is on. What that adds over requisition_approval_desks:
//
//   - versions: a requisition pins the version it was opened on
//     ("requisition@2") and keeps it after the chain changes, instead of
//     following an edit made while it was half approved;
//   - a change log and draft → confirm, with a second person for chains that
//     move money;
//   - desks held by exact iag-admin group names as well as role patterns;
//   - the same admin API every other service serves to the iag-admin screen.
//
// The first start with the switch on seeds each chain from the current
// requisition_approval_desks rows, so nothing changes until someone edits a
// chain. From then on chainstore is the source and those rows are not read.
// Turning the switch off again goes back to the rows, without any edits made
// in the meantime.

// chainStoreService is the service name chainstore rows carry.
const chainStoreService = "procurement"

// UseChainStore switches desk chains to chainstore. Call once at startup.
func (p *Procurement) UseChainStore(ctx context.Context) error {
	chains, err := p.loadDeskChains(ctx)
	if err != nil {
		return fmt.Errorf("read desk matrix for the chainstore seed: %w", err)
	}
	skippable, err := p.skippableFromRows(ctx)
	if err != nil {
		return err
	}
	defaults := make([]chainstore.Default, 0, len(chains))
	for _, c := range chains {
		var skip []approvalchain.DeskKey
		for _, d := range skippable[c.Key] {
			skip = append(skip, approvalchain.DeskKey(d))
		}
		defaults = append(defaults, chainstore.Default{
			Chain: c,
			// The stores path issues from stock and moves no money; every
			// other chain commits budget or ends in a payment.
			MovesMoney:     c.Key != ChainMaterialStores,
			SkippableDesks: skip,
		})
	}
	st, err := chainstore.New(p.pool, chainStoreService, defaults)
	if err != nil {
		return err
	}
	if err := st.EnsureSchema(ctx); err != nil {
		return err
	}
	if err := st.Seed(ctx); err != nil {
		return err
	}
	p.deskMu.Lock()
	p.chainStore = st
	p.deskEngine = nil
	p.deskMu.Unlock()
	return nil
}

// ChainStore is the store when APPROVAL_CHAINS_FROM_DB is on, else nil.
func (p *Procurement) ChainStore() *chainstore.Store {
	p.deskMu.RLock()
	defer p.deskMu.RUnlock()
	return p.chainStore
}

// pinChainKey is the key a new desk state stores: the active version, pinned,
// when chainstore is on; the plain key otherwise.
func (p *Procurement) pinChainKey(ctx context.Context, chainKey string) (string, error) {
	st := p.ChainStore()
	if st == nil {
		return chainKey, nil
	}
	pinned, err := st.Pin(ctx, chainKey)
	if err != nil {
		return "", fmt.Errorf("%w: unknown approval chain %q", ErrInvalidArgument, chainKey)
	}
	return pinned, nil
}

// baseChainKey drops a version pin: "material.stores@3" → "material.stores".
func baseChainKey(k string) string {
	base, _ := chainstore.SplitKey(k)
	return base
}

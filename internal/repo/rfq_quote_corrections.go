package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// Buyer-entered quotes can be corrected or withdrawn while the RFQ still takes
// quotes (open, before its due date). A supplier's own portal quote is the
// supplier's: buyers cannot change or remove it, the supplier replaces it
// through the portal.

type quoteOwner struct {
	vendorID    string
	submittedBy string
}

func loadQuoteOwner(ctx context.Context, tx pgx.Tx, rfqID, quoteID string) (quoteOwner, error) {
	var o quoteOwner
	err := tx.QueryRow(ctx, `
		SELECT vendor_id::text, submitted_by FROM rfq_quotes
		WHERE id::text = $1 AND rfq_id::text = $2
		FOR UPDATE`, quoteID, rfqID).Scan(&o.vendorID, &o.submittedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, ErrNotFound
	}
	return o, err
}

// buyerQuoteForChange locks the RFQ and the quote and checks both may change.
func (p *Procurement) buyerQuoteForChange(ctx context.Context, tx pgx.Tx, rfqID, quoteID string) (rfqState, quoteOwner, error) {
	st, err := loadRfqState(ctx, tx, rfqID, true)
	if err != nil {
		return st, quoteOwner{}, err
	}
	if err := st.assertQuotable(time.Now().UTC()); err != nil {
		return st, quoteOwner{}, err
	}
	o, err := loadQuoteOwner(ctx, tx, rfqID, quoteID)
	if err != nil {
		return st, o, err
	}
	if !strings.EqualFold(o.submittedBy, "buyer") {
		return st, o, fmt.Errorf("%w: quote %s was submitted by the supplier through the portal; only the supplier can change it", ErrConflict, quoteID)
	}
	return st, o, nil
}

// UpdateRfqQuote replaces a buyer-entered quote's price, lines and notes. The
// supplier it is for does not change; withdraw it and record a new one.
func (p *Procurement) UpdateRfqQuote(ctx context.Context, rfqID, quoteID string, in QuoteInput, actor string) (*models.RfqQuote, error) {
	rfqID, quoteID = strings.TrimSpace(rfqID), strings.TrimSpace(quoteID)
	if rfqID == "" || quoteID == "" {
		return nil, fmt.Errorf("%w: rfqId and quoteId are required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	st, owner, err := p.buyerQuoteForChange(ctx, tx, rfqID, quoteID)
	if err != nil {
		return nil, err
	}
	if v := strings.TrimSpace(in.VendorID); v != "" && !strings.EqualFold(v, owner.vendorID) {
		return nil, fmt.Errorf("%w: a quote's supplier cannot change; withdraw it and record a new one", ErrInvalidArgument)
	}
	in.VendorID = owner.vendorID
	if _, _, err := p.saveQuote(ctx, tx, st, quoteID, in, "buyer", actor); err != nil {
		return nil, err
	}
	quotes, err := loadQuotes(ctx, tx, rfqID, owner.vendorID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	for _, q := range quotes {
		if q.ID == quoteID {
			one := []models.RfqQuote{q}
			maskQuotes(st, one, time.Now().UTC())
			return &one[0], nil
		}
	}
	return nil, ErrNotFound
}

// WithdrawRfqQuote removes a buyer-entered quote and its lines.
func (p *Procurement) WithdrawRfqQuote(ctx context.Context, rfqID, quoteID, reason, actor string) error {
	rfqID, quoteID = strings.TrimSpace(rfqID), strings.TrimSpace(quoteID)
	if rfqID == "" || quoteID == "" {
		return fmt.Errorf("%w: rfqId and quoteId are required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	st, owner, err := p.buyerQuoteForChange(ctx, tx, rfqID, quoteID)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM rfq_quote_lines WHERE quote_id::text = $1`, quoteID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM rfq_quotes WHERE id::text = $1`, quoteID); err != nil {
		return err
	}
	if actor == "" {
		actor = "unknown"
	}
	detail := fmt.Sprintf("rfq=%s vendor=%s", st.id, owner.vendorID)
	if r := strings.TrimSpace(reason); r != "" {
		detail += " reason=" + clip(r, 300)
	}
	if err := p.auditTx(ctx, tx, actor, "quote.withdrawn", quoteID, detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// assertNoBuyerQuote refuses a second buyer-entered quote for the same
// supplier on one RFQ: it would sit beside the first on the comparison.
func assertNoBuyerQuote(ctx context.Context, tx pgx.Tx, rfqID, vendorID string) error {
	var existing string
	err := tx.QueryRow(ctx, `
		SELECT id::text FROM rfq_quotes
		WHERE rfq_id::text = $1 AND vendor_id::text = $2 AND submitted_by = 'buyer'
		LIMIT 1`, rfqID, vendorID).Scan(&existing)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("%w: a quote from this supplier is already recorded (%s); edit it instead", ErrConflict, existing)
}

package repo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// Phase 4 of the procurement gap plan: full tender (decision D6). An RFQ is
// raised from an approved requisition, has lines, invites active suppliers,
// and is sealed by default: buyers see who quoted but not the prices until the
// due date has passed. Quotes are line-level, entered by a buyer or submitted
// by the vendor through the portal, and refused after the due date. Award
// needs a justification and copies the winning quote's lines into the PO.

// RfqLineInput is one requested line on RFQ create/patch.
type RfqLineInput struct {
	ItemID      string
	Description string
	Qty         float64
	UOM         string
}

// QuoteLineInput is one priced line of a quote.
type QuoteLineInput struct {
	RfqLineID    string
	UnitPrice    float64
	Qty          float64
	LeadTimeDays *int
	// NoBid declines this line (migration 047): no price, stored with qty 0
	// and left out of the amount, evaluation and award.
	NoBid bool
}

// QuoteInput is a quote body (buyer-entered or vendor-submitted). Amount is
// used only for a legacy RFQ that has no lines; otherwise it is derived.
type QuoteInput struct {
	VendorID string
	Currency string
	Notes    string
	Amount   float64
	Lines    []QuoteLineInput
}

// rfqState is what the tender rules need to know about an RFQ.
type rfqState struct {
	id, title, status string
	due               *time.Time
	sealed            bool
	invited           []string
	requisitionID     *string
}

func loadRfqState(ctx context.Context, q querier, rfqID string, forUpdate bool) (rfqState, error) {
	var st rfqState
	sql := `SELECT id::text, title, status, due_date, sealed, COALESCE(invited_vendor_ids::text[], '{}'), requisition_id::text FROM rfqs WHERE id::text = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	err := q.QueryRow(ctx, sql, strings.TrimSpace(rfqID)).Scan(&st.id, &st.title, &st.status, &st.due, &st.sealed, &st.invited, &st.requisitionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, ErrNotFound
	}
	return st, err
}

// rfqDeadline is the end of the due date (UTC): quotes are accepted through
// the whole due day.
func rfqDeadline(due *time.Time) *time.Time {
	if due == nil {
		return nil
	}
	d := time.Date(due.Year(), due.Month(), due.Day(), 0, 0, 0, 0, time.UTC).Add(24 * time.Hour)
	return &d
}

// rfqEvaluationStatus marks an RFQ closed for evaluation (or past it), which
// unseals it even before the due date.
func rfqEvaluationStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "closed", "evaluation", "under evaluation", "awarded":
		return true
	}
	return false
}

func (st rfqState) sealedAt(now time.Time) bool {
	if !st.sealed || rfqEvaluationStatus(st.status) {
		return false
	}
	dl := rfqDeadline(st.due)
	return dl == nil || now.Before(*dl)
}

func (st rfqState) sealedUntil(now time.Time) *string {
	if !st.sealedAt(now) {
		return nil
	}
	if dl := rfqDeadline(st.due); dl != nil {
		s := dl.Format(time.RFC3339)
		return &s
	}
	return nil
}

// assertQuotable refuses a quote on an RFQ that is no longer open or whose due
// date has passed (409).
func (st rfqState) assertQuotable(now time.Time) error {
	switch strings.ToLower(strings.TrimSpace(st.status)) {
	case "awarded", "closed", "cancelled", "canceled", "evaluation", "under evaluation":
		return fmt.Errorf("%w: RFQ %s is %s; quotes are no longer accepted", ErrConflict, st.id, st.status)
	}
	if dl := rfqDeadline(st.due); dl != nil && !now.Before(*dl) {
		return fmt.Errorf("%w: RFQ %s closed for quotes on %s", ErrConflict, st.id, st.due.Format("2006-01-02"))
	}
	return nil
}

func (st rfqState) invites(vendorID string) bool {
	for _, v := range st.invited {
		if strings.EqualFold(v, strings.TrimSpace(vendorID)) {
			return true
		}
	}
	return false
}

// assertRfqRequisition requires an approved (or ordered) source requisition.
func assertRfqRequisition(ctx context.Context, tx pgx.Tx, reqID string) error {
	if strings.TrimSpace(reqID) == "" {
		return fmt.Errorf("%w: requisitionId is required; an RFQ is raised from an approved requisition", ErrInvalidArgument)
	}
	return assertRequisitionOrderable(ctx, tx, reqID)
}

// assertInvitable requires every invited vendor to exist, be active, and not
// be suspended for quality.
func assertInvitable(ctx context.Context, tx pgx.Tx, ids []string) error {
	for _, id := range ids {
		id = strings.TrimSpace(id)
		var status, quality string
		err := tx.QueryRow(ctx, `SELECT status, quality_status FROM vendors WHERE id::text = $1`, id).Scan(&status, &quality)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: invited vendor %s does not exist", ErrInvalidArgument, id)
		}
		if err != nil {
			return err
		}
		if s := strings.ToLower(strings.TrimSpace(status)); s != "active" && s != "" {
			return fmt.Errorf("%w: invited vendor %s is %s, not active", ErrInvalidArgument, id, status)
		}
		if quality == "suspended" {
			return fmt.Errorf("%w: invited vendor %s is suspended for quality", ErrInvalidArgument, id)
		}
	}
	return nil
}

// replaceRfqLines validates and writes an RFQ's lines. With none given, the
// RFQ gets one line describing the source requisition (requisitions carry no
// lines of their own).
func replaceRfqLines(ctx context.Context, tx pgx.Tx, rfqID string, lines []RfqLineInput, reqID string) error {
	if len(lines) == 0 && reqID != "" {
		// The requisition's own lines (migration 046), when it has them.
		fromReq, err := requisitionRfqLines(ctx, tx, reqID)
		if err != nil {
			return err
		}
		lines = fromReq
	}
	if len(lines) == 0 {
		var title string
		if err := tx.QueryRow(ctx, `SELECT title FROM requisitions WHERE id::text = $1`, reqID).Scan(&title); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if strings.TrimSpace(title) == "" {
			title = "As per requisition"
		}
		lines = []RfqLineInput{{Description: title, Qty: 1, UOM: "lot"}}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM rfq_lines WHERE rfq_id::text = $1`, rfqID); err != nil {
		return err
	}
	for i, ln := range lines {
		if ln.Qty <= 0 {
			return fmt.Errorf("%w: RFQ line %d: qty must be positive", ErrInvalidArgument, i+1)
		}
		item := strings.TrimSpace(ln.ItemID)
		desc, uom := strings.TrimSpace(ln.Description), strings.TrimSpace(ln.UOM)
		if item != "" {
			var name, itemUOM string
			err := tx.QueryRow(ctx, `SELECT name, uom FROM items WHERE id::text = $1`, item).Scan(&name, &itemUOM)
			if errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("%w: RFQ line %d: item %s does not exist", ErrInvalidArgument, i+1, item)
			}
			if err != nil {
				return err
			}
			if desc == "" {
				desc = name
			}
			if uom == "" {
				uom = itemUOM
			}
		}
		if desc == "" {
			return fmt.Errorf("%w: RFQ line %d needs an item or a description", ErrInvalidArgument, i+1)
		}
		if uom == "" {
			uom = "ea"
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO rfq_lines (rfq_id, line_no, item_id, description, qty, uom) VALUES ($1,$2,NULLIF($3,'')::uuid,$4,$5,$6)`,
			rfqID, i+1, item, desc, ln.Qty, uom); err != nil {
			return err
		}
	}
	return nil
}

func rfqHasQuotes(ctx context.Context, tx pgx.Tx, rfqID string) (bool, error) {
	var n int
	err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM rfq_quotes WHERE rfq_id::text = $1`, rfqID).Scan(&n)
	return n > 0, err
}

// rfqSelectCols is the column list every RFQ read uses, in scanRfq's order.
const rfqSelectCols = `id, COALESCE(doc_no, ''), title, status, due_date, created_at, winner_vendor_id, invited_vendor_ids,
	COALESCE(requisition_id::text, ''), sealed, award_justification, awarded_quote_id::text`

func scanRfq(r rowScanner) (models.Rfq, error) {
	var out models.Rfq
	var due, created *time.Time
	if err := r.Scan(&out.ID, &out.DocNo, &out.Title, &out.Status, &due, &created, &out.WinnerVendor, &out.InvitedVendors,
		&out.RequisitionID, &out.Sealed, &out.AwardJustification, &out.AwardedQuoteID); err != nil {
		return out, err
	}
	out.DueDate = dayStr(due)
	out.CreatedAt = dayStr(created)
	if out.InvitedVendors == nil {
		out.InvitedVendors = []string{}
	}
	out.InvitedVendorIDs = out.InvitedVendors
	st := rfqState{status: out.Status, due: due, sealed: out.Sealed}
	out.SealedUntil = st.sealedUntil(time.Now().UTC())
	out.Lines = []models.RfqLine{}
	return out, nil
}

// attachRfqLines loads the lines for a page of RFQs in one query.
func attachRfqLines(ctx context.Context, q querier, rfqs []models.Rfq) error {
	if len(rfqs) == 0 {
		return nil
	}
	ids := make([]string, len(rfqs))
	for i := range rfqs {
		ids[i] = rfqs[i].ID
	}
	rows, err := q.Query(ctx, `
		SELECT rfq_id::text, id::text, item_id::text, description, qty, uom
		FROM rfq_lines WHERE rfq_id::text = ANY($1) ORDER BY rfq_id, line_no, id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	by := map[string][]models.RfqLine{}
	for rows.Next() {
		var rfqID string
		var l models.RfqLine
		if err := rows.Scan(&rfqID, &l.ID, &l.ItemID, &l.Description, &l.Qty, &l.UOM); err != nil {
			return err
		}
		by[rfqID] = append(by[rfqID], l)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range rfqs {
		if ls, ok := by[rfqs[i].ID]; ok {
			rfqs[i].Lines = ls
		}
	}
	return nil
}

func readRfq(ctx context.Context, q querier, id string) (*models.Rfq, error) {
	r, err := scanRfq(q.QueryRow(ctx, `SELECT `+rfqSelectCols+` FROM rfqs WHERE id::text = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	one := []models.Rfq{r}
	if err := attachRfqLines(ctx, q, one); err != nil {
		return nil, err
	}
	return &one[0], nil
}

// GetRfq returns one RFQ with its lines.
func (p *Procurement) GetRfq(ctx context.Context, id string) (*models.Rfq, error) {
	return readRfq(ctx, p.pool, strings.TrimSpace(id))
}

// ---- quotes ----------------------------------------------------------------

// loadQuotes returns an RFQ's quotes with their lines, prices unmasked;
// vendorID narrows to one vendor's quotes.
func loadQuotes(ctx context.Context, q querier, rfqID, vendorID string) ([]models.RfqQuote, error) {
	rows, err := q.Query(ctx, `
		SELECT id::text, COALESCE(doc_no, ''), rfq_id::text, vendor_id::text, amount, currency, notes, created_at, created_by,
		       submitted_by, COALESCE(submitted_at, created_at)
		FROM rfq_quotes WHERE rfq_id::text = $1 AND ($2 = '' OR vendor_id::text = $2)
		ORDER BY created_at DESC, id DESC`, rfqID, vendorID)
	if err != nil {
		return nil, err
	}
	out := []models.RfqQuote{}
	ids := []string{}
	for rows.Next() {
		var qt models.RfqQuote
		var amount float64
		var created, submitted time.Time
		if err := rows.Scan(&qt.ID, &qt.DocNo, &qt.RfqID, &qt.VendorID, &amount, &qt.Currency, &qt.Notes, &created, &qt.CreatedBy,
			&qt.SubmittedBy, &submitted); err != nil {
			rows.Close()
			return nil, err
		}
		qt.Amount = &amount
		qt.CreatedAt = created.UTC().Format(time.RFC3339)
		qt.SubmittedAt = submitted.UTC().Format(time.RFC3339)
		qt.Lines = []models.RfqQuoteLine{}
		out = append(out, qt)
		ids = append(ids, qt.ID)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(ids) == 0 {
		return out, err
	}
	lrows, err := q.Query(ctx, `
		SELECT ql.quote_id::text, ql.rfq_line_id::text, ql.unit_price, ql.qty, ql.lead_time_days, ql.no_bid
		FROM rfq_quote_lines ql JOIN rfq_lines rl ON rl.id = ql.rfq_line_id
		WHERE ql.quote_id::text = ANY($1) ORDER BY ql.quote_id, rl.line_no`, ids)
	if err != nil {
		return nil, err
	}
	defer lrows.Close()
	by := map[string][]models.RfqQuoteLine{}
	for lrows.Next() {
		var qid string
		var l models.RfqQuoteLine
		var price float64
		if err := lrows.Scan(&qid, &l.RfqLineID, &price, &l.Qty, &l.LeadTimeDays, &l.NoBid); err != nil {
			return nil, err
		}
		if !l.NoBid {
			l.UnitPrice = &price
		}
		by[qid] = append(by[qid], l)
	}
	if err := lrows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if ls, ok := by[out[i].ID]; ok {
			out[i].Lines = ls
		}
	}
	return out, nil
}

// maskQuotes hides prices on a sealed RFQ's quotes (the buyer view).
func maskQuotes(st rfqState, quotes []models.RfqQuote, now time.Time) {
	until := st.sealedUntil(now)
	if !st.sealedAt(now) {
		return
	}
	for i := range quotes {
		quotes[i].Amount = nil
		quotes[i].SealedUntil = until
		for j := range quotes[i].Lines {
			quotes[i].Lines[j].UnitPrice = nil
		}
	}
}

// ListRfqQuotes returns all quotes recorded against an RFQ, newest first. On a
// sealed RFQ before its due date the prices are null and sealedUntil is set.
func (p *Procurement) ListRfqQuotes(ctx context.Context, rfqID string) ([]models.RfqQuote, error) {
	rfqID = strings.TrimSpace(rfqID)
	if rfqID == "" {
		return nil, fmt.Errorf("%w: rfqId is required", ErrInvalidArgument)
	}
	st, err := loadRfqState(ctx, p.pool, rfqID, false)
	if err != nil {
		return nil, err
	}
	quotes, err := loadQuotes(ctx, p.pool, rfqID, "")
	if err != nil {
		return nil, err
	}
	maskQuotes(st, quotes, time.Now().UTC())
	return quotes, nil
}

// saveQuote validates a quote body against the RFQ and writes it: a new quote
// when quoteID is "", else replaces that quote's header and lines.
func (p *Procurement) saveQuote(ctx context.Context, tx pgx.Tx, st rfqState, quoteID string, in QuoteInput, submittedBy, actor string) (string, float64, error) {
	now := time.Now().UTC()
	currency := currencyOrBase(in.Currency)
	type rl struct{ qty float64 }
	rows, err := tx.Query(ctx, `SELECT id::text, qty FROM rfq_lines WHERE rfq_id::text = $1`, st.id)
	if err != nil {
		return "", 0, err
	}
	rfqLines := map[string]rl{}
	for rows.Next() {
		var id string
		var r rl
		if err := rows.Scan(&id, &r.qty); err != nil {
			rows.Close()
			return "", 0, err
		}
		rfqLines[id] = r
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", 0, err
	}

	amount := in.Amount
	lines := in.Lines
	if len(rfqLines) > 0 {
		if len(lines) == 0 {
			return "", 0, fmt.Errorf("%w: a quote on this RFQ needs lines (rfqLineId, unitPrice, qty)", ErrInvalidArgument)
		}
		seen := map[string]bool{}
		bid := false
		amount = 0
		for i := range lines {
			ln := &lines[i]
			ln.RfqLineID = strings.TrimSpace(ln.RfqLineID)
			r, ok := rfqLines[ln.RfqLineID]
			if !ok {
				return "", 0, fmt.Errorf("%w: quote line %d: rfqLineId %q is not a line of this RFQ", ErrInvalidArgument, i+1, ln.RfqLineID)
			}
			if seen[ln.RfqLineID] {
				return "", 0, fmt.Errorf("%w: quote line %d repeats rfqLineId %s", ErrInvalidArgument, i+1, ln.RfqLineID)
			}
			seen[ln.RfqLineID] = true
			if ln.NoBid {
				if ln.UnitPrice != 0 {
					return "", 0, fmt.Errorf("%w: quote line %d is a no-bid; leave its price empty", ErrInvalidArgument, i+1)
				}
				ln.Qty, ln.LeadTimeDays = 0, nil
				continue
			}
			bid = true
			if ln.UnitPrice < 0 || ln.Qty < 0 {
				return "", 0, fmt.Errorf("%w: quote line %d: unitPrice and qty cannot be negative", ErrInvalidArgument, i+1)
			}
			if ln.Qty == 0 {
				ln.Qty = r.qty
			}
			if ln.LeadTimeDays != nil && *ln.LeadTimeDays < 0 {
				return "", 0, fmt.Errorf("%w: quote line %d: leadTimeDays cannot be negative", ErrInvalidArgument, i+1)
			}
			amount += ln.UnitPrice * ln.Qty
		}
		if !bid {
			return "", 0, fmt.Errorf("%w: a quote needs a price on at least one line; to decline the whole RFQ, send no quote", ErrInvalidArgument)
		}
	} else if len(lines) > 0 {
		return "", 0, fmt.Errorf("%w: this RFQ has no lines; send amount instead", ErrInvalidArgument)
	} else if amount < 0 {
		return "", 0, fmt.Errorf("%w: amount cannot be negative", ErrInvalidArgument)
	}

	if quoteID == "" {
		if _, err := insertWithPlainDocNo(ctx, tx, "QT", rfqQuotesDocNoKey, func(q pgx.Tx, docNo string) error {
			return q.QueryRow(ctx, `
				INSERT INTO rfq_quotes (rfq_id, vendor_id, amount, currency, notes, created_at, created_by, doc_no, submitted_by, submitted_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$6) RETURNING id::text`,
				st.id, strings.TrimSpace(in.VendorID), amount, currency, strings.TrimSpace(in.Notes), now, actor, docNo, submittedBy,
			).Scan(&quoteID)
		}); err != nil {
			return "", 0, err
		}
	} else {
		if _, err := tx.Exec(ctx, `
			UPDATE rfq_quotes SET amount = $2, currency = $3, notes = $4, submitted_at = $5 WHERE id::text = $1`,
			quoteID, amount, currency, strings.TrimSpace(in.Notes), now); err != nil {
			return "", 0, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM rfq_quote_lines WHERE quote_id::text = $1`, quoteID); err != nil {
			return "", 0, err
		}
	}
	for _, ln := range lines {
		if _, err := tx.Exec(ctx, `
			INSERT INTO rfq_quote_lines (quote_id, rfq_line_id, unit_price, qty, lead_time_days, no_bid) VALUES ($1,$2,$3,$4,$5,$6)`,
			quoteID, ln.RfqLineID, ln.UnitPrice, ln.Qty, ln.LeadTimeDays, ln.NoBid); err != nil {
			return "", 0, err
		}
	}
	// The audit trail is visible to buyers, so a sealed quote's price stays
	// out of it.
	detail := fmt.Sprintf("rfq=%s vendor=%s by=%s", st.id, strings.TrimSpace(in.VendorID), submittedBy)
	if !st.sealedAt(now) {
		detail += fmt.Sprintf(" amount=%.2f %s", amount, currency)
	}
	if actor == "" {
		actor = "unknown"
	}
	if err := p.auditTx(ctx, tx, actor, "quote", quoteID, detail); err != nil {
		return "", 0, err
	}
	return quoteID, amount, nil
}

// CreateRfqQuote records a buyer-entered quote against an open RFQ. Refused
// (409) after the due date or once the RFQ has left Open; the vendor must be
// one of those invited (when the RFQ names any).
func (p *Procurement) CreateRfqQuote(ctx context.Context, rfqID string, in QuoteInput, auditUser string) (*models.RfqQuote, error) {
	rfqID = strings.TrimSpace(rfqID)
	in.VendorID = strings.TrimSpace(in.VendorID)
	if rfqID == "" || in.VendorID == "" {
		return nil, fmt.Errorf("%w: rfqId and vendorId are required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	st, err := loadRfqState(ctx, tx, rfqID, true)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if err := st.assertQuotable(now); err != nil {
		return nil, err
	}
	if len(st.invited) > 0 && !st.invites(in.VendorID) {
		return nil, fmt.Errorf("%w: vendor %s was not invited to RFQ %s", ErrInvalidArgument, in.VendorID, rfqID)
	}
	if err := assertNoBuyerQuote(ctx, tx, st.id, in.VendorID); err != nil {
		return nil, err
	}
	id, _, err := p.saveQuote(ctx, tx, st, "", in, "buyer", auditUser)
	if err != nil {
		return nil, err
	}
	quotes, err := loadQuotes(ctx, tx, rfqID, in.VendorID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	for _, q := range quotes {
		if q.ID == id {
			one := []models.RfqQuote{q}
			maskQuotes(st, one, now)
			return &one[0], nil
		}
	}
	return nil, ErrNotFound
}

// ---- supplier portal -------------------------------------------------------

// PortalVendorID resolves the vendor linked to a portal user (ErrNotFound when
// none is linked).
func (p *Procurement) PortalVendorID(ctx context.Context, platformUserID string) (string, error) {
	var id string
	err := p.pool.QueryRow(ctx, `SELECT id::text FROM vendors WHERE platform_user_id::text = $1`, strings.TrimSpace(platformUserID)).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return id, err
}

// PortalRfq is an RFQ as the invited vendor sees it: no other bidders, no
// invite list, and only its own quote (with its own prices).
type PortalRfq struct {
	ID          string           `json:"id"`
	DocNo       string           `json:"docNo"`
	Title       string           `json:"title"`
	DueDate     string           `json:"dueDate"`
	Status      string           `json:"status"`
	Sealed      bool             `json:"sealed"`
	Open        bool             `json:"open"`
	Lines       []models.RfqLine `json:"lines"`
	MyQuote     *models.RfqQuote `json:"myQuote,omitempty"`
	SealedUntil *string          `json:"sealedUntil"`
}

func (p *Procurement) portalRfq(ctx context.Context, q querier, r models.Rfq, vendorID string) (PortalRfq, error) {
	out := PortalRfq{ID: r.ID, DocNo: r.DocNo, Title: r.Title, DueDate: r.DueDate, Status: r.Status, Sealed: r.Sealed,
		Lines: r.Lines, SealedUntil: r.SealedUntil}
	st, err := loadRfqState(ctx, q, r.ID, false)
	if err != nil {
		return out, err
	}
	out.Open = st.assertQuotable(time.Now().UTC()) == nil
	quotes, err := loadQuotes(ctx, q, r.ID, vendorID)
	if err != nil {
		return out, err
	}
	for i := range quotes {
		if quotes[i].SubmittedBy == "vendor" || out.MyQuote == nil {
			qt := quotes[i]
			out.MyQuote = &qt
			if qt.SubmittedBy == "vendor" {
				break
			}
		}
	}
	return out, nil
}

// ListPortalRfqs lists the RFQs a vendor is invited to, newest first.
func (p *Procurement) ListPortalRfqs(ctx context.Context, vendorID string) ([]PortalRfq, error) {
	rows, err := p.pool.Query(ctx, `SELECT `+rfqSelectCols+` FROM rfqs WHERE $1::uuid = ANY(invited_vendor_ids)
		ORDER BY due_date DESC NULLS LAST, created_at DESC, id LIMIT 200`, vendorID)
	if err != nil {
		return nil, err
	}
	var rfqs []models.Rfq
	for rows.Next() {
		r, err := scanRfq(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		rfqs = append(rfqs, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if err := attachRfqLines(ctx, p.pool, rfqs); err != nil {
		return nil, err
	}
	out := []PortalRfq{}
	for _, r := range rfqs {
		pr, err := p.portalRfq(ctx, p.pool, r, vendorID)
		if err != nil {
			return nil, err
		}
		out = append(out, pr)
	}
	return out, nil
}

// GetPortalRfq returns one RFQ for an invited vendor; ErrForbidden otherwise.
func (p *Procurement) GetPortalRfq(ctx context.Context, vendorID, rfqID string) (*PortalRfq, error) {
	st, err := loadRfqState(ctx, p.pool, rfqID, false)
	if err != nil {
		return nil, err
	}
	if !st.invites(vendorID) {
		return nil, fmt.Errorf("%w: your company is not invited to this RFQ", ErrForbidden)
	}
	r, err := readRfq(ctx, p.pool, st.id)
	if err != nil {
		return nil, err
	}
	pr, err := p.portalRfq(ctx, p.pool, *r, vendorID)
	if err != nil {
		return nil, err
	}
	return &pr, nil
}

// SubmitVendorQuote creates or replaces the vendor's own quote through the
// portal: 403 when not invited, 409 after the due date or once the RFQ left
// Open.
func (p *Procurement) SubmitVendorQuote(ctx context.Context, vendorID, rfqID string, in QuoteInput, actor string) (*PortalRfq, error) {
	in.VendorID = strings.TrimSpace(vendorID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	st, err := loadRfqState(ctx, tx, rfqID, true)
	if err != nil {
		return nil, err
	}
	if !st.invites(in.VendorID) {
		return nil, fmt.Errorf("%w: your company is not invited to this RFQ", ErrForbidden)
	}
	if err := st.assertQuotable(time.Now().UTC()); err != nil {
		return nil, err
	}
	var existing string
	if err := tx.QueryRow(ctx, `
		SELECT id::text FROM rfq_quotes WHERE rfq_id::text = $1 AND vendor_id::text = $2 AND submitted_by = 'vendor' FOR UPDATE`,
		st.id, in.VendorID).Scan(&existing); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if _, _, err := p.saveQuote(ctx, tx, st, existing, in, "vendor", actor); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetPortalRfq(ctx, in.VendorID, st.id)
}

// ---- evaluation and award --------------------------------------------------

// RfqEvaluation compares the quotes on an unsealed RFQ.
type RfqEvaluation struct {
	Lines  []EvalLine  `json:"lines"`
	Quotes []EvalQuote `json:"quotes"`
	// Quorum is how many quotes counted against the minimum the rule asks for.
	Quorum QuorumInfo `json:"quorum"`
}

// EvalLine is one RFQ line with every offer for it.
type EvalLine struct {
	RfqLineID     string      `json:"rfqLineId"`
	Description   string      `json:"description"`
	Qty           float64     `json:"qty"`
	Offers        []EvalOffer `json:"offers"`
	LowestQuoteID *string     `json:"lowestQuoteId"`
}

// EvalOffer is one quote's price for a line.
type EvalOffer struct {
	QuoteID      string  `json:"quoteId"`
	VendorID     string  `json:"vendorId"`
	UnitPrice    float64 `json:"unitPrice"`
	Qty          float64 `json:"qty"`
	LeadTimeDays *int    `json:"leadTimeDays"`
}

// EvalQuote is one quote's total, its rank (1 = cheapest, in base currency)
// and the vendor's quality acceptance rate from quality control (033).
type EvalQuote struct {
	QuoteID       string   `json:"quoteId"`
	VendorID      string   `json:"vendorId"`
	Amount        float64  `json:"amount"`
	Currency      string   `json:"currency"`
	BaseAmount    *float64 `json:"baseAmount"`
	QualityScore  *float64 `json:"qualityScore"`
	QualityStatus string   `json:"qualityStatus"`
	Rank          int      `json:"rank"`
}

// EvaluateRfq builds the comparison. 409 while the RFQ is sealed.
func (p *Procurement) EvaluateRfq(ctx context.Context, rfqID string) (*RfqEvaluation, error) {
	st, err := loadRfqState(ctx, p.pool, rfqID, false)
	if err != nil {
		return nil, err
	}
	if st.sealedAt(time.Now().UTC()) {
		return nil, fmt.Errorf("%w: RFQ is sealed until %s", ErrConflict, deref(st.sealedUntil(time.Now().UTC())))
	}
	r, err := readRfq(ctx, p.pool, st.id)
	if err != nil {
		return nil, err
	}
	quotes, err := loadQuotes(ctx, p.pool, st.id, "")
	if err != nil {
		return nil, err
	}
	// Base-currency factor per quote, so ranks compare like with like.
	factor := map[string]float64{}
	out := &RfqEvaluation{Lines: []EvalLine{}, Quotes: []EvalQuote{}}
	if out.Quorum, err = p.quorumInfo(ctx, p.pool, st.id); err != nil {
		return nil, err
	}
	for _, q := range quotes {
		eq := EvalQuote{QuoteID: q.ID, VendorID: q.VendorID, Amount: *q.Amount, Currency: q.Currency}
		f, ok, err := fxRateToBaseQ(ctx, p.pool, q.Currency)
		if err != nil {
			return nil, err
		}
		if ok {
			b := eq.Amount * f
			eq.BaseAmount = &b
			factor[q.ID] = f
		} else {
			factor[q.ID] = 1
		}
		if err := p.pool.QueryRow(ctx, `SELECT qc_acceptance_rate, quality_status FROM vendors WHERE id::text = $1`, q.VendorID).
			Scan(&eq.QualityScore, &eq.QualityStatus); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		out.Quotes = append(out.Quotes, eq)
	}
	sort.SliceStable(out.Quotes, func(i, j int) bool {
		a, b := out.Quotes[i].Amount*factor[out.Quotes[i].QuoteID], out.Quotes[j].Amount*factor[out.Quotes[j].QuoteID]
		return a < b
	})
	for i := range out.Quotes {
		out.Quotes[i].Rank = i + 1
	}
	for _, l := range r.Lines {
		el := EvalLine{RfqLineID: l.ID, Description: l.Description, Qty: l.Qty, Offers: []EvalOffer{}}
		best := -1.0
		for _, q := range quotes {
			for _, ql := range q.Lines {
				if ql.RfqLineID != l.ID || ql.Qty <= 0 {
					continue
				}
				el.Offers = append(el.Offers, EvalOffer{QuoteID: q.ID, VendorID: q.VendorID, UnitPrice: *ql.UnitPrice, Qty: ql.Qty, LeadTimeDays: ql.LeadTimeDays})
				if v := *ql.UnitPrice * factor[q.ID]; best < 0 || v < best {
					best = v
					id := q.ID
					el.LowestQuoteID = &id
				}
			}
		}
		out.Lines = append(out.Lines, el)
	}
	return out, nil
}

// AwardRfq awards a winning quote and converts it into a purchase order whose
// lines are the quote's lines (item, qty offered, unit price). The winner is
// quoteID, or vendorID's latest quote. justification is required and stored.
// Refused while the RFQ is sealed (409), for a suspended supplier, and when
// the source requisition is not approved. The PO inherits the RFQ's
// requisition and a budget (explicit budgetID, else the requisition's), takes
// its initial status from the approval threshold, and the RFQ is marked
// Awarded. Payment terms agreed at award travel onto the PO. All in one
// transaction.
func (p *Procurement) AwardRfq(ctx context.Context, rfqID, quoteID, vendorID, justification, budgetID string, expectedDate *time.Time, auditUser string, paymentTerms ...POPaymentTerms) (*models.Po, error) {
	rfqID = strings.TrimSpace(rfqID)
	if rfqID == "" {
		return nil, fmt.Errorf("%w: rfqId is required", ErrInvalidArgument)
	}
	quoteID = strings.TrimSpace(quoteID)
	vendorID = strings.TrimSpace(vendorID)
	justification = strings.TrimSpace(justification)
	if quoteID == "" && vendorID == "" {
		return nil, fmt.Errorf("%w: quoteId or vendorId is required to award", ErrInvalidArgument)
	}
	if justification == "" {
		return nil, fmt.Errorf("%w: justification is required to award", ErrInvalidArgument)
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	st, err := loadRfqState(ctx, tx, rfqID, true)
	if err != nil {
		return nil, err
	}
	if s := strings.ToLower(strings.TrimSpace(st.status)); s == "awarded" || s == "cancelled" {
		return nil, fmt.Errorf("%w: RFQ %s is already %s", ErrInvalidArgument, rfqID, st.status)
	}
	now := docNow().UTC()
	if st.sealedAt(now) {
		return nil, fmt.Errorf("%w: RFQ is sealed until %s; it can be awarded after evaluation", ErrConflict, deref(st.sealedUntil(now)))
	}

	quotes, err := loadQuotes(ctx, tx, st.id, "")
	if err != nil {
		return nil, err
	}
	var win *models.RfqQuote
	for i := range quotes { // newest first
		if (quoteID != "" && quotes[i].ID == quoteID) || (quoteID == "" && quotes[i].VendorID == vendorID) {
			win = &quotes[i]
			break
		}
	}
	if win == nil {
		return nil, fmt.Errorf("%w: no matching quote to award for RFQ %s", ErrNotFound, rfqID)
	}

	if suspended, err := supplierSuspended(ctx, tx, win.VendorID); err != nil {
		return nil, err
	} else if suspended {
		return nil, ErrSupplierSuspended
	}
	if st.requisitionID != nil {
		if err := assertRequisitionOrderable(ctx, tx, *st.requisitionID); err != nil {
			return nil, err
		}
	}

	// PO lines from the quote lines; every awarded line needs an item.
	var poLines []models.PoLine
	if len(win.Lines) > 0 {
		items := map[string]*string{}
		rows, err := tx.Query(ctx, `SELECT id::text, item_id::text, line_no FROM rfq_lines WHERE rfq_id::text = $1`, st.id)
		if err != nil {
			return nil, err
		}
		nos := map[string]int{}
		for rows.Next() {
			var id string
			var item *string
			var no int
			if err := rows.Scan(&id, &item, &no); err != nil {
				rows.Close()
				return nil, err
			}
			items[id], nos[id] = item, no
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
		for _, ql := range win.Lines {
			if ql.Qty <= 0 {
				continue
			}
			item := items[ql.RfqLineID]
			if item == nil || *item == "" {
				return nil, fmt.Errorf("%w: RFQ line %d has no catalogue item; link one before awarding", ErrInvalidArgument, nos[ql.RfqLineID])
			}
			poLines = append(poLines, models.PoLine{ItemID: *item, Qty: ql.Qty, Price: *ql.UnitPrice})
		}
		if len(poLines) == 0 {
			return nil, fmt.Errorf("%w: the winning quote offers no line", ErrInvalidArgument)
		}
	}
	total := *win.Amount
	if len(poLines) > 0 {
		total = 0
		for _, l := range poLines {
			total += l.Qty * l.Price
		}
	}

	// The minimum number of quotes, and the requisition's lock before an order
	// is pointed at it.
	baseTotal, err := p.baseOf(ctx, tx, money(total), currencyOrBase(win.Currency))
	rated := !errors.Is(err, ErrNoFXRate)
	if err != nil && rated {
		return nil, err
	}
	warnings, counted, required, err := p.checkQuorum(ctx, tx, st.id, baseTotal, rated, justification, auditUser)
	if err != nil {
		return nil, err
	}
	if err := lockRequisition(ctx, tx, deref(st.requisitionID)); err != nil {
		return nil, err
	}

	// Budget: explicit wins, else inherit the source requisition's budget.
	budgetID = strings.TrimSpace(budgetID)
	if budgetID == "" && st.requisitionID != nil {
		var reqBudget *string
		if err := tx.QueryRow(ctx, `SELECT budget_id::text FROM requisitions WHERE id::text = $1`, *st.requisitionID).Scan(&reqBudget); err != nil && err != pgx.ErrNoRows {
			return nil, err
		} else if reqBudget != nil {
			budgetID = strings.TrimSpace(*reqBudget)
		}
	}

	createdDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	status, err := p.poInitialStatus(ctx, tx, total, win.Currency)
	if err != nil {
		return nil, err
	}
	title := strings.TrimSpace(st.title)
	if title == "" {
		title = "Awarded from " + rfqID
	}
	var poID string
	if _, err := insertWithDocNo(ctx, tx, docKindPurchaseOrder, now, purchaseOrdersDocNoKey, func(q pgx.Tx, docNo string) error {
		return q.QueryRow(ctx, `
			INSERT INTO purchase_orders (doc_no, vendor_id, title, total, currency, status, created_at, expected_date, budget_id, requisition_id, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,NULLIF($9,'')::uuid,$10::uuid,$11) RETURNING id::text`,
			docNo, win.VendorID, title, total, currencyOrBase(win.Currency), status, createdDay, expectedDate, budgetID, st.requisitionID, auditUser,
		).Scan(&poID)
	}); err != nil {
		return nil, err
	}
	for _, l := range poLines {
		if _, err := tx.Exec(ctx, `INSERT INTO po_lines (po_id, item_id, qty, unit_price) VALUES ($1,$2,$3,$4)`, poID, l.ItemID, l.Qty, l.Price); err != nil {
			return nil, err
		}
	}
	// Payment terms agreed at award travel onto the PO it raises.
	if err := applyPOPaymentTerms(ctx, tx, poID, firstTerms(paymentTerms)); err != nil {
		return nil, err
	}
	contractWarn, err := p.awardContractRules(ctx, tx, poID, win.VendorID, currencyOrBase(win.Currency), total, poLines, createdDay, auditUser)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, contractWarn...)
	over, err := p.checkRequisitionOverage(ctx, tx, deref(st.requisitionID), auditUser)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, over...)
	if err := recordAward(ctx, tx, st.id, "single", win.ID, win.VendorID, poID, nil, counted, required, auditUser); err != nil {
		return nil, err
	}
	if err := p.noteIfNotTopScored(ctx, tx, st, []string{win.ID}, auditUser); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE vendors SET open_pos = open_pos + 1 WHERE id::text = $1`, win.VendorID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE rfqs SET winner_vendor_id = $2::uuid, status = 'Awarded', awarded_at = $3, award_justification = $4, awarded_quote_id = $5::uuid
		WHERE id::text = $1`, st.id, win.VendorID, now, justification, win.ID); err != nil {
		return nil, err
	}
	// Advance the source requisition to Ordered, mirroring CreatePurchaseOrder.
	if st.requisitionID != nil && strings.TrimSpace(*st.requisitionID) != "" {
		if _, err := tx.Exec(ctx, `UPDATE requisitions SET status = 'Ordered' WHERE id::text = $1`, *st.requisitionID); err != nil {
			return nil, err
		}
	}
	if auditUser == "" {
		auditUser = "unknown"
	}
	if err := p.auditTx(ctx, tx, auditUser, "award", st.id,
		fmt.Sprintf("winner=%s quote=%s po=%s amount=%.2f %s; justification: %s", win.VendorID, win.ID, poID, total, win.Currency, justification)); err != nil {
		return nil, err
	}
	// Stage 2: book the firm encumbrance for the awarded PO (liquidating the
	// source requisition's pre-encumbrance when present).
	if err := p.applyPOEncumbrance(ctx, tx, poID, budgetID, deref(st.requisitionID), money(total)); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	po, err := p.GetPurchaseOrder(ctx, poID)
	if err == nil {
		po.Warnings = warnings
	}
	return po, err
}

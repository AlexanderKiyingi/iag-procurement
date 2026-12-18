package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
)

// Fleet fuel history back-fill.
//
// Procurement's fleet bridge was off while fleet raised, approved and filled
// fuel requests, so none of them became requisitions and the FLEET envelopes
// never saw the spend. Fleet republishes each past request as one
// fleet.fuel.request_snapshot carrying its final state, and
// BackfillFleetFuelRequest makes procurement match it:
//
//	fulfilled -> "Fulfilled", the fill's amount added to spent on the FLEET
//	             envelope of the fill's own month (only if that month's
//	             envelope exists and is still open)
//	approved  -> "Approved for Procurement", holding its estimate on the
//	             current open FLEET envelope; if that is impossible (no
//	             envelope, over budget, no FX rate) it stays "Pending
//	             Approval" for the desks, with the reason noted
//	rejected  -> "Rejected", no money
//	cancelled -> "Cancelled", no money
//
// A requisition already on file for the request (imported live after the
// bridge was switched on) is not recreated: the snapshot moves it forward
// through the same settle / withdraw transitions the live events use, so
// applying a snapshot twice, or after the live event, changes nothing.
//
// Every historical fuel request is charged to FLEET, whoever raised it; the
// requesting department is kept in the justification.

// BackfillDept is the department every back-filled fuel requisition is charged to.
const BackfillDept = "FLEET"

// FleetFuelSnapshot is one past fleet fuel request in its final state.
type FleetFuelSnapshot struct {
	RequestID, RequestNo, Status string
	Dept, Requester              string
	VehicleID, Station, Purpose  string
	ApprovedBy, Currency         string
	Litres, EstTotal             float64
	RaisedAt, ApprovedAt         time.Time
	Fill                         *FleetFuelSnapshotFill
}

// FleetFuelSnapshotFill is the fill that fulfilled a request.
type FleetFuelSnapshotFill struct {
	RecordID, FillNo, DocumentRef string
	Date                          time.Time
	Total, Litres                 float64
}

// Back-fill outcomes.
const (
	BackfillCreated   = "created"   // a new back-dated requisition
	BackfillSettled   = "settled"   // an existing one moved to Fulfilled
	BackfillWithdrawn = "withdrawn" // an existing one moved to Cancelled
	BackfillUnchanged = "unchanged" // nothing to do
)

// BackfillResult says what a snapshot did.
type BackfillResult struct {
	Outcome       string
	RequisitionID string
	Status        string
	// Note is what could not be done (spend not booked, no hold), empty when
	// everything was. It is also stored on the requisition for the report.
	Note string
}

// BackfillFleetFuelRequest applies one snapshot. See the file comment.
func (p *Procurement) BackfillFleetFuelRequest(ctx context.Context, s FleetFuelSnapshot) (BackfillResult, error) {
	ref := strings.TrimSpace(s.RequestID)
	if ref == "" {
		return BackfillResult{}, fmt.Errorf("%w: requestId is required", ErrInvalidArgument)
	}
	status := strings.ToLower(strings.TrimSpace(s.Status))
	switch status {
	case "fulfilled", "approved", "rejected", "cancelled":
	default:
		// Still waiting in fleet: the live approval event brings it in.
		return BackfillResult{Outcome: BackfillUnchanged, Note: "status " + s.Status + " is not history"}, nil
	}

	var existing string
	err := p.pool.QueryRow(ctx, `
		SELECT id::text FROM requisitions WHERE origin_system = $1 AND origin_ref = $2`,
		fleetOrigin, ref).Scan(&existing)
	switch {
	case err == nil:
		return p.advanceExistingFleetRequisition(ctx, existing, s)
	case !errors.Is(err, pgx.ErrNoRows):
		return BackfillResult{}, err
	}

	res, err := p.createBackfilledFleetRequisition(ctx, s)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		// The live import got there first.
		if err := p.pool.QueryRow(ctx, `
			SELECT id::text FROM requisitions WHERE origin_system = $1 AND origin_ref = $2`,
			fleetOrigin, ref).Scan(&existing); err != nil {
			return BackfillResult{}, err
		}
		return p.advanceExistingFleetRequisition(ctx, existing, s)
	}
	return res, err
}

// advanceExistingFleetRequisition moves a requisition that is already on file
// to the snapshot's state through the live transitions, which are idempotent.
func (p *Procurement) advanceExistingFleetRequisition(ctx context.Context, id string, s FleetFuelSnapshot) (BackfillResult, error) {
	res := BackfillResult{Outcome: BackfillUnchanged, RequisitionID: id}
	switch strings.ToLower(strings.TrimSpace(s.Status)) {
	case "fulfilled":
		if s.Fill == nil {
			break
		}
		done, err := p.SettleFleetFuelRequisition(ctx, FleetFuelSettlement{
			OriginRef: s.RequestID, DocumentRef: s.Fill.DocumentRef,
			Amount: s.Fill.Total, Currency: s.Currency,
		})
		if err != nil {
			return res, err
		}
		if done {
			res.Outcome = BackfillSettled
		}
	case "cancelled", "rejected":
		done, err := p.WithdrawFleetFuelRequisition(ctx, s.RequestID, fleetOrigin)
		if err != nil {
			return res, err
		}
		if done {
			res.Outcome = BackfillWithdrawn
		}
	}
	if err := p.pool.QueryRow(ctx, `SELECT status FROM requisitions WHERE id = $1`, id).Scan(&res.Status); err != nil {
		return res, err
	}
	return res, nil
}

func (p *Procurement) createBackfilledFleetRequisition(ctx context.Context, s FleetFuelSnapshot) (BackfillResult, error) {
	ref := strings.TrimSpace(s.RequestID)
	state := strings.ToLower(strings.TrimSpace(s.Status))
	raised := s.RaisedAt
	if raised.IsZero() {
		raised = s.ApprovedAt
	}
	if raised.IsZero() && s.Fill != nil {
		raised = s.Fill.Date
	}
	if raised.IsZero() {
		raised = docNow()
	}
	raised = raised.UTC()
	createdDay := time.Date(raised.Year(), raised.Month(), raised.Day(), 0, 0, 0, 0, time.UTC)

	currency := currencyOrBase(s.Currency)
	total := s.EstTotal
	if total < 0 {
		total = 0
	}
	title := backfillTitle(s)
	justification := backfillJustification(s)

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return BackfillResult{}, err
	}
	defer tx.Rollback(ctx)

	// Inserted as "Pending Approval" with no budget, then moved to its final
	// state below, so the budget helpers see the same row they always do.
	var id string
	docNo, err := insertWithDocNo(ctx, tx, docKindRequisition, raised, requisitionsDocNoKey, func(q pgx.Tx, docNo string) error {
		return q.QueryRow(ctx, `
			INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, total, currency,
			                          justification, origin_system, origin_ref, backfilled_at)
			VALUES ($1,$2,$3,$4,'Medium','Pending Approval',$5,$6,$7,$8,$9,$10,NOW()) RETURNING id`,
			docNo, title, BackfillDept, strings.TrimSpace(s.Requester), createdDay, total, currency,
			justification, fleetOrigin, ref,
		).Scan(&id)
	})
	if err != nil {
		return BackfillResult{}, err
	}

	res := BackfillResult{Outcome: BackfillCreated, RequisitionID: id}
	var budgetID string
	switch state {
	case "fulfilled":
		res.Status = FleetFuelStatusFulfilled
		budgetID, res.Note, err = p.bookBackfilledSpend(ctx, tx, s)
	case "approved":
		budgetID, res.Status, res.Note, err = p.holdBackfilledApproval(ctx, tx, id, total)
	case "rejected":
		res.Status = "Rejected"
	case "cancelled":
		res.Status = FleetFuelStatusCancelled
	}
	if err != nil {
		return BackfillResult{}, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE requisitions SET status = $2, budget_id = NULLIF($3,'')::uuid, backfill_note = $4 WHERE id = $1`,
		id, res.Status, budgetID, res.Note); err != nil {
		return BackfillResult{}, err
	}
	detail := fmt.Sprintf("fleet fuel request %s %s (%s) back-filled as %s, raised %s, %s %.2f %s",
		ref, strings.TrimSpace(s.RequestNo), state, docNo, createdDay.Format("2006-01-02"),
		"estimate", total, currency)
	if res.Note != "" {
		detail += "; " + res.Note
	}
	if err := p.auditTx(ctx, tx, fleetOrigin, "procurement.request.backfill", id, detail); err != nil {
		return BackfillResult{}, err
	}
	return res, tx.Commit(ctx)
}

// bookBackfilledSpend adds a past fill to spent on the FLEET envelope of the
// fill's month. It returns the envelope charged ("" when none) and a note
// when the spend could not be booked.
func (p *Procurement) bookBackfilledSpend(ctx context.Context, tx pgx.Tx, s FleetFuelSnapshot) (string, string, error) {
	if s.Fill == nil || s.Fill.Total <= 0 {
		return "", "fulfilled in fleet with no fill amount on record; no spend booked", nil
	}
	when := s.Fill.Date
	if when.IsZero() {
		when = s.ApprovedAt
	}
	if when.IsZero() {
		when = s.RaisedAt
	}
	period := when.UTC().Format("2006-01")
	budgetID, err := p.backfillEnvelopeForPeriod(ctx, tx, period)
	if err != nil {
		return "", "", err
	}
	if budgetID == "" {
		return "", fmt.Sprintf("no open %s budget for %s; spend of %.2f %s (%s) not booked to a budget",
			BackfillDept, period, s.Fill.Total, currencyOrBase(s.Currency), s.Fill.DocumentRef), nil
	}
	amount := money(s.Fill.Total)
	if cur := currencyOrBase(s.Currency); !strings.EqualFold(cur, BaseCurrency()) {
		rate, ok, err := p.lookupFXRateToBase(ctx, tx, cur)
		if err != nil {
			return "", "", err
		}
		if !ok {
			return budgetID, fmt.Sprintf("no %s→%s rate; spend of %.2f %s (%s) not booked",
				cur, BaseCurrency(), s.Fill.Total, cur, s.Fill.DocumentRef), nil
		}
		amount = toBaseAmount(amount, rate)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE budgets
		SET spent = spent + $2,
		    remaining = allocated - pre_committed - committed - (spent + $2)
		WHERE id = $1`, budgetID, amount); err != nil {
		return "", "", err
	}
	return budgetID, "", p.enqueueBudgetCommitmentSnapshot(ctx, tx, budgetID)
}

// backfillEnvelopeForPeriod finds the open FLEET envelope for exactly one
// month: a finance-mirrored one first (on the default account when one is
// configured), then a procurement-only one. "" when there is none.
func (p *Procurement) backfillEnvelopeForPeriod(ctx context.Context, tx pgx.Tx, period string) (string, error) {
	account := DefaultBudgetAccount()
	for _, candidate := range deptMatchCandidates(BackfillDept) {
		var id string
		err := tx.QueryRow(ctx, `
			SELECT id::text FROM budgets
			WHERE dept ILIKE $1 AND period = $2 AND period_closed_at IS NULL
			ORDER BY
				CASE WHEN code LIKE 'FIN:%' AND $3 <> '' AND account_code = $3 THEN 0
				     WHEN code LIKE 'FIN:%' THEN 1
				     ELSE 2 END,
				remaining DESC, id
			LIMIT 1`, candidate, period, account).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	return "", nil
}

// holdBackfilledApproval reserves an approved-but-unfilled request's estimate
// on the current open FLEET envelope, as approval would have. When it cannot,
// the requisition waits at the desks instead, with the reason in the note.
func (p *Procurement) holdBackfilledApproval(ctx context.Context, tx pgx.Tx, id string, total float64) (budgetID, status, note string, err error) {
	budgetID, err = p.ResolveBudgetForDept(ctx, BackfillDept)
	if errors.Is(err, ErrNoBudget) {
		return "", "Pending Approval", "no open " + BackfillDept + " budget to hold it on; waiting for approval", nil
	}
	if err != nil {
		return "", "", "", err
	}
	if total <= 0 {
		return budgetID, "Pending Approval", "approved in fleet with no estimate; waiting for approval", nil
	}
	sp, err := tx.Begin(ctx) // savepoint: a refused hold must not undo the import
	if err != nil {
		return "", "", "", err
	}
	if _, err := sp.Exec(ctx, `UPDATE requisitions SET budget_id = $2::uuid WHERE id = $1`, id, budgetID); err != nil {
		_ = sp.Rollback(ctx)
		return "", "", "", err
	}
	herr := p.applyBudgetCommitment(ctx, sp, id, "approved", false, false, budgetID, decimal.NewFromFloat(total))
	if herr != nil {
		if rerr := sp.Rollback(ctx); rerr != nil {
			return "", "", "", rerr
		}
		if !errors.Is(herr, ErrInvalidArgument) {
			return "", "", "", herr
		}
		return budgetID, "Pending Approval", "could not hold it on the budget (" + herr.Error() + "); waiting for approval", nil
	}
	if err := sp.Commit(ctx); err != nil {
		return "", "", "", err
	}
	return budgetID, "Approved for Procurement", "", nil
}

func backfillTitle(s FleetFuelSnapshot) string {
	litres := s.Litres
	if s.Fill != nil && s.Fill.Litres > 0 {
		litres = s.Fill.Litres
	}
	label := strings.TrimSpace(s.RequestNo)
	if label == "" {
		label = strings.TrimSpace(s.VehicleID)
	}
	switch {
	case litres > 0 && label != "":
		return fmt.Sprintf("Fuel — %.2fL (%s)", litres, label)
	case label != "":
		return "Fuel — " + label
	default:
		return "Fuel request " + strings.TrimSpace(s.RequestID)
	}
}

func backfillJustification(s FleetFuelSnapshot) string {
	parts := []string{"Back-filled from fleet history"}
	if p := strings.TrimSpace(s.Purpose); p != "" {
		parts = append(parts, p)
	}
	if d := strings.TrimSpace(s.Dept); d != "" && !strings.EqualFold(d, BackfillDept) {
		parts = append(parts, "requested by "+d)
	}
	if a := strings.TrimSpace(s.ApprovedBy); a != "" {
		parts = append(parts, "approved in fleet by "+a)
	}
	if s.Fill != nil && strings.TrimSpace(s.Fill.FillNo) != "" {
		parts = append(parts, "fill "+strings.TrimSpace(s.Fill.FillNo))
	}
	return strings.Join(parts, "; ")
}

// FleetFuelBackfillReport is what GET /admin/fleet-fuel/backfill returns.
type FleetFuelBackfillReport struct {
	Total    int                     `json:"total"`
	ByStatus map[string]int          `json:"byStatus"`
	Notes    []FleetFuelBackfillNote `json:"needsAttention"`
}

// FleetFuelBackfillNote is a back-filled requisition with something not done.
type FleetFuelBackfillNote struct {
	DocNo     string  `json:"docNo"`
	Title     string  `json:"title"`
	Status    string  `json:"status"`
	CreatedAt string  `json:"createdAt"`
	Total     float64 `json:"total"`
	Currency  string  `json:"currency"`
	Note      string  `json:"note"`
}

// FleetFuelBackfill reports every back-filled requisition: counts by status,
// and the ones with a note (spend not booked, hold refused), oldest first.
func (p *Procurement) FleetFuelBackfill(ctx context.Context) (FleetFuelBackfillReport, error) {
	out := FleetFuelBackfillReport{ByStatus: map[string]int{}, Notes: []FleetFuelBackfillNote{}}
	rows, err := p.pool.Query(ctx, `
		SELECT status, COUNT(*) FROM requisitions
		WHERE backfilled_at IS NOT NULL GROUP BY status`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			rows.Close()
			return out, err
		}
		out.ByStatus[st] = n
		out.Total += n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}
	rows, err = p.pool.Query(ctx, `
		SELECT COALESCE(doc_no, ''), title, status, to_char(created_at, 'YYYY-MM-DD'),
		       total::float8, COALESCE(currency, ''), backfill_note
		FROM requisitions
		WHERE backfilled_at IS NOT NULL AND backfill_note <> ''
		ORDER BY created_at, doc_no`)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var n FleetFuelBackfillNote
		if err := rows.Scan(&n.DocNo, &n.Title, &n.Status, &n.CreatedAt, &n.Total, &n.Currency, &n.Note); err != nil {
			return out, err
		}
		out.Notes = append(out.Notes, n)
	}
	return out, rows.Err()
}

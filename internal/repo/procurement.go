package repo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/outbox"
)

type Procurement struct {
	pool              *pgxpool.Pool
	outbox            *outbox.Store
	approvalThreshold float64
	// invoiceVariancePct is the PO/invoice difference (percent) tolerated on
	// approval without a recorded variance resolution.
	invoiceVariancePct float64
	overReceiptPct     float64

	// Phase 3 buying rules (controls.go).
	ctlMu       sync.RWMutex
	controls    Controls
	controlsSet bool

	// Desk chains are read from requisition_approval_desks and cached: the
	// matrix is deployment configuration, not per-request data.
	deskMu     sync.RWMutex
	deskEngine *approvalchain.Engine
	// chainStore replaces the matrix when APPROVAL_CHAINS_FROM_DB is on
	// (see desk_chain_store.go).
	chainStore *chainstore.Store
}

// SetOutbox wires the transactional outbox so requisition approval/rejection
// events are enqueued atomically with the status change and drained to Kafka by
// a background publisher. Nil leaves outbound events un-emitted (e.g. tests).
// Wiring the outbox also activates the vendor master mesh emit path — there is
// no separate opt-in flag; the mesh runs wherever the event bus is up.
func (p *Procurement) SetOutbox(store *outbox.Store) { p.outbox = store }

// SetApprovalThreshold sets the PO total at/above which a purchase order is
// created "Pending Approval" rather than auto-"Approved". 0 means every PO
// requires approval (see config.ApprovalThreshold).
func (p *Procurement) SetApprovalThreshold(v float64) { p.approvalThreshold = v }

// poInitialStatus returns the status a newly created PO of the given total
// should take under the configured approval threshold.
//
// The threshold is in base currency, so a foreign total is converted first;
// with no rate on file the PO waits for approval.
func (p *Procurement) poInitialStatus(ctx context.Context, tx pgx.Tx, total float64, currency string) (string, error) {
	if p.approvalThreshold <= 0 {
		return "Pending Approval", nil
	}
	rate, ok, err := p.lookupFXRateToBase(ctx, tx, currency)
	if err != nil {
		return "", err
	}
	if ok && moneyFloat(toBaseAmount(money(total), rate)) < p.approvalThreshold {
		return "Approved", nil
	}
	return "Pending Approval", nil
}

func NewProcurement(pool *pgxpool.Pool) *Procurement {
	return &Procurement{pool: pool, invoiceVariancePct: DefaultInvoiceVariancePct}
}

// DefaultInvoiceVariancePct mirrors config.InvoiceVariancePct's default so a
// repo built without the config wired still applies a sane gate.
const DefaultInvoiceVariancePct = 2.0

// SetInvoiceVarianceTolerance sets the percentage by which an invoice may
// differ from its PO total and still be approved with no variance resolution
// recorded (see config.InvoiceVariancePct).
func (p *Procurement) SetInvoiceVarianceTolerance(pct float64) { p.invoiceVariancePct = pct }

// newDocNo builds the human-facing number for a document: the number a person
// quotes in an email or writes on a delivery note.
//
// It used to be the primary key, which is why it was called newProcurementID.
// Migration 027 retyped every id column to UUID and every insert that carried
// one of these started failing with "invalid input syntax for type uuid" —
// migration 031 moved the number to its own doc_no column and left the key to
// the column's own DEFAULT gen_random_uuid().
//
// Requisition and PO numbers carry their year: build those with newDocNoFor,
// never with a year written into the prefix.
func newDocNo(prefix string) string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b[:]))
}

// CreateRequisition inserts a requisition and an audit trail row.
func (p *Procurement) CreateRequisition(ctx context.Context, title, dept, requester, priority, status string, neededBy *time.Time, total float64, currency, budgetID, notes, auditUser string, assignment ...RequisitionAssignment) (*models.Requisition, error) {
	currency = currencyOrBase(currency) // blank = platform base (was USD)
	if priority == "" {
		priority = "Medium"
	}
	if status == "" {
		status = "Pending Approval"
	}
	if a := firstAssignment(assignment); a.Lines != nil {
		if err := validateRequisitionLines(*a.Lines); err != nil {
			return nil, err
		}
		total = *totalFromLines(a.Lines, &total)
	}
	now := docNow().UTC()
	createdDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	// Budget: resolved from the dept when omitted; a named one must be the
	// dept's own unless the caller may charge other departments (D2).
	budgetID, err := p.resolveRequisitionBudget(ctx, p.pool, dept, budgetID)
	if err != nil {
		return nil, err
	}

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	var id string
	docNo, err := insertWithDocNo(ctx, tx, docKindRequisition, now, requisitionsDocNoKey, func(q pgx.Tx, docNo string) error {
		return q.QueryRow(ctx, `
			INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, needed_by, total, currency, budget_id, notes)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) RETURNING id`,
			docNo, title, dept, requester, priority, status, createdDay, neededBy, total, currency, budgetID, strings.TrimSpace(notes),
		).Scan(&id)
	})
	if err != nil {
		return nil, err
	}
	if err := applyRequisitionAssignment(ctx, tx, id, firstAssignment(assignment)); err != nil {
		return nil, err
	}

	detail := fmt.Sprintf("budget=%s total=%.2f %s", budgetID, total, currency)
	if auditUser == "" {
		auditUser = "unknown"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ($1,$2,$3,$4)`,
		auditUser, "create", id, detail,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	out := models.Requisition{
		ID:        id,
		DocNo:     docNo,
		Title:     title,
		Dept:      dept,
		Requester: requester,
		Priority:  priority,
		Status:    status,
		CreatedAt: createdDay.Format("2006-01-02"),
		Total:     total,
		Currency:  currency,
		BudgetID:  budgetID,
		Notes:     strings.TrimSpace(notes),
	}
	if neededBy != nil {
		out.NeededBy = neededBy.UTC().Format("2006-01-02")
	}
	if err := attachRequisitionAssignments(ctx, p.pool, []*models.Requisition{&out}); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreatePurchaseOrder inserts a PO, line items, vendor open_po bump, and audit row.
func (p *Procurement) CreatePurchaseOrder(ctx context.Context, vendorID, title, currency, budgetID, requisitionID string, expectedDate *time.Time, lines []models.PoLine, auditUser string, extras ...POContractLink) (*models.Po, error) {
	if len(lines) == 0 {
		return nil, fmt.Errorf("at least one line item is required")
	}
	currency = currencyOrBase(currency) // blank = platform base (was USD)
	var total float64
	lines = append([]models.PoLine(nil), lines...)
	for i := range lines {
		if err := checkPOLine(&lines[i]); err != nil {
			return nil, err
		}
		ln := lines[i]
		total += ln.Qty * ln.Price
	}

	now := docNow().UTC()
	createdDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Lines left at price 0 take the contract's agreed price.
	if len(extras) > 0 && strings.TrimSpace(extras[0].ContractID) != "" {
		if err := lockContract(ctx, tx, extras[0].ContractID); err != nil {
			return nil, err
		}
		if lines, total, err = fillAgreedPrices(ctx, tx, strings.TrimSpace(extras[0].ContractID), createdDay, lines); err != nil {
			return nil, err
		}
	}
	status, err := p.poInitialStatus(ctx, tx, total, currency)
	if err != nil {
		return nil, err
	}

	if err := assertSupplierUsable(ctx, tx, vendorID, useOrder); err != nil {
		return nil, err
	}
	if err := assertRequisitionOrderable(ctx, tx, requisitionID); err != nil {
		return nil, err
	}
	if err := lockRequisition(ctx, tx, requisitionID); err != nil {
		return nil, err
	}

	var id string
	docNo, err := insertWithDocNo(ctx, tx, docKindPurchaseOrder, now, purchaseOrdersDocNoKey, func(q pgx.Tx, docNo string) error {
		return q.QueryRow(ctx, `
			INSERT INTO purchase_orders (doc_no, vendor_id, title, total, currency, status, created_at, expected_date, budget_id, requisition_id, created_by)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10,'')::uuid,$11) RETURNING id`,
			docNo, vendorID, title, total, currency, status, createdDay, expectedDate, budgetID, strings.TrimSpace(requisitionID), auditUser,
		).Scan(&id)
	})
	if err != nil {
		return nil, err
	}

	if len(extras) > 0 {
		if err := setPOContract(ctx, tx, id, vendorID, currency, createdDay, extras[0]); err != nil {
			return nil, err
		}
	}
	warnings, err := p.contractRulesOnNewOrder(ctx, tx, id, strings.TrimSpace(firstLink(extras).ContractID), currency, total, lines, createdDay, auditUser)
	if err != nil {
		return nil, err
	}
	over, err := p.checkRequisitionOverage(ctx, tx, requisitionID, auditUser)
	if err != nil {
		return nil, err
	}
	warnings = append(warnings, over...)

	// Link the PO back to its source requisition and advance the requisition
	// to "Ordered" so its lifecycle reflects fulfillment (best-effort: only
	// when a real requisition id was supplied).
	if rid := strings.TrimSpace(requisitionID); rid != "" {
		if _, err := tx.Exec(ctx, `UPDATE requisitions SET status = 'Ordered' WHERE id = $1`, rid); err != nil {
			return nil, err
		}
	}

	for _, ln := range lines {
		if err := insertPOLine(ctx, tx, id, ln); err != nil {
			return nil, err
		}
	}

	if _, err := tx.Exec(ctx, `UPDATE vendors SET open_pos = open_pos + 1 WHERE id = $1`, vendorID); err != nil {
		return nil, err
	}
	if err := applyPODelivery(ctx, tx, id, firstLink(extras).Delivery); err != nil {
		return nil, err
	}
	if err := fillDefaultDelivery(ctx, tx, id); err != nil {
		return nil, err
	}
	if status == "Approved" {
		if err := p.queueOrderApproved(ctx, tx, id, auditUser); err != nil {
			return nil, err
		}
	}

	if auditUser == "" {
		auditUser = "unknown"
	}
	detail := fmt.Sprintf("vendor=%s lines=%d total=%.2f %s", vendorID, len(lines), total, currency)
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ($1,$2,$3,$4)`,
		auditUser, "create", id, detail,
	); err != nil {
		return nil, err
	}

	// Stage 2: book the firm encumbrance (and liquidate the source requisition's
	// pre-encumbrance, if any) atomically with the PO.
	if err := p.applyPOEncumbrance(ctx, tx, id, budgetID, requisitionID, money(total)); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	out := models.Po{
		ID:            id,
		DocNo:         docNo,
		VendorID:      vendorID,
		Title:         title,
		Total:         total,
		Currency:      currency,
		Status:        status,
		CreatedAt:     createdDay.Format("2006-01-02"),
		BudgetID:      budgetID,
		Items:         append([]models.PoLine(nil), lines...),
		ExpectedDate:  "",
		RequisitionID: strings.TrimSpace(requisitionID),
	}
	if expectedDate != nil {
		out.ExpectedDate = expectedDate.UTC().Format("2006-01-02")
	}
	// The committed PO read back carries baseTotal and the approval position;
	// a read failure after commit still returns what was written.
	if full, err := p.GetPurchaseOrder(ctx, id); err == nil {
		full.Warnings = warnings
		return full, nil
	}
	out.Warnings = warnings
	return &out, nil
}

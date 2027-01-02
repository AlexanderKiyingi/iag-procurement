package repo

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/events"
)

// Petty cash (migration 082): small purchases that skip the ten buying steps.
// One person asks, another approves, a third pays against a receipt. Amounts
// are in the base currency. Paying one tells Finance, which books the expense.

const pettyCashDocNoKey = "petty_cash_vouchers_doc_no_key"

// Petty cash statuses.
const (
	PettyCashPending  = "Pending approval"
	PettyCashApproved = "Approved"
	PettyCashRejected = "Rejected"
	PettyCashPaid     = "Paid"
)

// PettyCashInput is a new voucher.
type PettyCashInput struct {
	Dept     string
	Supplier string
	Purpose  string
	Amount   float64
	SpentOn  time.Time
}

// PettyCashVoucher is a stored voucher.
type PettyCashVoucher struct {
	ID           string  `json:"id"`
	DocNo        string  `json:"docNo"`
	Dept         string  `json:"dept"`
	Supplier     string  `json:"supplier"`
	Purpose      string  `json:"purpose"`
	Amount       float64 `json:"amount"`
	SpentOn      string  `json:"spentOn"`
	Status       string  `json:"status"`
	RequestedBy  string  `json:"requestedBy"`
	DecidedBy    string  `json:"decidedBy"`
	DecisionNote string  `json:"decisionNote"`
	ReceiptNo    string  `json:"receiptNo"`
	PaidBy       string  `json:"paidBy"`
	PaidAt       string  `json:"paidAt"`
}

const pettyCashCols = `id::text, COALESCE(doc_no, ''), dept, supplier, purpose, amount, spent_on, status, requested_by, decided_by, decision_note, receipt_no, paid_by, paid_at`

func scanPettyCash(r rowScanner) (v PettyCashVoucher, err error) {
	var spent time.Time
	var paid *time.Time
	err = r.Scan(&v.ID, &v.DocNo, &v.Dept, &v.Supplier, &v.Purpose, &v.Amount, &spent, &v.Status, &v.RequestedBy, &v.DecidedBy, &v.DecisionNote, &v.ReceiptNo, &v.PaidBy, &paid)
	v.SpentOn, v.PaidAt = spent.Format("2006-01-02"), stamp(paid)
	return
}

// ListPettyCash returns every voucher, newest first.
func (p *Procurement) ListPettyCash(ctx context.Context) ([]PettyCashVoucher, error) {
	out := []PettyCashVoucher{}
	err := eachRow(ctx, p.pool, func(rows pgx.Rows) error {
		v, err := scanPettyCash(rows)
		out = append(out, v)
		return err
	}, `SELECT `+pettyCashCols+` FROM petty_cash_vouchers ORDER BY created_at DESC, id`)
	return out, err
}

// CreatePettyCash asks for a voucher of up to the petty cash limit.
func (p *Procurement) CreatePettyCash(ctx context.Context, in PettyCashInput, actor string) (*PettyCashVoucher, error) {
	in.Dept, in.Supplier, in.Purpose = strings.TrimSpace(in.Dept), strings.TrimSpace(in.Supplier), strings.TrimSpace(in.Purpose)
	if in.Dept == "" || in.Supplier == "" || in.Purpose == "" {
		return nil, refuse(ErrInvalidArgument, "Fill in the department, what it is for and the supplier.")
	}
	amount := money(in.Amount).Round(2)
	if !amount.IsPositive() {
		return nil, refuse(ErrInvalidArgument, "Enter the amount.")
	}
	if limit := money(p.ctl().PettyCashLimit); amount.GreaterThan(limit) {
		return nil, refuse(ErrInvalidArgument, "Petty cash is for up to "+BaseCurrency()+" "+limit.String()+". Raise a purchase request instead.")
	}
	now := docNow()
	if in.SpentOn.Format("2006-01-02") > now.In(BusinessLocation()).Format("2006-01-02") {
		return nil, refuse(ErrInvalidArgument, "The date cannot be in the future.")
	}
	var out PettyCashVoucher
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := insertWithDocNo(ctx, tx, "PC", now, pettyCashDocNoKey, func(q pgx.Tx, docNo string) (err error) {
			out, err = scanPettyCash(q.QueryRow(ctx, `
				INSERT INTO petty_cash_vouchers (doc_no, dept, supplier, purpose, amount, spent_on, requested_by)
				VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+pettyCashCols,
				docNo, in.Dept, in.Supplier, in.Purpose, amount, in.SpentOn, actor))
			return err
		}); err != nil {
			return err
		}
		return p.auditTx(ctx, tx, actor, "create", out.ID, "petty cash "+out.DocNo)
	})
	return &out, err
}

// lockPettyCash locks a voucher that must still be in want.
func lockPettyCash(ctx context.Context, tx pgx.Tx, id, want string) (PettyCashVoucher, error) {
	v, err := scanPettyCash(tx.QueryRow(ctx, `SELECT `+pettyCashCols+` FROM petty_cash_vouchers WHERE id::text = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return v, ErrNotFound
	}
	if err == nil && v.Status != want {
		err = refuse(ErrConflict, v.DocNo+" is "+strings.ToLower(v.Status)+", so this step cannot be done.")
	}
	return v, err
}

// DecidePettyCash approves or rejects a voucher. The requester may not decide,
// and the decider must hold the requisition approval permission for the
// highest band the amount reaches.
func (p *Procurement) DecidePettyCash(ctx context.Context, id string, approve bool, note, actor string, hasPerm func(string) bool) (*PettyCashVoucher, error) {
	note = strings.TrimSpace(note)
	if !approve && note == "" {
		return nil, refuse(ErrInvalidArgument, "Give a reason.")
	}
	var out PettyCashVoucher
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		v, err := lockPettyCash(ctx, tx, id, PettyCashPending)
		if err != nil {
			return err
		}
		if actorsOverlap(actor, v.RequestedBy) {
			return refuse(ErrForbidden, "Someone other than the person who asked must decide this voucher.")
		}
		tiers, err := p.listApprovalTiersTx(ctx, tx)
		if err != nil {
			return err
		}
		if need := requiredTiers(tiers, v.Amount); len(need) > 0 && !hasPerm(need[len(need)-1].RequiredPerm) {
			return refuse(ErrForbidden, "This voucher must be decided by: "+need[len(need)-1].Label+".")
		}
		if approve {
			if err := p.assertWithinLimit(ctx, tx, v.Amount, BaseCurrency()); err != nil {
				return err
			}
		}
		status, action := PettyCashApproved, "approve"
		if !approve {
			status, action = PettyCashRejected, "reject"
		}
		if out, err = scanPettyCash(tx.QueryRow(ctx, `
			UPDATE petty_cash_vouchers SET status = $2, decided_by = $3, decided_at = NOW(), decision_note = $4 WHERE id::text = $1 RETURNING `+pettyCashCols,
			id, status, actor, note)); err != nil {
			return err
		}
		return p.auditTx(ctx, tx, actor, action, id, "petty cash "+v.DocNo)
	})
	return &out, err
}

// PayPettyCash records that an approved voucher was paid against its receipt.
// The payer is neither the person who asked nor the one who approved, and one
// receipt of a supplier pays one voucher.
func (p *Procurement) PayPettyCash(ctx context.Context, id, receiptNo, actor string) (*PettyCashVoucher, error) {
	receiptNo = strings.TrimSpace(receiptNo)
	if receiptNo == "" {
		return nil, refuse(ErrInvalidArgument, "No receipt, no payment. Enter the receipt number.")
	}
	var out PettyCashVoucher
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		v, err := lockPettyCash(ctx, tx, id, PettyCashApproved)
		if err != nil {
			return err
		}
		if actorsOverlap(actor, v.RequestedBy) || actorsOverlap(actor, v.DecidedBy) {
			return refuse(ErrForbidden, "Someone other than the people who asked and approved must pay this voucher.")
		}
		// One payment at a time, so two vouchers cannot use a receipt at once.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('petty-cash-receipt'))`); err != nil {
			return err
		}
		var used string
		err = tx.QueryRow(ctx, `
			SELECT COALESCE(doc_no, '') FROM petty_cash_vouchers
			WHERE status = 'Paid' AND lower(receipt_no) = lower($1) AND lower(supplier) = lower($2) LIMIT 1`, receiptNo, v.Supplier).Scan(&used)
		if err == nil {
			return refuse(ErrConflict, "That receipt was already used to pay "+used+".")
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if out, err = scanPettyCash(tx.QueryRow(ctx, `
			UPDATE petty_cash_vouchers SET status = 'Paid', receipt_no = $2, paid_by = $3, paid_at = NOW() WHERE id::text = $1 RETURNING `+pettyCashCols,
			id, receiptNo, actor)); err != nil {
			return err
		}
		if p.outbox != nil {
			key, payload, err := events.BuildPettyCashPaid(events.PettyCashPaid{
				VoucherID: out.ID, VoucherNo: out.DocNo, Dept: out.Dept, Supplier: out.Supplier, Purpose: out.Purpose,
				ReceiptNo: out.ReceiptNo, Currency: BaseCurrency(), Amount: money(out.Amount).StringFixed(2),
			})
			if err != nil {
				return err
			}
			if err := p.outbox.EnqueueTx(ctx, tx, events.TypePettyCashPaid, key, payload); err != nil {
				return err
			}
		}
		return p.auditTx(ctx, tx, actor, "pay", id, "petty cash "+v.DocNo+" paid, receipt "+receiptNo)
	})
	return &out, err
}

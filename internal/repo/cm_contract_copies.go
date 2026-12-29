package repo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// Copies of Contract Management's contracts (migration 053).
//
// Every governance contract in Contract Management is listed here as a
// supplier contract with source = 'contract-management', fed by
// contracts.governance_contract.synced / .removed. Contract Management owns the
// copy's title, dates, value, currency and status; procurement owns its
// supplier (when no match was found), notes and committed volume, and the
// orders placed against it.

// SourceContractManagement marks a contract copied from Contract Management.
const SourceContractManagement = "contract-management"

// cmSyncActor is the audit name for writes the sync makes.
const cmSyncActor = "contract-management"

// CMContractCopy is one contract as Contract Management last sent it.
type CMContractCopy struct {
	ContractID string
	Number     string
	Name       string
	Contractor string
	// PartyID is the supplier party the contractor is linked to, "" if none.
	PartyID   string
	StartDate string // YYYY-MM-DD, or free text that is ignored
	EndDate   string
	Value     float64
	Currency  string
	Status    string
	// ManagerName is who manages it; nil leaves the copy's as it is.
	ManagerName *string
	// Payments is where its payments stand; nil leaves the copy's as they are.
	Payments *models.CMPaymentPosition
	// UpdatedAt orders the copies: an older one never overwrites a newer.
	UpdatedAt time.Time
}

// ErrContractOwnedByCM refuses a change procurement may not make to a copy.
var ErrContractOwnedByCM = fmt.Errorf("%w: this contract comes from Contract Management; change it there", ErrConflict)

// UpsertCMContractCopy creates or refreshes the copy of a Contract Management
// contract. It returns the copy's id, and false when the event was older than
// the copy and nothing changed.
func (p *Procurement) UpsertCMContractCopy(ctx context.Context, in CMContractCopy) (string, bool, error) {
	cmID := strings.TrimSpace(in.ContractID)
	if cmID == "" {
		return "", false, fmt.Errorf("%w: contractId is required", ErrInvalidArgument)
	}
	title := strings.TrimSpace(in.Name)
	if title == "" {
		title = strings.TrimSpace(in.Number)
	}
	if title == "" {
		title = cmID
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "UGX"
	}
	start, end := cmDay(in.StartDate), cmDay(in.EndDate)

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", false, err
	}
	defer tx.Rollback(ctx)

	var id, vendor string
	var seen *time.Time
	err = tx.QueryRow(ctx, `
		SELECT id::text, COALESCE(vendor_id::text, ''), cm_updated_at
		FROM contracts WHERE source = $1 AND cm_contract_id = $2 FOR UPDATE`,
		SourceContractManagement, cmID).Scan(&id, &vendor, &seen)
	exists := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", false, err
	}
	if exists && seen != nil && !in.UpdatedAt.IsZero() && in.UpdatedAt.Before(*seen) {
		return id, false, nil // an older event arriving late
	}

	matched, byParty, err := matchCMSupplier(ctx, tx, in.PartyID, in.Contractor)
	if err != nil {
		return "", false, err
	}
	// The supplier party is Contract Management's own link and wins. A name
	// match only fills a copy that has no supplier yet, so a supplier chosen
	// here by hand is not undone by a guess.
	switch {
	case byParty:
		vendor = matched
	case vendor == "":
		vendor = matched
	}
	var updatedAt any
	if !in.UpdatedAt.IsZero() {
		updatedAt = in.UpdatedAt.UTC()
	}

	if exists {
		_, err = tx.Exec(ctx, `
			UPDATE contracts SET
				vendor_id = NULLIF($2::text, '')::uuid, title = $3, start_date = $4, end_date = $5,
				value = $6, currency = $7, status = $8, cm_contract_number = $9,
				cm_contractor = $10, cm_party_id = $11, cm_updated_at = COALESCE($12, cm_updated_at),
				cm_manager_name = COALESCE(btrim($13::text), cm_manager_name)
			WHERE id::text = $1`,
			id, vendor, title, start, end, in.Value, currency, strings.TrimSpace(in.Status),
			strings.TrimSpace(in.Number), strings.TrimSpace(in.Contractor), strings.TrimSpace(in.PartyID), updatedAt, in.ManagerName)
	} else {
		_, err = insertWithPlainDocNo(ctx, tx, "CNT", contractsDocNoKey, func(q pgx.Tx, docNo string) error {
			return q.QueryRow(ctx, `
				INSERT INTO contracts (doc_no, vendor_id, title, start_date, end_date, value, currency, status,
					committed_volume, notes, source, cm_contract_id, cm_contract_number, cm_contractor, cm_party_id, cm_updated_at, cm_manager_name)
				VALUES ($1, NULLIF($2::text, '')::uuid, $3, $4, $5, $6, $7, $8, 0, '', $9, $10, $11, $12, $13, $14, COALESCE(btrim($15::text), ''))
				RETURNING id::text`,
				docNo, vendor, title, start, end, in.Value, currency, strings.TrimSpace(in.Status),
				SourceContractManagement, cmID, strings.TrimSpace(in.Number), strings.TrimSpace(in.Contractor),
				strings.TrimSpace(in.PartyID), updatedAt, in.ManagerName).Scan(&id)
		})
	}
	if err != nil {
		return "", false, err
	}
	if err := storeCMPayments(ctx, tx, id, in.Payments); err != nil {
		return "", false, err
	}
	action := "contract.cm_sync"
	if !exists {
		action = "contract.cm_copy"
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		cmSyncActor, action, id,
		fmt.Sprintf("cmContract=%s status=%s supplier=%s", strings.TrimSpace(in.Number), strings.TrimSpace(in.Status), orNone(vendor))); err != nil {
		return "", false, err
	}
	return id, true, tx.Commit(ctx)
}

// storeCMPayments keeps the newest payment position on a copy. The contract's
// own updated_at does not move when a payment does, so the position is ordered
// by its own time.
func storeCMPayments(ctx context.Context, tx pgx.Tx, id string, pos *models.CMPaymentPosition) error {
	if pos == nil {
		return nil
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(pos.AsOf))
	if err != nil {
		return nil // cannot be placed in order; the next one can
	}
	raw, err := json.Marshal(pos)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE contracts SET cm_payments = $2::jsonb, cm_payments_at = $3
		WHERE id::text = $1 AND (cm_payments_at IS NULL OR cm_payments_at <= $3)`, id, string(raw), at.UTC())
	return err
}

// RemoveCMContractCopy follows a delete in Contract Management. A copy with
// orders against it is closed, not deleted, so the orders keep their contract;
// one without is deleted.
func (p *Procurement) RemoveCMContractCopy(ctx context.Context, cmContractID string) error {
	cmContractID = strings.TrimSpace(cmContractID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var id string
	var orders int
	err = tx.QueryRow(ctx, `
		SELECT c.id::text, (SELECT COUNT(*)::int FROM purchase_orders po WHERE po.contract_id = c.id)
		FROM contracts c WHERE c.source = $1 AND c.cm_contract_id = $2 FOR UPDATE`,
		SourceContractManagement, cmContractID).Scan(&id, &orders)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // never copied
	}
	if err != nil {
		return err
	}
	detail := "deleted in Contract Management"
	if orders > 0 {
		_, err = tx.Exec(ctx, `UPDATE contracts SET status = 'Closed' WHERE id::text = $1`, id)
		detail = fmt.Sprintf("deleted in Contract Management; closed here, %d order(s) refer to it", orders)
	} else {
		_, err = tx.Exec(ctx, `DELETE FROM contracts WHERE id::text = $1`, id)
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		cmSyncActor, "contract.cm_removed", id, detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// matchCMSupplier finds procurement's vendor for a Contract Management
// contractor: by supplier party first, then by a name that matches exactly one
// vendor. byParty says the match came from the party link.
func matchCMSupplier(ctx context.Context, q querier, partyID, contractor string) (vendorID string, byParty bool, err error) {
	if p := strings.TrimSpace(partyID); p != "" {
		id, err := onlyVendor(ctx, q, `SELECT id::text FROM vendors WHERE party_id::text = $1 LIMIT 2`, p)
		if err != nil || id != "" {
			return id, id != "", err
		}
	}
	if n := strings.TrimSpace(contractor); n != "" {
		id, err := onlyVendor(ctx, q, `SELECT id::text FROM vendors WHERE lower(btrim(name)) = lower($1) LIMIT 2`, n)
		return id, false, err
	}
	return "", false, nil
}

// onlyVendor runs a vendor lookup and returns the id when exactly one matched.
func onlyVendor(ctx context.Context, q querier, sql, arg string) (string, error) {
	rows, err := q.Query(ctx, sql, arg)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(ids) == 1 {
		return ids[0], nil
	}
	return "", nil
}

// contractSource reads a contract's source ("" for procurement's own).
func contractSource(ctx context.Context, q querier, id string) (string, error) {
	var source string
	err := q.QueryRow(ctx, `SELECT source FROM contracts WHERE id::text = $1`, strings.TrimSpace(id)).Scan(&source)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return source, err
}

// cmDay reads a Contract Management date: the leading YYYY-MM-DD, or nil for
// none or free text (old imports hold things like "with in 5 days").
func cmDay(s string) *time.Time {
	s = strings.TrimSpace(s)
	if len(s) < 10 {
		return nil
	}
	t, err := time.Parse("2006-01-02", s[:10])
	if err != nil {
		return nil
	}
	return &t
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// cmTermsChanged says whether a patch would change any of the terms Contract
// Management owns on a copy. Absent fields change nothing; dates compare by
// day, money to the cent, text without surrounding space (currency and status
// without case).
func cmTermsChanged(ctx context.Context, q querier, id string,
	title *string, startDate, endDate **time.Time, value *float64, currency, status *string,
) (bool, error) {
	var curTitle, curCurrency, curStatus string
	var curStart, curEnd *time.Time
	var curValue float64
	if err := q.QueryRow(ctx, `
		SELECT title, start_date, end_date, value::float8, currency, status
		FROM contracts WHERE id::text = $1`, id).
		Scan(&curTitle, &curStart, &curEnd, &curValue, &curCurrency, &curStatus); err != nil {
		return false, err
	}
	day := func(t *time.Time) string {
		if t == nil {
			return ""
		}
		return t.UTC().Format("2006-01-02")
	}
	switch {
	case title != nil && strings.TrimSpace(*title) != strings.TrimSpace(curTitle):
		return true, nil
	case startDate != nil && day(*startDate) != day(curStart):
		return true, nil
	case endDate != nil && day(*endDate) != day(curEnd):
		return true, nil
	case value != nil && int64(*value*100+0.5) != int64(curValue*100+0.5):
		return true, nil
	case currency != nil && !strings.EqualFold(strings.TrimSpace(*currency), curCurrency):
		return true, nil
	case status != nil && !strings.EqualFold(strings.TrimSpace(*status), curStatus):
		return true, nil
	}
	return false, nil
}

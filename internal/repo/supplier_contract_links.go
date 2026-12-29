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

// Supplier contracts ↔ purchase orders ↔ contract-management contracts
// (migration 049). Procurement's contracts and contract-management's stay two
// kinds of contract; these are the links between them.

// POContractLink names what a purchase order is ordered against: a supplier
// contract here, and/or a contract-management contract.
type POContractLink struct {
	ContractID   string
	CMContractID string
	// Delivery is where a new order goes; blank takes the company's usual one.
	Delivery PODelivery
}

// closedContractStatuses cannot have new orders placed against them.
var closedContractStatuses = map[string]bool{
	"draft": true, "terminated": true, "expired": true, "cancelled": true, "canceled": true,
	// Contract Management's states for a contract not (or no longer) in force.
	"under review": true, "suspended": true, "completed": true, "closed": true,
}

// assertPOContract checks a PO may be ordered against a supplier contract: it
// exists, is with the PO's supplier and in its currency, is live, and `on`
// falls inside its term.
func assertPOContract(ctx context.Context, q querier, contractID, vendorID, currency string, on time.Time) error {
	var vendor, cur, status, docNo string
	var start, end *time.Time
	err := q.QueryRow(ctx, `
		SELECT COALESCE(vendor_id::text, ''), currency, status, COALESCE(doc_no, ''), start_date, end_date
		FROM contracts WHERE id::text = $1`, contractID).Scan(&vendor, &cur, &status, &docNo, &start, &end)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: contract %s does not exist", ErrInvalidArgument, contractID)
	}
	if err != nil {
		return err
	}
	name := docNo
	if name == "" {
		name = contractID
	}
	if vendor == "" {
		return fmt.Errorf("%w: contract %s has no supplier yet; choose its supplier first", ErrConflict, name)
	}
	if vendor != strings.TrimSpace(vendorID) {
		return fmt.Errorf("%w: contract %s is with another supplier", ErrInvalidArgument, name)
	}
	if !strings.EqualFold(cur, strings.TrimSpace(currency)) {
		return fmt.Errorf("%w: contract %s is in %s, the order in %s", ErrInvalidArgument, name, cur, currency)
	}
	if closedContractStatuses[strings.ToLower(strings.TrimSpace(status))] {
		return fmt.Errorf("%w: contract %s is %s; orders need a live contract", ErrConflict, name, status)
	}
	day := time.Date(on.Year(), on.Month(), on.Day(), 0, 0, 0, 0, time.UTC)
	if start != nil && day.Before(start.UTC()) {
		return fmt.Errorf("%w: contract %s starts %s", ErrConflict, name, start.UTC().Format("2006-01-02"))
	}
	if end != nil && day.After(end.UTC()) {
		return fmt.Errorf("%w: contract %s ended %s", ErrConflict, name, end.UTC().Format("2006-01-02"))
	}
	return nil
}

// setPOContract validates and stores a PO's contract links inside tx. An empty
// ContractID clears the supplier contract.
func setPOContract(ctx context.Context, tx pgx.Tx, poID, vendorID, currency string, on time.Time, l POContractLink) error {
	contractID := strings.TrimSpace(l.ContractID)
	if contractID != "" {
		if err := assertPOContract(ctx, tx, contractID, vendorID, currency, on); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `
		UPDATE purchase_orders SET contract_id = NULLIF($2::text, '')::uuid, cm_contract_id = $3 WHERE id::text = $1`,
		poID, contractID, strings.TrimSpace(l.CMContractID))
	return err
}

// LinkPOContract sets (or, with empty fields, clears) what a purchase order is
// ordered against. The supplier contract is checked against the PO's supplier,
// currency and order date.
func (p *Procurement) LinkPOContract(ctx context.Context, poID string, l POContractLink, auditUser string) (*models.Po, error) {
	poID = strings.TrimSpace(poID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var vendorID, currency, curContract, status string
	var total float64
	var created *time.Time
	err = tx.QueryRow(ctx, `
		SELECT vendor_id::text, currency, created_at, total, status, COALESCE(contract_id::text, '')
		FROM purchase_orders WHERE id::text = $1 FOR UPDATE`, poID).
		Scan(&vendorID, &currency, &created, &total, &status, &curContract)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	on := time.Now().UTC()
	if created != nil {
		on = *created
	}
	if err := lockContract(ctx, tx, l.ContractID); err != nil {
		return nil, err
	}
	if err := setPOContract(ctx, tx, poID, vendorID, currency, on, l); err != nil {
		return nil, err
	}
	// Putting an order on a contract adds its value to it; moving it to the
	// contract it is already on, or off any, does not.
	if cid := strings.TrimSpace(l.ContractID); cid != "" && cid != curContract && !strings.EqualFold(status, "cancelled") && !strings.EqualFold(status, "rejected") {
		lines, err := loadPOLines(ctx, tx, poID)
		if err != nil {
			return nil, err
		}
		if _, err := p.checkContractLimits(ctx, tx, contractCheck{
			poID: poID, contractID: cid, currency: currency, total: total, lines: lines, on: on, actor: auditUser,
		}); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditOr(auditUser), "po.contract_link", poID,
		fmt.Sprintf("contract=%s cmContract=%s", strings.TrimSpace(l.ContractID), strings.TrimSpace(l.CMContractID))); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetPurchaseOrder(ctx, poID)
}

// SetContractCMLink records the contract-management contract a supplier
// contract sits under (empty values clear it).
func (p *Procurement) SetContractCMLink(ctx context.Context, id, cmContractID, cmContractNumber, auditUser string) (*models.Contract, error) {
	id = strings.TrimSpace(id)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// A copy is its Contract Management contract; its link cannot move.
	if source, err := contractSource(ctx, tx, id); err != nil {
		return nil, err
	} else if source == SourceContractManagement {
		return nil, ErrContractOwnedByCM
	}
	tag, err := tx.Exec(ctx, `
		UPDATE contracts SET cm_contract_id = $2, cm_contract_number = $3 WHERE id::text = $1`,
		id, strings.TrimSpace(cmContractID), strings.TrimSpace(cmContractNumber))
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrNotFound
	}
	if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,$2,$3,$4)`,
		auditOr(auditUser), "contract.cm_link", id,
		fmt.Sprintf("cmContract=%s (%s)", strings.TrimSpace(cmContractNumber), strings.TrimSpace(cmContractID))); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.GetContract(ctx, id)
}

// GetContract reads one supplier contract with its links.
func (p *Procurement) GetContract(ctx context.Context, id string) (*models.Contract, error) {
	var ct models.Contract
	var sd, ed *time.Time
	err := p.pool.QueryRow(ctx, `
		SELECT id, COALESCE(doc_no, ''), COALESCE(vendor_id::text, ''), title, start_date, end_date, value, currency, status, committed_volume, notes
		FROM contracts WHERE id::text = $1`, strings.TrimSpace(id)).
		Scan(&ct.ID, &ct.DocNo, &ct.VendorID, &ct.Title, &sd, &ed, &ct.Value, &ct.Currency, &ct.Status, &ct.CommittedVolume, &ct.Notes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	ct.StartDate, ct.EndDate = dayStr(sd), dayStr(ed)
	if err := attachContractLinks(ctx, p.pool, []*models.Contract{&ct}); err != nil {
		return nil, err
	}
	return &ct, nil
}

// attachContractLinks fills the CM link and the orders placed against each
// contract.
func attachContractLinks(ctx context.Context, q querier, cs []*models.Contract) error {
	if len(cs) == 0 {
		return nil
	}
	ids := make([]string, 0, len(cs))
	byID := make(map[string][]*models.Contract, len(cs))
	for _, c := range cs {
		ids = append(ids, c.ID)
		byID[c.ID] = append(byID[c.ID], c)
	}
	rows, err := q.Query(ctx, `
		SELECT c.id::text, c.cm_contract_id, c.cm_contract_number,
		       c.source, c.cm_contractor, c.cm_party_id, c.cm_manager_name, c.cm_payments,
		       COUNT(po.id)::int, COALESCE(SUM(po.total), 0)::float8
		FROM contracts c
		LEFT JOIN purchase_orders po ON po.contract_id = c.id
		     AND lower(po.status) NOT IN ('rejected', 'cancelled', 'canceled')
		WHERE c.id = ANY($1::text[]::uuid[])
		GROUP BY c.id, c.cm_contract_id, c.cm_contract_number, c.source, c.cm_contractor, c.cm_party_id, c.cm_manager_name, c.cm_payments`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, cmID, cmNo, source, contractor, party, manager string
		var n int
		var total float64
		var payments []byte
		if err := rows.Scan(&id, &cmID, &cmNo, &source, &contractor, &party, &manager, &payments, &n, &total); err != nil {
			return err
		}
		var pos *models.CMPaymentPosition
		if len(payments) > 0 {
			if err := json.Unmarshal(payments, &pos); err != nil {
				return err
			}
		}
		for _, c := range byID[id] {
			c.CMPayments = pos
			c.CMContractID, c.CMContractNumber, c.POCount, c.OrderedTotal = cmID, cmNo, n, total
			c.Source, c.CMContractor, c.CMPartyID, c.CMManagerName = source, contractor, party, manager
		}
	}
	return rows.Err()
}

func contractPtrs(cs []models.Contract) []*models.Contract {
	out := make([]*models.Contract, len(cs))
	for i := range cs {
		out[i] = &cs[i]
	}
	return out
}

func auditOr(user string) string {
	if strings.TrimSpace(user) == "" {
		return "unknown"
	}
	return user
}

package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// Agreed prices on a supplier contract (migration 061).
//
// A contract line says what one item costs under the contract, optionally how
// much may be ordered in all and between which dates. A contract with no lines
// agrees no prices.

// ContractLine is one agreed price.
type ContractLine struct {
	ID          string   `json:"id"`
	ContractID  string   `json:"contractId"`
	ItemID      string   `json:"itemId"`
	ItemName    string   `json:"itemName"`
	Description string   `json:"description"`
	Unit        string   `json:"unit"`
	UnitPrice   float64  `json:"unitPrice"`
	MaxQty      *float64 `json:"maxQty"`
	// OrderedQty is what live orders against the contract already take of it
	// (item lines only).
	OrderedQty float64 `json:"orderedQty"`
	ValidFrom  string  `json:"validFrom"`
	ValidTo    string  `json:"validTo"`
}

// ContractLineInput creates or changes a line. On a change, a nil field is left
// alone.
type ContractLineInput struct {
	ItemID      *string
	Description *string
	Unit        *string
	UnitPrice   *float64
	// MaxQty: nil leaves it, a pointer to 0 clears the limit.
	MaxQty    *float64
	ValidFrom *string
	ValidTo   *string
}

const contractLineCols = `cl.id::text, cl.contract_id::text, COALESCE(cl.item_id::text, ''), COALESCE(i.name, ''),
	cl.description, cl.unit, cl.unit_price::float8, cl.max_qty::float8, cl.valid_from, cl.valid_to`

func scanContractLine(r pgx.Row) (ContractLine, error) {
	var l ContractLine
	var from, to *time.Time
	if err := r.Scan(&l.ID, &l.ContractID, &l.ItemID, &l.ItemName, &l.Description, &l.Unit, &l.UnitPrice, &l.MaxQty, &from, &to); err != nil {
		return l, err
	}
	l.ValidFrom, l.ValidTo = dayStr(from), dayStr(to)
	return l, nil
}

func contractName(docNo, title, id string) string {
	if strings.TrimSpace(docNo) != "" {
		return docNo
	}
	if strings.TrimSpace(title) != "" {
		return title
	}
	return id
}

// ListContractLines returns a contract's agreed prices with how much of each
// quantity limit live orders have used.
func (p *Procurement) ListContractLines(ctx context.Context, contractID string) ([]ContractLine, error) {
	contractID = strings.TrimSpace(contractID)
	var exists bool
	if err := p.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM contracts WHERE id::text = $1)`, contractID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	rows, err := p.pool.Query(ctx, `
		SELECT `+contractLineCols+`,
		       COALESCE((SELECT SUM(pl.qty) FROM po_lines pl JOIN purchase_orders po ON po.id = pl.po_id
		                 WHERE po.contract_id = cl.contract_id AND pl.item_id = cl.item_id
		                   AND lower(po.status) NOT IN ('rejected', 'cancelled', 'canceled')), 0)::float8
		FROM contract_lines cl LEFT JOIN items i ON i.id = cl.item_id
		WHERE cl.contract_id::text = $1 ORDER BY cl.created_at, cl.id`, contractID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ContractLine{}
	for rows.Next() {
		var l ContractLine
		var from, to *time.Time
		if err := rows.Scan(&l.ID, &l.ContractID, &l.ItemID, &l.ItemName, &l.Description, &l.Unit, &l.UnitPrice, &l.MaxQty, &from, &to, &l.OrderedQty); err != nil {
			return nil, err
		}
		l.ValidFrom, l.ValidTo = dayStr(from), dayStr(to)
		out = append(out, l)
	}
	return out, rows.Err()
}

func parseLineDay(label, s string) (*time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil, fmt.Errorf("%w: %s must be a date as YYYY-MM-DD", ErrInvalidArgument, label)
	}
	return &d, nil
}

// CreateContractLine adds an agreed price. A copy of a Contract Management
// contract takes lines too: its value and dates stay Contract Management's.
func (p *Procurement) CreateContractLine(ctx context.Context, contractID string, in ContractLineInput, actor string) (*ContractLine, error) {
	contractID = strings.TrimSpace(contractID)
	item, desc, unit := strings.TrimSpace(deref(in.ItemID)), strings.TrimSpace(deref(in.Description)), strings.TrimSpace(deref(in.Unit))
	if item == "" && desc == "" {
		return nil, fmt.Errorf("%w: name the item or describe what the price is for", ErrInvalidArgument)
	}
	if in.UnitPrice == nil || *in.UnitPrice < 0 {
		return nil, fmt.Errorf("%w: the agreed price is required and cannot be negative", ErrInvalidArgument)
	}
	if in.MaxQty != nil && *in.MaxQty < 0 {
		return nil, fmt.Errorf("%w: the maximum quantity cannot be negative", ErrInvalidArgument)
	}
	from, err := parseLineDay("validFrom", deref(in.ValidFrom))
	if err != nil {
		return nil, err
	}
	to, err := parseLineDay("validTo", deref(in.ValidTo))
	if err != nil {
		return nil, err
	}
	if from != nil && to != nil && from.After(*to) {
		return nil, fmt.Errorf("%w: the price cannot end before it starts", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var cname string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(doc_no, ''), title) FROM contracts WHERE id::text = $1 FOR UPDATE`, contractID).Scan(&cname); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if item != "" {
		if err := assertNoOverlap(ctx, tx, contractID, "", item, from, to, cname); err != nil {
			return nil, err
		}
	}
	var maxQty any
	if in.MaxQty != nil && *in.MaxQty > 0 {
		maxQty = *in.MaxQty
	}
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO contract_lines (contract_id, item_id, description, unit, unit_price, max_qty, valid_from, valid_to, created_by)
		VALUES ($1::uuid, NULLIF($2, '')::uuid, $3, $4, $5, $6, $7, $8, $9) RETURNING id::text`,
		contractID, item, desc, unit, money(*in.UnitPrice), maxQty, from, to, auditOr(actor)).Scan(&id)
	if err != nil {
		return nil, mapLineErr(err)
	}
	if err := p.auditTx(ctx, tx, actor, "contract.line_add", contractID,
		fmt.Sprintf("price line on %s: %s at %s", cname, lineLabel(item, desc), fmt2(money(*in.UnitPrice)))); err != nil {
		return nil, err
	}
	l, err := scanContractLine(tx.QueryRow(ctx, `SELECT `+contractLineCols+` FROM contract_lines cl LEFT JOIN items i ON i.id = cl.item_id WHERE cl.id::text = $1`, id))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &l, nil
}

func lineLabel(item, desc string) string {
	if desc != "" {
		return desc
	}
	return "item " + item
}

func mapLineErr(err error) error {
	var s = err.Error()
	if strings.Contains(s, "23503") || strings.Contains(s, "contract_lines_item_id_fkey") {
		return fmt.Errorf("%w: that item does not exist", ErrInvalidArgument)
	}
	if strings.Contains(s, "22P02") {
		return fmt.Errorf("%w: that is not a valid item", ErrInvalidArgument)
	}
	return err
}

// assertNoOverlap refuses a second price for one item over the same dates: an
// order could not tell which one applies.
func assertNoOverlap(ctx context.Context, q querier, contractID, selfID, itemID string, from, to *time.Time, cname string) error {
	var n int
	err := q.QueryRow(ctx, `
		SELECT COUNT(*) FROM contract_lines
		WHERE contract_id::text = $1 AND item_id::text = $2 AND id::text <> $3
		  AND (valid_to IS NULL OR $4::date IS NULL OR valid_to >= $4::date)
		  AND (valid_from IS NULL OR $5::date IS NULL OR valid_from <= $5::date)`,
		contractID, itemID, selfID, from, to).Scan(&n)
	if err != nil {
		return mapLineErr(err)
	}
	if n > 0 {
		return fmt.Errorf("%w: contract %s already has a price for that item over those dates", ErrConflict, cname)
	}
	return nil
}

// UpdateContractLine changes the fields given.
func (p *Procurement) UpdateContractLine(ctx context.Context, contractID, lineID string, in ContractLineInput, actor string) (*ContractLine, error) {
	contractID, lineID = strings.TrimSpace(contractID), strings.TrimSpace(lineID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var cname string
	if err := tx.QueryRow(ctx, `SELECT COALESCE(NULLIF(doc_no, ''), title) FROM contracts WHERE id::text = $1 FOR UPDATE`, contractID).Scan(&cname); errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	var item, desc, unit string
	var price decimal.Decimal
	var maxQty *decimal.Decimal
	var from, to *time.Time
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(item_id::text, ''), description, unit, unit_price, max_qty, valid_from, valid_to
		FROM contract_lines WHERE id::text = $1 AND contract_id::text = $2 FOR UPDATE`, lineID, contractID).
		Scan(&item, &desc, &unit, &price, &maxQty, &from, &to)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if in.ItemID != nil {
		item = strings.TrimSpace(*in.ItemID)
	}
	if in.Description != nil {
		desc = strings.TrimSpace(*in.Description)
	}
	if in.Unit != nil {
		unit = strings.TrimSpace(*in.Unit)
	}
	if in.UnitPrice != nil {
		if *in.UnitPrice < 0 {
			return nil, fmt.Errorf("%w: the agreed price cannot be negative", ErrInvalidArgument)
		}
		price = money(*in.UnitPrice)
	}
	if in.MaxQty != nil {
		switch {
		case *in.MaxQty < 0:
			return nil, fmt.Errorf("%w: the maximum quantity cannot be negative", ErrInvalidArgument)
		case *in.MaxQty == 0:
			maxQty = nil
		default:
			m := money(*in.MaxQty)
			maxQty = &m
		}
	}
	if in.ValidFrom != nil {
		if from, err = parseLineDay("validFrom", *in.ValidFrom); err != nil {
			return nil, err
		}
	}
	if in.ValidTo != nil {
		if to, err = parseLineDay("validTo", *in.ValidTo); err != nil {
			return nil, err
		}
	}
	if item == "" && desc == "" {
		return nil, fmt.Errorf("%w: name the item or describe what the price is for", ErrInvalidArgument)
	}
	if from != nil && to != nil && from.After(*to) {
		return nil, fmt.Errorf("%w: the price cannot end before it starts", ErrInvalidArgument)
	}
	if item != "" {
		if err := assertNoOverlap(ctx, tx, contractID, lineID, item, from, to, cname); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE contract_lines SET item_id = NULLIF($2, '')::uuid, description = $3, unit = $4, unit_price = $5,
		       max_qty = $6, valid_from = $7, valid_to = $8
		WHERE id::text = $1`, lineID, item, desc, unit, price, maxQty, from, to); err != nil {
		return nil, mapLineErr(err)
	}
	if err := p.auditTx(ctx, tx, actor, "contract.line_change", contractID,
		fmt.Sprintf("price line on %s: %s now %s", cname, lineLabel(item, desc), fmt2(price))); err != nil {
		return nil, err
	}
	l, err := scanContractLine(tx.QueryRow(ctx, `SELECT `+contractLineCols+` FROM contract_lines cl LEFT JOIN items i ON i.id = cl.item_id WHERE cl.id::text = $1`, lineID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &l, nil
}

// DeleteContractLine removes an agreed price. Orders already placed keep their
// prices.
func (p *Procurement) DeleteContractLine(ctx context.Context, contractID, lineID, actor string) error {
	contractID, lineID = strings.TrimSpace(contractID), strings.TrimSpace(lineID)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var cname, item, desc string
	err = tx.QueryRow(ctx, `
		DELETE FROM contract_lines cl USING contracts c
		WHERE cl.id::text = $1 AND cl.contract_id::text = $2 AND c.id = cl.contract_id
		RETURNING COALESCE(NULLIF(c.doc_no, ''), c.title), COALESCE(cl.item_id::text, ''), cl.description`, lineID, contractID).
		Scan(&cname, &item, &desc)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := p.auditTx(ctx, tx, actor, "contract.line_delete", contractID, fmt.Sprintf("price line removed from %s: %s", cname, lineLabel(item, desc))); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

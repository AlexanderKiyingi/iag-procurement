package repo

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/models"
)

// What an order may take of a supplier contract (plan 3.1, decision E6):
//   - a line may not be priced above the contract's agreed price, nor ordered
//     past the line's maximum quantity;
//   - the live orders on a contract may not add up to more than its value,
//     counted in base currency under a lock on the contract so two orders
//     cannot both take the last of it.
//
// Cancelled and rejected orders do not count. A contract with no lines agrees
// no prices and one with no value has no limit. Someone holding
// procurement.override_contract_limit may go past a limit by giving a reason,
// which is kept on the order and in the audit trail.

type contractOverrideKey struct{}

// WithContractOverride marks the context as acting for a caller who holds the
// override permission and gave a written reason. The handler sets it only for
// that caller; a limit is otherwise a refusal.
func WithContractOverride(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, contractOverrideKey{}, strings.TrimSpace(reason))
}

func contractOverrideReason(ctx context.Context) string {
	s, _ := ctx.Value(contractOverrideKey{}).(string)
	return s
}

// priorOrder is what an order already on the contract looked like before an
// edit. The edit is only held to the limits for what it adds.
type priorOrder struct {
	total    decimal.Decimal
	currency string
	lines    []models.PoLine
}

type contractCheck struct {
	poID       string
	contractID string
	currency   string
	total      float64
	lines      []models.PoLine
	// on is the order date, for which agreed prices are in force.
	on time.Time
	// prior is nil for an order new to the contract, and for one coming back
	// to life: both are held to every limit.
	prior *priorOrder
	actor string
}

// agreedLine is a contract line in force on a date.
type agreedLine struct {
	itemID string
	price  decimal.Decimal
	max    *decimal.Decimal
}

func loadAgreedLines(ctx context.Context, q querier, contractID string, on time.Time) (map[string]agreedLine, error) {
	rows, err := q.Query(ctx, `
		SELECT item_id::text, unit_price, max_qty FROM contract_lines
		WHERE contract_id::text = $1 AND item_id IS NOT NULL
		  AND (valid_from IS NULL OR valid_from <= $2::date) AND (valid_to IS NULL OR valid_to >= $2::date)
		ORDER BY valid_from NULLS FIRST, created_at`, contractID, on)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]agreedLine{}
	for rows.Next() {
		var l agreedLine
		if err := rows.Scan(&l.itemID, &l.price, &l.max); err != nil {
			return nil, err
		}
		out[l.itemID] = l // the latest start wins
	}
	return out, rows.Err()
}

// fillAgreedPrices returns lines with the agreed price on every line left at
// 0, and the new total. The caller's slice is not changed.
func fillAgreedPrices(ctx context.Context, q querier, contractID string, on time.Time, lines []models.PoLine) ([]models.PoLine, float64, error) {
	out := append([]models.PoLine(nil), lines...)
	agreed, err := loadAgreedLines(ctx, q, contractID, on)
	if err != nil {
		return nil, 0, err
	}
	var total float64
	for i := range out {
		if a, ok := agreed[out[i].ItemID]; ok && out[i].Price == 0 {
			out[i].Price = moneyFloat(a.price)
		}
		total += out[i].Qty * out[i].Price
	}
	return out, total, nil
}

// baseOf converts amount to base currency at today's rate.
func (p *Procurement) baseOf(ctx context.Context, q pgx.Tx, amount decimal.Decimal, currency string) (decimal.Decimal, error) {
	rate, ok, err := p.lookupFXRateToBase(ctx, q, currency)
	if err != nil {
		return decimal.Zero, err
	}
	if !ok {
		return decimal.Zero, fmt.Errorf("%w: %s→%s; add one with POST /api/v1/fx-rates", ErrNoFXRate, currencyOrBase(currency), BaseCurrency())
	}
	return toBaseAmount(amount, rate), nil
}

func (p *Procurement) itemNames(ctx context.Context, q querier, ids []string) map[string]string {
	out := map[string]string{}
	rows, err := q.Query(ctx, `SELECT id::text, name FROM items WHERE id::text = ANY($1)`, ids)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			out[id] = name
		}
	}
	return out
}

// lockContract takes the contract's row lock. It must come before anything
// that points an order at the contract: that takes a share lock on the row
// through the foreign key, and two orders each holding one while waiting for
// the exclusive lock would deadlock.
func lockContract(ctx context.Context, tx pgx.Tx, contractID string) error {
	contractID = strings.TrimSpace(contractID)
	if contractID == "" {
		return nil
	}
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM contracts WHERE id::text = $1 FOR UPDATE`, contractID).Scan(&id)
	if err == pgx.ErrNoRows {
		return nil // setPOContract names it
	}
	return err
}

// checkContractLimits applies the limits to an order on a contract. It returns
// the findings that did not stop the order: all of them while the limits are
// not enforced, and the ones an override covered. The PO row must exist (the
// override is stored on it). Call it in the order's transaction after taking
// the order's own lock.
func (p *Procurement) checkContractLimits(ctx context.Context, tx pgx.Tx, in contractCheck) ([]string, error) {
	// The contract lock makes the count below see every order that committed
	// before this one, and holds later ones back until this one commits.
	var value decimal.Decimal
	var cur, docNo, title string
	if err := tx.QueryRow(ctx, `SELECT value, currency, COALESCE(doc_no, ''), title FROM contracts WHERE id::text = $1 FOR UPDATE`, in.contractID).
		Scan(&value, &cur, &docNo, &title); err != nil {
		if err == pgx.ErrNoRows {
			return nil, fmt.Errorf("%w: that contract does not exist", ErrInvalidArgument)
		}
		return nil, err
	}
	name := contractName(docNo, title, in.contractID)
	var found []string

	// Prices and quantities.
	agreed, err := loadAgreedLines(ctx, tx, in.contractID, in.on)
	if err != nil {
		return nil, err
	}
	if len(agreed) > 0 {
		ids := make([]string, 0, len(in.lines))
		for _, l := range in.lines {
			ids = append(ids, l.ItemID)
		}
		names := p.itemNames(ctx, tx, ids)
		used := map[string]decimal.Decimal{}
		for _, l := range in.lines {
			a, ok := agreed[l.ItemID]
			if !ok {
				continue
			}
			priceKept, qtyKept := in.prior.keeps(l)
			label := names[l.ItemID]
			if label == "" {
				label = "an item"
			}
			if !priceKept && money(l.Price).GreaterThan(a.price) {
				found = append(found, fmt.Sprintf("Contract %s agrees %s at %s; the order has it at %s.", name, label, fmt2(a.price), fmt2(money(l.Price))))
			}
			if a.max != nil && !qtyKept {
				u, seen := used[l.ItemID]
				if !seen {
					if err := tx.QueryRow(ctx, `
						SELECT COALESCE(SUM(pl.qty), 0) FROM po_lines pl JOIN purchase_orders po ON po.id = pl.po_id
						WHERE po.contract_id::text = $1 AND pl.item_id::text = $2 AND po.id::text <> $3
						  AND lower(po.status) NOT IN ('rejected', 'cancelled', 'canceled')`,
						in.contractID, l.ItemID, in.poID).Scan(&u); err != nil {
						return nil, err
					}
				}
				u = u.Add(money(l.Qty))
				used[l.ItemID] = u
				if u.GreaterThan(*a.max) {
					found = append(found, fmt.Sprintf("Contract %s allows %s of %s in all; with this order it would be %s.", name, fmt2(*a.max), label, fmt2(u)))
				}
			}
		}
	}

	// Value.
	if value.IsPositive() {
		newTotal := money(in.total)
		onlyLess := in.prior != nil && strings.EqualFold(in.prior.currency, in.currency) && !newTotal.GreaterThan(in.prior.total)
		if !onlyLess {
			ordered, err := p.liveOrdersBase(ctx, tx, "contract_id", in.contractID, in.poID)
			var thisBase, limit decimal.Decimal
			if err == nil {
				thisBase, err = p.baseOf(ctx, tx, newTotal, in.currency)
			}
			if err == nil {
				limit, err = p.baseOf(ctx, tx, value, cur)
			}
			if errors.Is(err, ErrNoFXRate) {
				// Without a rate the value cannot be compared; say so rather
				// than stop an order that could be placed before.
				return []string{fmt.Sprintf("Contract %s's value could not be checked: no exchange rate is on file for its currency or the order's.", name)}, nil
			}
			if err != nil {
				return nil, err
			}
			if ordered.Add(thisBase).GreaterThan(limit) {
				left := decimal.Max(limit.Sub(ordered), decimal.Zero)
				found = append(found, fmt.Sprintf("Contract %s has %s %s left of %s; this order is %s.",
					name, BaseCurrency(), fmt2(left), fmt2(limit), fmt2(thisBase)))
			}
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	sort.Strings(found)

	if !p.ctl().EnforceContractLimits {
		return found, nil
	}
	if reason := contractOverrideReason(ctx); reason != "" {
		if _, err := tx.Exec(ctx, `UPDATE purchase_orders SET contract_override_reason = $2, contract_override_by = $3 WHERE id::text = $1`,
			in.poID, reason, auditOr(in.actor)); err != nil {
			return nil, err
		}
		if err := p.auditTx(ctx, tx, in.actor, "po.contract_override", in.poID,
			fmt.Sprintf("went past contract %s: %s Reason: %s", name, strings.Join(found, " "), reason)); err != nil {
			return nil, err
		}
		return found, nil
	}
	return nil, refuse(ErrConflict, strings.Join(found, " "))
}

// keeps reports whether a line is no higher than before the edit, as to its
// price and as to its quantity. An order new to the contract keeps nothing.
func (o *priorOrder) keeps(l models.PoLine) (price, qty bool) {
	if o == nil {
		return false, false
	}
	for _, b := range o.lines {
		if b.ItemID == l.ItemID {
			// Taking price or quantity away adds nothing to hold to a limit.
			return l.Price <= b.Price, l.Qty <= b.Qty
		}
	}
	return false, false
}

// offContractWarnings names the items on an order that have an agreed price on
// a live contract the order is not placed against.
func (p *Procurement) offContractWarnings(ctx context.Context, q querier, contractID string, lines []models.PoLine, on time.Time) ([]string, error) {
	ids := make([]string, 0, len(lines))
	for _, l := range lines {
		ids = append(ids, l.ItemID)
	}
	closed := make([]string, 0, len(closedContractStatuses))
	for s := range closedContractStatuses {
		closed = append(closed, s)
	}
	rows, err := q.Query(ctx, `
		SELECT DISTINCT ON (cl.item_id) i.name, COALESCE(NULLIF(c.doc_no, ''), c.title)
		FROM contract_lines cl
		JOIN contracts c ON c.id = cl.contract_id
		JOIN items i ON i.id = cl.item_id
		WHERE cl.item_id::text = ANY($1) AND c.id::text <> $2
		  AND lower(c.status) <> ALL($3)
		  AND (c.start_date IS NULL OR c.start_date <= $4::date) AND (c.end_date IS NULL OR c.end_date >= $4::date)
		  AND (cl.valid_from IS NULL OR cl.valid_from <= $4::date) AND (cl.valid_to IS NULL OR cl.valid_to >= $4::date)
		ORDER BY cl.item_id, c.end_date DESC NULLS FIRST`, ids, contractID, closed, on)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var item, contract string
		if err := rows.Scan(&item, &contract); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%s has an agreed price on contract %s, which this order is not placed against.", item, contract))
	}
	return out, rows.Err()
}

func firstLink(l []POContractLink) POContractLink {
	if len(l) == 0 {
		return POContractLink{}
	}
	return l[0]
}

// contractRulesOnNewOrder applies the contract rules to a freshly inserted
// order: its limits against the contract, or, with no contract, the warning for
// items that have an agreed price elsewhere. Findings that did not stop the
// order come back as warnings and are written to the audit trail.
func (p *Procurement) contractRulesOnNewOrder(ctx context.Context, tx pgx.Tx, poID, contractID, currency string, total float64, lines []models.PoLine, on time.Time, actor string) ([]string, error) {
	var warnings []string
	var err error
	if contractID != "" {
		warnings, err = p.checkContractLimits(ctx, tx, contractCheck{
			poID: poID, contractID: contractID, currency: currency, total: total, lines: lines, on: on, actor: actor,
		})
	}
	if err != nil {
		return nil, err
	}
	off, err := p.offContractWarnings(ctx, tx, contractID, lines, on)
	if err != nil {
		return nil, err
	}
	if len(off) > 0 {
		if err := p.auditTx(ctx, tx, actor, "po.off_contract", poID, strings.Join(off, " ")); err != nil {
			return nil, err
		}
		warnings = append(warnings, off...)
	}
	return warnings, nil
}

// checkContractOnEdit holds an edited order on a contract to the contract's
// limits, but only for what the edit adds. Editing the title or date, taking
// value away, or leaving the lines as they were never meets a limit, so an
// order approved before the limits existed (or before the contract's value
// was lowered) keeps working. An order brought back to life (a rejected one
// resubmitted) is checked as new.
func (p *Procurement) checkContractOnEdit(ctx context.Context, tx pgx.Tx, poID, contractID, curStatus, nextStatus string,
	change poChange, curTotal, newTotal float64, curCurrency, newCurrency string, priorLines []models.PoLine, actor string) ([]string, error) {
	dead := func(s string) bool { return s == "rejected" || s == "cancelled" || s == "canceled" }
	if dead(nextStatus) {
		return nil, nil
	}
	revived := dead(curStatus)
	if !revived && !change.lines && !change.currency && !change.total {
		return nil, nil
	}
	lines, err := loadPOLines(ctx, tx, poID)
	if err != nil {
		return nil, err
	}
	if priorLines == nil {
		priorLines = lines
	}
	var created time.Time
	if err := tx.QueryRow(ctx, `SELECT created_at FROM purchase_orders WHERE id::text = $1`, poID).Scan(&created); err != nil {
		return nil, err
	}
	in := contractCheck{poID: poID, contractID: contractID, currency: currencyOrBase(newCurrency), total: newTotal, lines: lines, on: created, actor: actor}
	if !revived {
		in.prior = &priorOrder{total: money(curTotal), currency: currencyOrBase(curCurrency), lines: priorLines}
	}
	return p.checkContractLimits(ctx, tx, in)
}

type awardOptionsKey struct{}

// AwardOptions carry what an award may name beyond the winning quote.
type AwardOptions struct {
	// ContractID places the order(s) raised by the award against a supplier
	// contract: same supplier and currency, live, inside its term.
	ContractID string
}

// WithAwardOptions passes AwardOptions to AwardRfq.
func WithAwardOptions(ctx context.Context, o AwardOptions) context.Context {
	return context.WithValue(ctx, awardOptionsKey{}, o)
}

func awardOptions(ctx context.Context) AwardOptions {
	o, _ := ctx.Value(awardOptionsKey{}).(AwardOptions)
	o.ContractID = strings.TrimSpace(o.ContractID)
	return o
}

// awardContractRules links an order raised by an award to the contract named
// on the award (if any) and applies the contract rules to it.
func (p *Procurement) awardContractRules(ctx context.Context, tx pgx.Tx, poID, vendorID, currency string, total float64, lines []models.PoLine, on time.Time, actor string) ([]string, error) {
	cid := awardOptions(ctx).ContractID
	if cid != "" {
		if err := lockContract(ctx, tx, cid); err != nil {
			return nil, err
		}
		if err := setPOContract(ctx, tx, poID, vendorID, currency, on, POContractLink{ContractID: cid}); err != nil {
			return nil, err
		}
	}
	return p.contractRulesOnNewOrder(ctx, tx, poID, cid, currency, total, lines, on, actor)
}

// liveOrdersBase adds up, in base currency, the live orders whose column
// (contract_id or requisition_id) is id, leaving out excludeID. Cancelled and
// rejected orders do not count. An order is converted at the rate frozen on it,
// or today's when it was never stamped.
func (p *Procurement) liveOrdersBase(ctx context.Context, tx pgx.Tx, column, id, excludeID string) (decimal.Decimal, error) {
	if column != "contract_id" && column != "requisition_id" {
		return decimal.Zero, fmt.Errorf("liveOrdersBase: unsupported column %q", column)
	}
	rows, err := tx.Query(ctx, `
		SELECT total, COALESCE(currency, ''), COALESCE(fx_rate_to_base, 1), fx_rate_stamped_at IS NOT NULL
		FROM purchase_orders
		WHERE `+column+`::text = $1 AND id::text <> $2 AND lower(status) NOT IN ('rejected', 'cancelled', 'canceled')`,
		id, excludeID)
	if err != nil {
		return decimal.Zero, err
	}
	type held struct {
		total, rate decimal.Decimal
		cur         string
		stamped     bool
	}
	var orders []held
	for rows.Next() {
		var h held
		if err := rows.Scan(&h.total, &h.cur, &h.rate, &h.stamped); err != nil {
			rows.Close()
			return decimal.Zero, err
		}
		orders = append(orders, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return decimal.Zero, err
	}
	sum := decimal.Zero
	for _, h := range orders {
		if h.stamped && h.rate.IsPositive() {
			sum = sum.Add(toBaseAmount(h.total, h.rate))
			continue
		}
		b, err := p.baseOf(ctx, tx, h.total, h.cur)
		if err != nil {
			return decimal.Zero, err
		}
		sum = sum.Add(b)
	}
	return sum, nil
}

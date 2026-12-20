package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

// poChange records which signed-for parts of a purchase order a PATCH really
// changes. Title, expected date, payment method and contract link are not
// among them: they do not alter who is paid, how much, or from which budget.
type poChange struct {
	vendor, currency, budget, lines, total, terms bool
	newTerms                                      string
	delivery                                      bool // the agreed address replaced
	oldAddress, newAddress                        string
}

// material reports whether the approvers have to look at the order again.
func (c poChange) material() bool {
	return c.vendor || c.currency || c.budget || c.lines || c.total || c.terms || c.delivery
}

// describe words the change for the audit trail, with names and references
// rather than ids.
func (c poChange) describe(ctx context.Context, q querier, oldVendor, newVendor, oldCurrency, newCurrency, oldBudget, newBudget, oldTerms string,
	oldTotal, newTotal float64) (string, error) {
	var parts []string
	name := func(query, id string) (string, error) {
		if strings.TrimSpace(id) == "" {
			return "none", nil
		}
		var n string
		err := q.QueryRow(ctx, query, id).Scan(&n)
		if errors.Is(err, pgx.ErrNoRows) {
			return "unknown", nil
		}
		return n, err
	}
	pair := func(label, query, from, to string) error {
		a, err := name(query, from)
		if err != nil {
			return err
		}
		b, err := name(query, to)
		if err != nil {
			return err
		}
		parts = append(parts, fmt.Sprintf("%s %s → %s", label, a, b))
		return nil
	}
	if c.vendor {
		if err := pair("supplier", `SELECT name FROM vendors WHERE id::text = $1`, oldVendor, newVendor); err != nil {
			return "", err
		}
	}
	if c.currency {
		parts = append(parts, fmt.Sprintf("currency %s → %s", currencyOrBase(oldCurrency), currencyOrBase(newCurrency)))
	}
	if c.budget {
		if err := pair("budget", `SELECT code FROM budgets WHERE id::text = $1`, oldBudget, newBudget); err != nil {
			return "", err
		}
	}
	if c.lines {
		parts = append(parts, "lines changed")
	}
	if c.total {
		parts = append(parts, fmt.Sprintf("total %.2f → %.2f", oldTotal, newTotal))
	}
	if c.terms {
		parts = append(parts, fmt.Sprintf("payment terms %q → %q", oldTerms, c.newTerms))
	}
	if c.delivery {
		parts = append(parts, fmt.Sprintf("delivery address %q → %q", c.oldAddress, c.newAddress))
	}
	if len(parts) == 0 {
		return "purchase order updated", nil
	}
	return "purchase order updated: " + strings.Join(parts, "; "), nil
}

// samePOLines reports whether two sets of lines buy the same things at the
// same quantities and prices, in any order.
func samePOLines(a, b []models.PoLine) bool {
	if len(a) != len(b) {
		return false
	}
	used := make([]bool, len(b))
next:
	for _, x := range a {
		for i, y := range b {
			if !used[i] && strings.EqualFold(x.ItemID, y.ItemID) && x.Description == y.Description && x.UOM == y.UOM &&
				money(x.Qty).Equal(money(y.Qty)) && money(x.Price).Equal(money(y.Price)) {
				used[i] = true
				continue next
			}
		}
		return false
	}
	return true
}

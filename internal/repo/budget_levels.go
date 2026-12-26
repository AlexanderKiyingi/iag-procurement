package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"
)

// Budget control levels (migration 074). Finance decides, per department and
// optionally per account, what happens when a request or order needs more
// than the budget has left:
//
//   - hard: refused when the overspend is past the tolerance; within it the
//     document goes through, marked over budget, and the budget holder is told;
//   - warn: goes through, marked over budget, budget holder told;
//   - off:  goes through, marked over budget, nobody told.
//
// A department-wide control (account_code '') checks the department's month
// total across all its Finance lines; an account control checks that one
// line. A Finance-wide control (dept '') applies where a department has none.
// With no control at all the built-in default applies:
// PROCUREMENT_BUDGET_DEFAULT_CONTROL, warn when unset (decision G3).

const (
	BudgetLevelHard = "hard"
	BudgetLevelWarn = "warn"
	BudgetLevelOff  = "off"

	budgetBasisLine       = "line"
	budgetBasisDepartment = "department"
)

// NormalizeBudgetLevel returns hard, warn or off, and false for anything else.
func NormalizeBudgetLevel(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case BudgetLevelHard, "block", "stop":
		return BudgetLevelHard, true
	case BudgetLevelWarn, "warning":
		return BudgetLevelWarn, true
	case BudgetLevelOff, "none":
		return BudgetLevelOff, true
	}
	return "", false
}

// DefaultBudgetLevel is the level used where Finance set no control.
func DefaultBudgetLevel() string {
	if l, ok := NormalizeBudgetLevel(os.Getenv("PROCUREMENT_BUDGET_DEFAULT_CONTROL")); ok {
		return l
	}
	return BudgetLevelWarn
}

// BudgetControl is one control level as procurement applies it.
type BudgetControl struct {
	EntityID        string          `json:"entityId"`
	Dept            string          `json:"dept"`
	AccountCode     string          `json:"accountCode"`
	Level           string          `json:"level"`
	TolerancePct    decimal.Decimal `json:"tolerancePct"`
	ToleranceAmount decimal.Decimal `json:"toleranceAmount"`
	FinanceVersion  int64           `json:"financeVersion"`
	UpdatedAt       string          `json:"updatedAt,omitempty"`
	// Source says where the control came from: finance, or default when no
	// Finance control applies.
	Source string `json:"source"`
}

// tolerance is the overspend a hard stop lets through: the larger of the
// percentage of the allocation and the fixed amount.
func (c BudgetControl) tolerance(allocated decimal.Decimal) decimal.Decimal {
	t := c.TolerancePct.Mul(allocated).Div(decimal.NewFromInt(100)).Round(2)
	if c.ToleranceAmount.GreaterThan(t) {
		t = c.ToleranceAmount
	}
	if t.IsNegative() {
		return decimal.Zero
	}
	return t
}

// resolveBudgetControl finds the most specific control for an envelope:
// department + account, then department, then Finance-wide, then the
// built-in default. Local envelopes (no entity) match a control of any entity.
func resolveBudgetControl(ctx context.Context, q querier, entityID, dept, account string) (BudgetControl, error) {
	entityID, dept, account = strings.TrimSpace(entityID), CanonicalDeptCode(dept), strings.TrimSpace(account)
	var c BudgetControl
	var updated time.Time
	err := q.QueryRow(ctx, `
		SELECT entity_id, dept, account_code, level, tolerance_pct, tolerance_amount, finance_version, updated_at
		FROM budget_controls
		WHERE ($1 = '' OR entity_id = $1)
		  AND (dept = '' OR ($2 <> '' AND upper(dept) = upper($2)))
		  AND (account_code = '' OR ($3 <> '' AND account_code = $3 AND dept <> ''))
		ORDER BY (dept <> '') DESC, (account_code <> '') DESC, finance_version DESC
		LIMIT 1`, entityID, dept, account,
	).Scan(&c.EntityID, &c.Dept, &c.AccountCode, &c.Level, &c.TolerancePct, &c.ToleranceAmount, &c.FinanceVersion, &updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return BudgetControl{EntityID: entityID, Level: DefaultBudgetLevel(), Source: "default"}, nil
	}
	if err != nil {
		return c, err
	}
	c.Source = "finance"
	c.UpdatedAt = updated.UTC().Format(time.RFC3339)
	return c, nil
}

// budgetDecision is the outcome of checking a reservation against its budget.
type budgetDecision struct {
	control   BudgetControl
	basis     string // line or department
	dept      string
	period    string
	allocated decimal.Decimal
	available decimal.Decimal
	overBy    decimal.Decimal
	tolerance decimal.Decimal
	refuse    bool
}

func (d budgetDecision) over() bool { return d.overBy.IsPositive() }

// refusalNote explains a hard stop, appended to the caller's own message.
func (d budgetDecision) refusalNote() string {
	where := "this budget line"
	if d.basis == budgetBasisDepartment {
		where = fmt.Sprintf("department %s's %s total (all accounts)", d.dept, d.period)
	}
	return fmt.Sprintf("; %s has %s left and is on hard stop with a tolerance of %s, so %s over is refused",
		where, fmt2(d.available), fmt2(d.tolerance), fmt2(d.overBy))
}

// checkBudget decides whether a reservation of amount (base currency) may go
// on the locked envelope budgetID, whose balances are bal. It reserves
// nothing. A department-wide control pools the department's open Finance lines
// for the month; the pool is serialised with an advisory lock so two
// reservations on sibling lines cannot both spend the same headroom.
func (p *Procurement) checkBudget(ctx context.Context, tx pgx.Tx, budgetID string, bal envelopeBalances, amount decimal.Decimal) (budgetDecision, error) {
	var d budgetDecision
	var code, entityID, account string
	if err := tx.QueryRow(ctx, `
		SELECT code, period, COALESCE(dept, ''), account_code, entity_id FROM budgets WHERE id = $1`, budgetID,
	).Scan(&code, &d.period, &d.dept, &account, &entityID); err != nil {
		return d, err
	}
	d.dept = CanonicalDeptCode(d.dept)
	ctl, err := resolveBudgetControl(ctx, tx, entityID, d.dept, account)
	if err != nil {
		return d, err
	}
	d.control = ctl
	d.basis = budgetBasisLine
	d.allocated, d.available = bal.allocated, bal.available()
	if ctl.AccountCode == "" && isFinanceBudgetCode(code) && d.dept != "" {
		d.basis = budgetBasisDepartment
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`,
			"budget-pool:"+entityID+":"+d.period+":"+strings.ToUpper(d.dept)); err != nil {
			return d, err
		}
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(allocated), 0), COALESCE(SUM(allocated - pre_committed - committed - spent), 0)
			FROM budgets
			WHERE code LIKE 'FIN:%' AND entity_id = $1 AND period = $2
			  AND upper(COALESCE(dept, '')) = upper($3) AND period_closed_at IS NULL`,
			entityID, d.period, d.dept,
		).Scan(&d.allocated, &d.available); err != nil {
			return d, err
		}
	}
	if amount.GreaterThan(d.available) {
		d.overBy = amount.Sub(d.available)
	}
	d.tolerance = ctl.tolerance(d.allocated)
	d.refuse = ctl.Level == BudgetLevelHard && d.overBy.GreaterThan(d.tolerance)
	return d, nil
}

// recordOverrun notes a reservation that went past its budget and, unless the
// level is off, alerts the department's budget holders (in-app and email).
// Does nothing when the reservation was within budget.
func (p *Procurement) recordOverrun(ctx context.Context, tx pgx.Tx, docKind, docID, docLabel, budgetID string, amount decimal.Decimal, d budgetDecision) error {
	if !d.over() {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO budget_overruns (doc_kind, doc_id, budget_id, dept, period, basis, level, amount, available, over_by, tolerance)
		VALUES ($1, $2::uuid, NULLIF($3, '')::uuid, $4, $5, $6, $7, $8, $9, $10, $11)`,
		docKind, docID, budgetID, d.dept, d.period, d.basis, d.control.Level,
		amount.Round(2), d.available.Round(2), d.overBy.Round(2), d.tolerance.Round(2)); err != nil {
		return err
	}
	if d.control.Level == BudgetLevelOff {
		return nil
	}
	where := "its budget line"
	if d.basis == budgetBasisDepartment {
		where = "the department's month total"
	}
	title := fmt.Sprintf("Over budget: %s (%s, %s)", docLabel, d.dept, d.period)
	body := fmt.Sprintf("%s needs %s but %s had %s left, so it is %s over budget. Control level: %s",
		docLabel, fmt2(amount), where, fmt2(d.available), fmt2(d.overBy), d.control.Level)
	if d.control.Level == BudgetLevelHard {
		body += fmt.Sprintf(" (within the tolerance of %s)", fmt2(d.tolerance))
	}
	body += "."
	return p.insertBudgetAlert(ctx, tx, "budget.exceeded", budgetID, d.dept, title, body, "critical")
}

// docLabelFor returns a document's number for messages, or a plain word when
// it has none (record ids are never shown).
func docLabelFor(ctx context.Context, q querier, table, id, word string) string {
	var no string
	_ = q.QueryRow(ctx, `SELECT COALESCE(doc_no, '') FROM `+table+` WHERE id = $1`, id).Scan(&no)
	if strings.TrimSpace(no) == "" {
		return word
	}
	return no
}

// FinanceBudgetControl is one finance.budget.control_changed event.
type FinanceBudgetControl struct {
	EntityID        string
	Dept            string // '' = Finance-wide default
	AccountCode     string // '' = whole department
	Level           string
	TolerancePct    decimal.Decimal
	ToleranceAmount decimal.Decimal
	Version         int64
	Removed         bool
}

// ApplyFinanceBudgetControl mirrors a Finance control (or its removal). An
// event no newer than what is stored for that key changes nothing and returns
// ErrStaleFinanceBudget.
func (p *Procurement) ApplyFinanceBudgetControl(ctx context.Context, c FinanceBudgetControl) error {
	c.EntityID, c.AccountCode = strings.TrimSpace(c.EntityID), strings.TrimSpace(c.AccountCode)
	c.Dept = CanonicalDeptCode(c.Dept)
	if c.Dept == "" && c.AccountCode != "" {
		return fmt.Errorf("%w: an account control needs a department", ErrInvalidArgument)
	}
	level, ok := NormalizeBudgetLevel(c.Level)
	if !c.Removed && !ok {
		return fmt.Errorf("%w: unknown control level %q", ErrInvalidArgument, c.Level)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext($1))`,
		"budget-control:"+c.EntityID+":"+c.Dept+":"+c.AccountCode); err != nil {
		return err
	}
	var stored int64
	if err := tx.QueryRow(ctx, `
		SELECT GREATEST(
			COALESCE((SELECT finance_version FROM budget_controls WHERE entity_id = $1 AND dept = $2 AND account_code = $3), 0),
			COALESCE((SELECT finance_version FROM budget_control_removals WHERE entity_id = $1 AND dept = $2 AND account_code = $3), 0))`,
		c.EntityID, c.Dept, c.AccountCode).Scan(&stored); err != nil {
		return err
	}
	if c.Version > 0 && c.Version <= stored {
		return fmt.Errorf("%w: control event v%d, stored v%d", ErrStaleFinanceBudget, c.Version, stored)
	}
	detail := ""
	if c.Removed {
		if _, err := tx.Exec(ctx, `DELETE FROM budget_controls WHERE entity_id = $1 AND dept = $2 AND account_code = $3`,
			c.EntityID, c.Dept, c.AccountCode); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO budget_control_removals (entity_id, dept, account_code, finance_version)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (entity_id, dept, account_code) DO UPDATE SET finance_version = EXCLUDED.finance_version, removed_at = NOW()`,
			c.EntityID, c.Dept, c.AccountCode, c.Version); err != nil {
			return err
		}
		detail = fmt.Sprintf("finance budget control removed dept=%s account=%s v%d", c.Dept, c.AccountCode, c.Version)
	} else {
		if _, err := tx.Exec(ctx, `
			INSERT INTO budget_controls (entity_id, dept, account_code, level, tolerance_pct, tolerance_amount, finance_version, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, NOW())
			ON CONFLICT (entity_id, dept, account_code) DO UPDATE SET
				level = EXCLUDED.level, tolerance_pct = EXCLUDED.tolerance_pct,
				tolerance_amount = EXCLUDED.tolerance_amount, finance_version = EXCLUDED.finance_version,
				updated_at = NOW()`,
			c.EntityID, c.Dept, c.AccountCode, level, c.TolerancePct, c.ToleranceAmount, c.Version); err != nil {
			return err
		}
		detail = fmt.Sprintf("finance budget control dept=%s account=%s level=%s tolerance=%s%%/%s v%d",
			c.Dept, c.AccountCode, level, c.TolerancePct.String(), fmt2(c.ToleranceAmount), c.Version)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail) VALUES ($1, $2, $3, $4)`,
		"system:iag.finance", "budget-control", "budget-control:"+c.Dept, detail); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListBudgetControls returns every mirrored Finance control plus the built-in
// default, for the Budgets page.
func (p *Procurement) ListBudgetControls(ctx context.Context) ([]BudgetControl, string, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT entity_id, dept, account_code, level, tolerance_pct, tolerance_amount, finance_version, updated_at
		FROM budget_controls ORDER BY dept, account_code`)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := []BudgetControl{}
	for rows.Next() {
		var c BudgetControl
		var updated time.Time
		if err := rows.Scan(&c.EntityID, &c.Dept, &c.AccountCode, &c.Level, &c.TolerancePct, &c.ToleranceAmount, &c.FinanceVersion, &updated); err != nil {
			return nil, "", err
		}
		c.Source = "finance"
		c.UpdatedAt = updated.UTC().Format(time.RFC3339)
		out = append(out, c)
	}
	return out, DefaultBudgetLevel(), rows.Err()
}

// BudgetOverrun is the latest overspend recorded for one document.
type BudgetOverrun struct {
	DocKind   string `json:"docKind"`
	DocID     string `json:"docId"`
	DocNo     string `json:"docNo"`
	Dept      string `json:"dept"`
	Period    string `json:"period"`
	Basis     string `json:"basis"`
	Level     string `json:"level"`
	Amount    string `json:"amount"`
	Available string `json:"available"`
	OverBy    string `json:"overBy"`
	Tolerance string `json:"tolerance"`
	At        string `json:"at"`
	// Holding is true while the document still holds its reservation (not
	// rejected, cancelled or back in draft).
	Holding bool `json:"holding"`
}

// ListBudgetOverruns returns the latest overrun per document, newest first,
// optionally for one period (YYYY-MM) and only for departments allowDept accepts.
func (p *Procurement) ListBudgetOverruns(ctx context.Context, period string, allowDept func(string) bool, limit int) ([]BudgetOverrun, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := p.pool.Query(ctx, `
		SELECT DISTINCT ON (o.doc_kind, o.doc_id)
			o.doc_kind, o.doc_id::text,
			COALESCE(r.doc_no, po.doc_no, ''),
			o.dept, o.period, o.basis, o.level, o.amount, o.available, o.over_by, o.tolerance, o.created_at,
			CASE WHEN o.doc_kind = 'requisition' THEN COALESCE(r.budget_committed AND NOT r.pre_released, FALSE)
			     ELSE COALESCE(po.budget_committed, FALSE) END
		FROM budget_overruns o
		LEFT JOIN requisitions r ON o.doc_kind = 'requisition' AND r.id = o.doc_id
		LEFT JOIN purchase_orders po ON o.doc_kind = 'purchase_order' AND po.id = o.doc_id
		WHERE ($1 = '' OR o.period = $1)
		ORDER BY o.doc_kind, o.doc_id, o.created_at DESC, o.id DESC`, strings.TrimSpace(period))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BudgetOverrun{}
	for rows.Next() {
		var o BudgetOverrun
		var amount, available, overBy, tolerance decimal.Decimal
		var at time.Time
		if err := rows.Scan(&o.DocKind, &o.DocID, &o.DocNo, &o.Dept, &o.Period, &o.Basis, &o.Level,
			&amount, &available, &overBy, &tolerance, &at, &o.Holding); err != nil {
			return nil, err
		}
		if allowDept != nil && !allowDept(o.Dept) {
			continue
		}
		o.Amount, o.Available, o.OverBy, o.Tolerance = fmt2(amount), fmt2(available), fmt2(overBy), fmt2(tolerance)
		o.At = at.UTC().Format(time.RFC3339)
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Newest first across documents.
	sort.SliceStable(out, func(i, j int) bool { return out[i].At > out[j].At })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

package repo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Budget planning (migration 045): objectives → weekly activities → budget
// work lines → procurement plan items on one budget allocation, plus advisory
// quarterly caps. Nothing here commits or spends budget; the figures a plan
// shows beside its allocation are estimates only.

// PlanStatuses are the statuses an activity or a plan item can carry.
var PlanStatuses = []string{"Not started", "Planned", "In progress", "Done", "Delayed"}

// PlanBudget is a budget allocation as the planning pages show it.
type PlanBudget struct {
	ID        string  `json:"id"`
	Code      string  `json:"code"`
	Dept      string  `json:"dept"`
	Period    string  `json:"period"`
	Currency  string  `json:"currency"`
	Year      int     `json:"year"`
	Allocated float64 `json:"allocated"`
	Committed float64 `json:"committed"`
	Spent     float64 `json:"spent"`
	Remaining float64 `json:"remaining"`
	// Closed is true once the allocation's period is closed; its plan is
	// then read-only.
	Closed bool `json:"closed"`
}

type PlanObjective struct {
	ID       string `json:"id"`
	BudgetID string `json:"budgetId"`
	Ref      string `json:"ref"`
	Title    string `json:"title"`
	Owner    string `json:"owner"`
	KPI      string `json:"kpi"`
	Risks    string `json:"risks"`
}

type PlanActivity struct {
	ID           string `json:"id"`
	BudgetID     string `json:"budgetId"`
	ObjectiveID  string `json:"objectiveId"`
	Ref          string `json:"ref"`
	WeekStart    string `json:"weekStart"`
	Quarter      int    `json:"quarter"`
	Owner        string `json:"owner"`
	Title        string `json:"title"`
	Deliverable  string `json:"deliverable"`
	Resources    string `json:"resources"`
	Status       string `json:"status"`
	RecoveryDate string `json:"recoveryDate"`
	Remarks      string `json:"remarks"`
}

type PlanWorkLine struct {
	ID         string    `json:"id"`
	BudgetID   string    `json:"budgetId"`
	ActivityID string    `json:"activityId"`
	Ref        string    `json:"ref"`
	Category   string    `json:"category"`
	Title      string    `json:"title"`
	Unit       string    `json:"unit"`
	UnitCost   float64   `json:"unitCost"`
	MonthlyQty []float64 `json:"monthlyQty"`
	Total      float64   `json:"total"`
	Note       string    `json:"note"`
}

type PlanItem struct {
	ID             string  `json:"id"`
	BudgetID       string  `json:"budgetId"`
	WorkLineID     string  `json:"workLineId"`
	Ref            string  `json:"ref"`
	Quarter        int     `json:"quarter"`
	NeededBy       string  `json:"neededBy"`
	Item           string  `json:"item"`
	Basis          string  `json:"basis"`
	Qty            float64 `json:"qty"`
	Unit           string  `json:"unit"`
	EstUnitPrice   float64 `json:"estUnitPrice"`
	EstTotal       float64 `json:"estTotal"`
	Status         string  `json:"status"`
	Owner          string  `json:"owner"`
	Note           string  `json:"note"`
	LinkedRequests int     `json:"linkedRequests"`
}

// PlanQuarter compares one quarter's advisory cap with what is planned in it.
type PlanQuarter struct {
	Quarter int `json:"quarter"`
	// Cap is nil until quarterly caps are set.
	Cap *float64 `json:"cap"`
	// WorkPlan is the budget work lines' monthly quantity × unit cost.
	WorkPlan float64 `json:"workPlan"`
	// PlanEstimate is the procurement plan items' quantity × estimated price.
	PlanEstimate float64 `json:"planEstimate"`
}

// BudgetPlan is everything the three planning tabs show for one allocation.
type BudgetPlan struct {
	Budget     PlanBudget      `json:"budget"`
	Objectives []PlanObjective `json:"objectives"`
	Activities []PlanActivity  `json:"activities"`
	WorkLines  []PlanWorkLine  `json:"workLines"`
	Items      []PlanItem      `json:"items"`
	Quarters   []PlanQuarter   `json:"quarters"`
}

func quarterOf(t time.Time) int { return int(t.Month()-1)/3 + 1 }

// budgetYear reads the allocation year from its period ("2027", "2027-01",
// "FY2027") or, failing that, its period end. 0 when neither says.
func budgetYear(period string, periodEnd *time.Time) int {
	digits := strings.Builder{}
	for _, r := range period {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
			if digits.Len() == 4 {
				break
			}
		} else if digits.Len() > 0 {
			digits.Reset()
		}
	}
	if digits.Len() == 4 {
		if y, err := strconv.Atoi(digits.String()); err == nil && y >= 2000 && y <= 2100 {
			return y
		}
	}
	if periodEnd != nil {
		return periodEnd.Year()
	}
	return 0
}

func planDay(s string) (*time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil, fmt.Errorf("%w: dates are YYYY-MM-DD, got %q", ErrInvalidArgument, s)
	}
	return &t, nil
}

func validPlanStatus(s string) bool {
	for _, v := range PlanStatuses {
		if v == s {
			return true
		}
	}
	return false
}

// planErr turns constraint violations into the domain errors the handlers map.
func planErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return fmt.Errorf("%w: that reference is already used in this allocation's plan", ErrConflict)
		case "23001":
			// ON DELETE RESTRICT (objectives under activities) raises
			// restrict_violation, not 23503; it used to surface as a 500.
			return fmt.Errorf("%w: other plan entries depend on this one; remove or move them first", ErrConflict)
		case "23503":
			if strings.Contains(pe.Message, "update or delete") {
				return fmt.Errorf("%w: other plan entries depend on this one; remove or move them first", ErrConflict)
			}
			return fmt.Errorf("%w: a linked plan entry does not exist", ErrInvalidArgument)
		case "23514":
			return fmt.Errorf("%w: %s", ErrInvalidArgument, pe.ConstraintName)
		}
	}
	return err
}

// PlanBudgetByID loads one allocation.
func (p *Procurement) PlanBudgetByID(ctx context.Context, id string) (PlanBudget, error) {
	var b PlanBudget
	var periodEnd *time.Time
	err := p.pool.QueryRow(ctx, `
		SELECT id::text, code, COALESCE(dept, ''), COALESCE(period, ''), COALESCE(currency, ''),
		       allocated::float8, (committed + pre_committed)::float8, spent::float8, remaining::float8, period_end,
		       period_closed_at IS NOT NULL
		FROM budgets WHERE id::text = $1`, strings.TrimSpace(id)).
		Scan(&b.ID, &b.Code, &b.Dept, &b.Period, &b.Currency, &b.Allocated, &b.Committed, &b.Spent, &b.Remaining, &periodEnd, &b.Closed)
	if err != nil {
		return b, planErr(err)
	}
	b.Year = budgetYear(b.Period, periodEnd)
	return b, nil
}

// ListPlanBudgets lists allocations, newest period first. allowDept filters
// them to the caller's departments (nil = all).
func (p *Procurement) ListPlanBudgets(ctx context.Context, allowDept func(string) bool) ([]PlanBudget, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id::text, code, COALESCE(dept, ''), COALESCE(period, ''), COALESCE(currency, ''),
		       allocated::float8, (committed + pre_committed)::float8, spent::float8, remaining::float8, period_end
		FROM budgets WHERE period_closed_at IS NULL
		ORDER BY period DESC, dept, code`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PlanBudget{}
	for rows.Next() {
		var b PlanBudget
		var periodEnd *time.Time
		if err := rows.Scan(&b.ID, &b.Code, &b.Dept, &b.Period, &b.Currency, &b.Allocated, &b.Committed, &b.Spent, &b.Remaining, &periodEnd); err != nil {
			return nil, err
		}
		b.Year = budgetYear(b.Period, periodEnd)
		if allowDept == nil || allowDept(b.Dept) {
			out = append(out, b)
		}
	}
	return out, rows.Err()
}

// GetBudgetPlan loads the whole plan for one allocation.
func (p *Procurement) GetBudgetPlan(ctx context.Context, budgetID string) (*BudgetPlan, error) {
	b, err := p.PlanBudgetByID(ctx, budgetID)
	if err != nil {
		return nil, err
	}
	plan := &BudgetPlan{Budget: b, Objectives: []PlanObjective{}, Activities: []PlanActivity{}, WorkLines: []PlanWorkLine{}, Items: []PlanItem{}}

	rows, err := p.pool.Query(ctx, `
		SELECT id::text, ref, title, owner, kpi, risks FROM budget_objectives
		WHERE budget_id = $1::uuid ORDER BY ref`, b.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		o := PlanObjective{BudgetID: b.ID}
		if err := rows.Scan(&o.ID, &o.Ref, &o.Title, &o.Owner, &o.KPI, &o.Risks); err != nil {
			rows.Close()
			return nil, err
		}
		plan.Objectives = append(plan.Objectives, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = p.pool.Query(ctx, `
		SELECT id::text, objective_id::text, ref, week_start, owner, title, deliverable, resources, status, recovery_date, remarks
		FROM budget_activities WHERE budget_id = $1::uuid ORDER BY week_start, ref`, b.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		a := PlanActivity{BudgetID: b.ID}
		var week time.Time
		var recovery *time.Time
		if err := rows.Scan(&a.ID, &a.ObjectiveID, &a.Ref, &week, &a.Owner, &a.Title, &a.Deliverable, &a.Resources, &a.Status, &recovery, &a.Remarks); err != nil {
			rows.Close()
			return nil, err
		}
		a.WeekStart, a.Quarter, a.RecoveryDate = week.Format("2006-01-02"), quarterOf(week), dayStr(recovery)
		plan.Activities = append(plan.Activities, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var workByQuarter [4]float64
	rows, err = p.pool.Query(ctx, `
		SELECT id::text, activity_id::text, ref, category, title, unit, unit_cost::float8, monthly_qty::float8[], note
		FROM budget_work_lines WHERE budget_id = $1::uuid ORDER BY ref`, b.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		l := PlanWorkLine{BudgetID: b.ID}
		if err := rows.Scan(&l.ID, &l.ActivityID, &l.Ref, &l.Category, &l.Title, &l.Unit, &l.UnitCost, &l.MonthlyQty, &l.Note); err != nil {
			rows.Close()
			return nil, err
		}
		for m, q := range l.MonthlyQty {
			amount := q * l.UnitCost
			l.Total += amount
			if m < 12 {
				workByQuarter[m/3] += amount
			}
		}
		l.Total = round2(l.Total)
		plan.WorkLines = append(plan.WorkLines, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var estByQuarter [4]float64
	rows, err = p.pool.Query(ctx, `
		SELECT i.id::text, i.work_line_id::text, i.ref, i.quarter, i.needed_by, i.item, i.basis, i.qty::float8, i.unit,
		       i.est_unit_price::float8, i.status, i.owner, i.note,
		       (SELECT COUNT(*) FROM requisitions r WHERE r.plan_item_id = i.id)
		FROM procurement_plan_items i WHERE i.budget_id = $1::uuid ORDER BY i.quarter, i.needed_by NULLS LAST, i.ref`, b.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		it := PlanItem{BudgetID: b.ID}
		var needed *time.Time
		if err := rows.Scan(&it.ID, &it.WorkLineID, &it.Ref, &it.Quarter, &needed, &it.Item, &it.Basis, &it.Qty, &it.Unit,
			&it.EstUnitPrice, &it.Status, &it.Owner, &it.Note, &it.LinkedRequests); err != nil {
			rows.Close()
			return nil, err
		}
		it.NeededBy = dayStr(needed)
		it.EstTotal = round2(it.Qty * it.EstUnitPrice)
		if it.Quarter >= 1 && it.Quarter <= 4 {
			estByQuarter[it.Quarter-1] += it.EstTotal
		}
		plan.Items = append(plan.Items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var caps [4]*float64
	rows, err = p.pool.Query(ctx, `SELECT quarter, amount::float8 FROM budget_quarter_caps WHERE budget_id = $1::uuid`, b.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var q int
		var amount float64
		if err := rows.Scan(&q, &amount); err != nil {
			rows.Close()
			return nil, err
		}
		if q >= 1 && q <= 4 {
			v := amount
			caps[q-1] = &v
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := 0; i < 4; i++ {
		plan.Quarters = append(plan.Quarters, PlanQuarter{
			Quarter: i + 1, Cap: caps[i], WorkPlan: round2(workByQuarter[i]), PlanEstimate: round2(estByQuarter[i]),
		})
	}
	return plan, nil
}

func round2(v float64) float64 {
	if v < 0 {
		return -float64(int64(-v*100+0.5)) / 100
	}
	return float64(int64(v*100+0.5)) / 100
}

/* Writes ------------------------------------------------------------------ */

// planTx runs fn in a transaction after checking the allocation exists and is
// open, then records one audit entry against the allocation, so a budget's
// change history shows its planning changes.
func (p *Procurement) planTx(ctx context.Context, budgetID, actor, action string, fn func(tx pgx.Tx, b PlanBudget) (string, error)) error {
	b, err := p.PlanBudgetByID(ctx, budgetID)
	if err != nil {
		return err
	}
	if b.Closed {
		return fmt.Errorf("%w: this allocation's period is closed, so its plan is read-only", ErrConflict)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	detail, err := fn(tx, b)
	if err != nil {
		return planErr(err)
	}
	if err := p.auditTx(ctx, tx, actor, action, b.ID, detail); err != nil {
		return err
	}
	return planErr(tx.Commit(ctx))
}

func need(field, v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidArgument, field)
	}
	return nil
}

// ObjectiveInput is a full objective as its form sends it.
type ObjectiveInput struct {
	Ref, Title, Owner, KPI, Risks string
}

func (in ObjectiveInput) validate() error {
	if err := need("ref", in.Ref); err != nil {
		return err
	}
	if err := need("title", in.Title); err != nil {
		return err
	}
	return need("kpi", in.KPI)
}

// SaveObjective creates (id "") or replaces an objective.
func (p *Procurement) SaveObjective(ctx context.Context, budgetID, id string, in ObjectiveInput, actor string) (string, error) {
	if err := in.validate(); err != nil {
		return "", err
	}
	out := id
	err := p.planTx(ctx, budgetID, actor, "plan_objective", func(tx pgx.Tx, b PlanBudget) (string, error) {
		if id == "" {
			err := tx.QueryRow(ctx, `
				INSERT INTO budget_objectives (budget_id, ref, title, owner, kpi, risks, created_by)
				VALUES ($1::uuid, $2, $3, $4, $5, $6, $7) RETURNING id::text`,
				b.ID, strings.TrimSpace(in.Ref), strings.TrimSpace(in.Title), strings.TrimSpace(in.Owner),
				strings.TrimSpace(in.KPI), strings.TrimSpace(in.Risks), actor).Scan(&out)
			return "objective " + strings.TrimSpace(in.Ref) + " added", err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE budget_objectives SET ref = $3, title = $4, owner = $5, kpi = $6, risks = $7, updated_at = NOW()
			WHERE id::text = $1 AND budget_id = $2::uuid`,
			id, b.ID, strings.TrimSpace(in.Ref), strings.TrimSpace(in.Title), strings.TrimSpace(in.Owner),
			strings.TrimSpace(in.KPI), strings.TrimSpace(in.Risks))
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrNotFound
		}
		return "objective " + strings.TrimSpace(in.Ref) + " updated", err
	})
	return out, err
}

// ActivityInput is a full weekly activity as its form sends it.
type ActivityInput struct {
	ObjectiveID, Ref, WeekStart, Owner, Title, Deliverable, Resources, Status, RecoveryDate, Remarks string
}

// SaveActivity creates (id "") or replaces a weekly activity. The week must
// start on a Monday in the allocation's year; a Delayed activity needs a
// recovery date on or after its week. An activity whose plan items sit in a
// quarter cannot move to another quarter until they are moved.
func (p *Procurement) SaveActivity(ctx context.Context, budgetID, id string, in ActivityInput, actor string) (string, error) {
	for _, f := range [][2]string{{"objectiveId", in.ObjectiveID}, {"ref", in.Ref}, {"weekStart", in.WeekStart}, {"title", in.Title}, {"deliverable", in.Deliverable}} {
		if err := need(f[0], f[1]); err != nil {
			return "", err
		}
	}
	week, err := planDay(in.WeekStart)
	if err != nil {
		return "", err
	}
	if week.Weekday() != time.Monday {
		return "", fmt.Errorf("%w: weekStart must be a Monday", ErrInvalidArgument)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "Planned"
	}
	if !validPlanStatus(status) {
		return "", fmt.Errorf("%w: status is one of %s", ErrInvalidArgument, strings.Join(PlanStatuses, ", "))
	}
	recovery, err := planDay(in.RecoveryDate)
	if err != nil {
		return "", err
	}
	if status == "Delayed" && (recovery == nil || recovery.Before(*week)) {
		return "", fmt.Errorf("%w: a delayed activity needs a recovery date on or after its week", ErrInvalidArgument)
	}
	if status != "Delayed" {
		recovery = nil
	}
	out := id
	err = p.planTx(ctx, budgetID, actor, "plan_activity", func(tx pgx.Tx, b PlanBudget) (string, error) {
		if b.Year != 0 && week.Year() != b.Year {
			return "", fmt.Errorf("%w: weekStart must fall in the allocation year %d", ErrInvalidArgument, b.Year)
		}
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM budget_objectives WHERE id::text = $1 AND budget_id = $2::uuid)`,
			in.ObjectiveID, b.ID).Scan(&ok); err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%w: the objective is not part of this allocation's plan", ErrInvalidArgument)
		}
		args := []any{b.ID, strings.TrimSpace(in.ObjectiveID), strings.TrimSpace(in.Ref), *week, strings.TrimSpace(in.Owner),
			strings.TrimSpace(in.Title), strings.TrimSpace(in.Deliverable), strings.TrimSpace(in.Resources), status, recovery,
			strings.TrimSpace(in.Remarks)}
		if id == "" {
			err := tx.QueryRow(ctx, `
				INSERT INTO budget_activities (budget_id, objective_id, ref, week_start, owner, title, deliverable, resources, status, recovery_date, remarks, created_by)
				VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id::text`,
				append(args, actor)...).Scan(&out)
			return "activity " + strings.TrimSpace(in.Ref) + " added", err
		}
		var moved int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM procurement_plan_items i JOIN budget_work_lines l ON l.id = i.work_line_id
			WHERE l.activity_id::text = $1 AND i.quarter <> $2`, id, quarterOf(*week)).Scan(&moved); err != nil {
			return "", err
		}
		if moved > 0 {
			return "", fmt.Errorf("%w: move or unlink this activity's %d procurement plan item(s) before changing its quarter", ErrConflict, moved)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE budget_activities SET objective_id = $2::uuid, ref = $3, week_start = $4, owner = $5, title = $6,
				deliverable = $7, resources = $8, status = $9, recovery_date = $10, remarks = $11, updated_at = NOW()
			WHERE id::text = $12 AND budget_id = $1::uuid`, append(args, id)...)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrNotFound
		}
		return "activity " + strings.TrimSpace(in.Ref) + " updated", err
	})
	return out, err
}

// WorkLineInput is a full budget work line as its form sends it.
type WorkLineInput struct {
	ActivityID, Ref, Category, Title, Unit, Note string
	UnitCost                                     float64
	MonthlyQty                                   []float64
}

// SaveWorkLine creates (id "") or replaces a budget work line: twelve monthly
// quantities, at least one above zero. A line with plan items keeps its
// activity until they are unlinked.
func (p *Procurement) SaveWorkLine(ctx context.Context, budgetID, id string, in WorkLineInput, actor string) (string, error) {
	for _, f := range [][2]string{{"activityId", in.ActivityID}, {"ref", in.Ref}, {"title", in.Title}} {
		if err := need(f[0], f[1]); err != nil {
			return "", err
		}
	}
	if len(in.MonthlyQty) != 12 {
		return "", fmt.Errorf("%w: monthlyQty needs twelve monthly quantities", ErrInvalidArgument)
	}
	hasQty := false
	for _, q := range in.MonthlyQty {
		if q < 0 {
			return "", fmt.Errorf("%w: monthly quantities cannot be negative", ErrInvalidArgument)
		}
		hasQty = hasQty || q > 0
	}
	if !hasQty {
		return "", fmt.Errorf("%w: enter a quantity in at least one month", ErrInvalidArgument)
	}
	if in.UnitCost < 0 {
		return "", fmt.Errorf("%w: unitCost cannot be negative", ErrInvalidArgument)
	}
	out := id
	err := p.planTx(ctx, budgetID, actor, "plan_work_line", func(tx pgx.Tx, b PlanBudget) (string, error) {
		var ok bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM budget_activities WHERE id::text = $1 AND budget_id = $2::uuid)`,
			in.ActivityID, b.ID).Scan(&ok); err != nil {
			return "", err
		}
		if !ok {
			return "", fmt.Errorf("%w: the activity is not part of this allocation's plan", ErrInvalidArgument)
		}
		args := []any{b.ID, strings.TrimSpace(in.ActivityID), strings.TrimSpace(in.Ref), strings.TrimSpace(in.Category),
			strings.TrimSpace(in.Title), strings.TrimSpace(in.Unit), in.UnitCost, in.MonthlyQty, strings.TrimSpace(in.Note)}
		if id == "" {
			err := tx.QueryRow(ctx, `
				INSERT INTO budget_work_lines (budget_id, activity_id, ref, category, title, unit, unit_cost, monthly_qty, note, created_by)
				VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8::numeric[], $9, $10) RETURNING id::text`,
				append(args, actor)...).Scan(&out)
			return "budget work line " + strings.TrimSpace(in.Ref) + " added", err
		}
		var linked int
		if err := tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM procurement_plan_items i JOIN budget_work_lines l ON l.id = i.work_line_id
			WHERE l.id::text = $1 AND l.activity_id::text <> $2`, id, strings.TrimSpace(in.ActivityID)).Scan(&linked); err != nil {
			return "", err
		}
		if linked > 0 {
			return "", fmt.Errorf("%w: unlink this line's %d procurement plan item(s) before changing its activity", ErrConflict, linked)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE budget_work_lines SET activity_id = $2::uuid, ref = $3, category = $4, title = $5, unit = $6,
				unit_cost = $7, monthly_qty = $8::numeric[], note = $9, updated_at = NOW()
			WHERE id::text = $10 AND budget_id = $1::uuid`, append(args, id)...)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrNotFound
		}
		return "budget work line " + strings.TrimSpace(in.Ref) + " updated", err
	})
	return out, err
}

// PlanItemInput is a full procurement plan item as its form sends it.
type PlanItemInput struct {
	WorkLineID, Ref, NeededBy, Item, Basis, Unit, Status, Owner, Note string
	Quarter                                                           int
	Qty, EstUnitPrice                                                 float64
}

// SavePlanItem creates (id "") or replaces a sourcing requirement. It sits in
// the quarter of the activity behind its budget work line.
func (p *Procurement) SavePlanItem(ctx context.Context, budgetID, id string, in PlanItemInput, actor string) (string, error) {
	for _, f := range [][2]string{{"workLineId", in.WorkLineID}, {"ref", in.Ref}, {"item", in.Item}} {
		if err := need(f[0], f[1]); err != nil {
			return "", err
		}
	}
	if in.Quarter < 1 || in.Quarter > 4 {
		return "", fmt.Errorf("%w: quarter is 1 to 4", ErrInvalidArgument)
	}
	if in.Qty <= 0 {
		return "", fmt.Errorf("%w: qty must be above zero", ErrInvalidArgument)
	}
	if in.EstUnitPrice < 0 {
		return "", fmt.Errorf("%w: estUnitPrice cannot be negative", ErrInvalidArgument)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "Planned"
	}
	if !validPlanStatus(status) {
		return "", fmt.Errorf("%w: status is one of %s", ErrInvalidArgument, strings.Join(PlanStatuses, ", "))
	}
	needed, err := planDay(in.NeededBy)
	if err != nil {
		return "", err
	}
	out := id
	err = p.planTx(ctx, budgetID, actor, "plan_item", func(tx pgx.Tx, b PlanBudget) (string, error) {
		var week time.Time
		err := tx.QueryRow(ctx, `
			SELECT a.week_start FROM budget_work_lines l JOIN budget_activities a ON a.id = l.activity_id
			WHERE l.id::text = $1 AND l.budget_id = $2::uuid`, in.WorkLineID, b.ID).Scan(&week)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", fmt.Errorf("%w: the budget work line is not part of this allocation's plan", ErrInvalidArgument)
		}
		if err != nil {
			return "", err
		}
		if q := quarterOf(week); q != in.Quarter {
			return "", fmt.Errorf("%w: this line's activity is in Q%d, so its plan items are too", ErrInvalidArgument, q)
		}
		args := []any{b.ID, strings.TrimSpace(in.WorkLineID), strings.TrimSpace(in.Ref), in.Quarter, needed,
			strings.TrimSpace(in.Item), strings.TrimSpace(in.Basis), in.Qty, strings.TrimSpace(in.Unit), in.EstUnitPrice,
			status, strings.TrimSpace(in.Owner), strings.TrimSpace(in.Note)}
		if id == "" {
			err := tx.QueryRow(ctx, `
				INSERT INTO procurement_plan_items (budget_id, work_line_id, ref, quarter, needed_by, item, basis, qty, unit,
					est_unit_price, status, owner, note, created_by)
				VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) RETURNING id::text`,
				append(args, actor)...).Scan(&out)
			return "plan item " + strings.TrimSpace(in.Ref) + " added", err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE procurement_plan_items SET work_line_id = $2::uuid, ref = $3, quarter = $4, needed_by = $5, item = $6,
				basis = $7, qty = $8, unit = $9, est_unit_price = $10, status = $11, owner = $12, note = $13, updated_at = NOW()
			WHERE id::text = $14 AND budget_id = $1::uuid`, append(args, id)...)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrNotFound
		}
		return "plan item " + strings.TrimSpace(in.Ref) + " updated", err
	})
	return out, err
}

// planTables are the deletable plan entries, by the route segment naming them.
var planTables = map[string]struct{ table, label string }{
	"objectives": {"budget_objectives", "objective"},
	"activities": {"budget_activities", "activity"},
	"work-lines": {"budget_work_lines", "budget work line"},
	"items":      {"procurement_plan_items", "plan item"},
}

// DeletePlanEntry removes one entry. Entries others depend on are refused
// (ErrConflict); deleting a plan item unlinks the requests that pointed at it.
func (p *Procurement) DeletePlanEntry(ctx context.Context, budgetID, kind, id, actor string) error {
	t, ok := planTables[kind]
	if !ok {
		return ErrNotFound
	}
	return p.planTx(ctx, budgetID, actor, "plan_delete", func(tx pgx.Tx, b PlanBudget) (string, error) {
		var ref string
		err := tx.QueryRow(ctx, `DELETE FROM `+t.table+` WHERE id::text = $1 AND budget_id = $2::uuid RETURNING ref`, id, b.ID).Scan(&ref)
		return t.label + " " + ref + " removed", err
	})
}

// SetQuarterCaps replaces the allocation's four advisory quarterly caps (nil
// clears them). Together they may be less than the allocation, never more.
func (p *Procurement) SetQuarterCaps(ctx context.Context, budgetID string, caps []float64, actor string) error {
	if caps != nil && len(caps) != 4 {
		return fmt.Errorf("%w: give four quarterly caps, or none to clear them", ErrInvalidArgument)
	}
	total := 0.0
	for _, c := range caps {
		if c < 0 {
			return fmt.Errorf("%w: a quarterly cap cannot be negative", ErrInvalidArgument)
		}
		total += c
	}
	return p.planTx(ctx, budgetID, actor, "plan_quarter_caps", func(tx pgx.Tx, b PlanBudget) (string, error) {
		if round2(total) > round2(b.Allocated) {
			return "", fmt.Errorf("%w: quarterly caps total %.2f, above the annual allocation %.2f", ErrInvalidArgument, total, b.Allocated)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM budget_quarter_caps WHERE budget_id = $1::uuid`, b.ID); err != nil {
			return "", err
		}
		for i, c := range caps {
			if _, err := tx.Exec(ctx, `
				INSERT INTO budget_quarter_caps (budget_id, quarter, amount, updated_by) VALUES ($1::uuid, $2, $3, $4)`,
				b.ID, i+1, c, actor); err != nil {
				return "", err
			}
		}
		if caps == nil {
			return "quarterly caps cleared", nil
		}
		return fmt.Sprintf("quarterly caps set: %.2f / %.2f / %.2f / %.2f", caps[0], caps[1], caps[2], caps[3]), nil
	})
}

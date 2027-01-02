package repo

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/models"
)

// Approval limits: how much each person or role may approve (migration 083).
// The bands and desks still say who signs and in what order; a limit says how
// large an amount the person giving the last approval may pass.

const (
	LimitDepartment  = "department"
	LimitProcurement = "procurement"

	// StatusAwaitingDepartment is a request its own department has still to
	// approve. Procurement cannot act on it until then.
	StatusAwaitingDepartment = "Awaiting Department"
)

// ApprovalLimit is one line of the list. MaxAmount nil means any amount.
type ApprovalLimit struct {
	ID         string   `json:"id"`
	Level      string   `json:"level"`
	Department string   `json:"department"`
	HolderKind string   `json:"holderKind"` // person | role
	Holder     string   `json:"holder"`     // a sign-in email, or a role's name
	HolderName string   `json:"holderName"`
	MaxAmount  *float64 `json:"maxAmount"`
	UpdatedBy  string   `json:"updatedBy"`
	UpdatedAt  string   `json:"updatedAt"`
}

// Signer is the person whose sign-in a call carries.
type Signer struct {
	Email string
	Roles []string
	// Super may change any limit, their own included.
	Super bool
}

type signerCtxKey struct{}

// WithSigner says who is signing, for the limit checks.
func WithSigner(ctx context.Context, s Signer) context.Context {
	return context.WithValue(ctx, signerCtxKey{}, s)
}

func signerFrom(ctx context.Context) (Signer, bool) {
	s, ok := ctx.Value(signerCtxKey{}).(Signer)
	return s, ok && strings.TrimSpace(s.Email) != ""
}

func (s Signer) hasRole(name string) bool {
	for _, r := range s.Roles {
		if strings.EqualFold(strings.TrimSpace(r), strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}

func (l ApprovalLimit) heldBy(s Signer) bool {
	if l.HolderKind == "person" {
		return sameActor(l.Holder, s.Email)
	}
	return s.hasRole(l.Holder)
}

// higher reports whether limit a passes more than b.
func higher(a, b *float64) bool { return b != nil && (a == nil || *a > *b) }

// limitOf is the signer's own limit: the one set for them by name, else the
// highest of their roles'. ok is false when none names them.
func limitOf(limits []ApprovalLimit, s Signer) (limit *float64, ok bool) {
	for _, l := range limits {
		if l.HolderKind == "person" && l.heldBy(s) {
			return l.MaxAmount, true
		}
	}
	for _, l := range limits {
		if l.HolderKind == "role" && l.heldBy(s) && (!ok || higher(l.MaxAmount, limit)) {
			limit, ok = l.MaxAmount, true
		}
	}
	return limit, ok
}

func covers(limit *float64, amount float64) bool {
	return limit == nil || amount-*limit <= approvalEpsilon
}

// topLimit is the highest limit on the list.
func topLimit(limits []ApprovalLimit) *float64 {
	if len(limits) == 0 {
		zero := 0.0
		return &zero
	}
	top := limits[0].MaxAmount
	for _, l := range limits[1:] {
		if higher(l.MaxAmount, top) {
			top = l.MaxAmount
		}
	}
	return top
}

// forDepartment is the list that applies to a department: its own, else the one
// for every department.
func forDepartment(limits []ApprovalLimit, dept string) []ApprovalLimit {
	code := CanonicalDeptCode(dept)
	var own, all []ApprovalLimit
	for _, l := range limits {
		switch {
		case l.Department == "":
			all = append(all, l)
		case strings.EqualFold(CanonicalDeptCode(l.Department), code):
			own = append(own, l)
		}
	}
	if len(own) > 0 {
		return own
	}
	return all
}

// departmentVerdict says why the signer may not approve amount for the
// department, "" when they may. An amount above everyone's limit is for the
// person with the highest one: it goes on to Procurement, whose desks decide.
func departmentVerdict(limits []ApprovalLimit, s Signer, amount float64) string {
	if len(limits) == 0 {
		return ""
	}
	limit, ok := limitOf(limits, s)
	if !ok {
		return "You are not one of the people who approve for this department."
	}
	if covers(limit, amount) || !higher(topLimit(limits), limit) {
		return ""
	}
	return overLimit(*limit, amount)
}

func overLimit(limit, amount float64) string {
	return fmt.Sprintf("You may approve up to %s %s and this is %s %s. Someone with a higher limit must approve it.",
		BaseCurrency(), wholeAmount(limit), BaseCurrency(), wholeAmount(amount))
}

// wholeAmount writes 5000000 as 5,000,000.
func wholeAmount(v float64) string {
	s := decimal.NewFromFloat(v).Round(2).String()
	whole, frac, _ := strings.Cut(s, ".")
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if frac != "" {
		whole += "." + frac
	}
	return whole
}

func (p *Procurement) approvalLimits(ctx context.Context, q querier, level string) ([]ApprovalLimit, error) {
	rows, err := q.Query(ctx, `
		SELECT id::text, level, department, holder_kind, holder, holder_name, max_amount::float8, updated_by, updated_at
		FROM approval_limits WHERE $1 = '' OR level = $1
		ORDER BY level, department, max_amount DESC NULLS FIRST, lower(holder_name), lower(holder)`, level)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ApprovalLimit{}
	for rows.Next() {
		var l ApprovalLimit
		var at time.Time
		if err := rows.Scan(&l.ID, &l.Level, &l.Department, &l.HolderKind, &l.Holder, &l.HolderName, &l.MaxAmount, &l.UpdatedBy, &at); err != nil {
			return nil, err
		}
		l.UpdatedAt = at.UTC().Format(time.RFC3339)
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListApprovalLimits is the whole list.
func (p *Procurement) ListApprovalLimits(ctx context.Context) ([]ApprovalLimit, error) {
	return p.approvalLimits(ctx, p.pool, "")
}

// DepartmentsInUse are the departments requests and budgets name, by their
// code, so a limit is set for one that exists.
func (p *Procurement) DepartmentsInUse(ctx context.Context) ([]string, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT DISTINCT btrim(dept) FROM (SELECT dept FROM requisitions UNION ALL SELECT dept FROM budgets) d
		WHERE btrim(COALESCE(dept, '')) <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	out := []string{}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		if code := CanonicalDeptCode(d); !seen[code] {
			seen[code] = true
			out = append(out, code)
		}
	}
	slices.Sort(out)
	return out, rows.Err()
}

// mayChange refuses a change to the changer's own limit.
func (l ApprovalLimit) mayChange(s Signer) error {
	if !s.Super && l.heldBy(s) {
		return refuse(ErrForbidden, "You cannot change your own approval limit. Ask someone else who sets limits.")
	}
	return nil
}

// SaveApprovalLimit sets one person's or role's limit, replacing the one they
// had at that level and department.
func (p *Procurement) SaveApprovalLimit(ctx context.Context, in ApprovalLimit, by Signer) (*ApprovalLimit, error) {
	in.Level = strings.ToLower(strings.TrimSpace(in.Level))
	in.HolderKind = strings.ToLower(strings.TrimSpace(in.HolderKind))
	in.Department, in.Holder = CanonicalDeptCode(in.Department), strings.TrimSpace(in.Holder)
	in.HolderName = strings.TrimSpace(in.HolderName)
	switch {
	case in.Level != LimitDepartment && in.Level != LimitProcurement:
		return nil, refuse(ErrInvalidArgument, "Choose the level: department or procurement.")
	case in.HolderKind != "person" && in.HolderKind != "role":
		return nil, refuse(ErrInvalidArgument, "Choose a person or a role.")
	case in.Holder == "" || len(in.Holder) > 200:
		return nil, refuse(ErrInvalidArgument, "Choose who the limit is for.")
	case in.HolderKind == "person" && !strings.Contains(in.Holder, "@"):
		return nil, refuse(ErrInvalidArgument, "A person is named by the email they sign in with.")
	case in.MaxAmount != nil && !(*in.MaxAmount > 0):
		return nil, refuse(ErrInvalidArgument, "The limit must be above 0. Leave it empty for any amount.")
	case in.Level == LimitProcurement:
		in.Department = ""
	}
	if in.HolderName == "" {
		in.HolderName = in.Holder
	}
	if err := in.mayChange(by); err != nil {
		return nil, err
	}
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		var was *float64
		err := tx.QueryRow(ctx, `
			SELECT max_amount::float8 FROM approval_limits
			WHERE level = $1 AND lower(department) = lower($2) AND holder_kind = $3 AND lower(holder) = lower($4) FOR UPDATE`,
			in.Level, in.Department, in.HolderKind, in.Holder).Scan(&was)
		had := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var at time.Time
		if err := tx.QueryRow(ctx, `
			INSERT INTO approval_limits (level, department, holder_kind, holder, holder_name, max_amount, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (level, lower(department), holder_kind, lower(holder)) DO UPDATE
			SET holder_name = EXCLUDED.holder_name, max_amount = EXCLUDED.max_amount, updated_by = EXCLUDED.updated_by, updated_at = NOW()
			RETURNING id::text, updated_at`,
			in.Level, in.Department, in.HolderKind, in.Holder, in.HolderName, in.MaxAmount, by.Email).Scan(&in.ID, &at); err != nil {
			return err
		}
		in.UpdatedBy, in.UpdatedAt = by.Email, at.UTC().Format(time.RFC3339)
		detail := in.describe() + ": " + limitText(in.MaxAmount)
		if had {
			detail += " (was " + limitText(was) + ")"
		}
		return p.auditTx(ctx, tx, by.Email, "approval_limit.set", in.ID, detail)
	})
	return &in, err
}

// DeleteApprovalLimit takes a line off the list.
func (p *Procurement) DeleteApprovalLimit(ctx context.Context, id string, by Signer) error {
	return p.inTx(ctx, func(tx pgx.Tx) error {
		var l ApprovalLimit
		err := tx.QueryRow(ctx, `
			SELECT id::text, level, department, holder_kind, holder, holder_name, max_amount::float8
			FROM approval_limits WHERE id::text = $1 FOR UPDATE`, strings.TrimSpace(id)).
			Scan(&l.ID, &l.Level, &l.Department, &l.HolderKind, &l.Holder, &l.HolderName, &l.MaxAmount)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := l.mayChange(by); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM approval_limits WHERE id::text = $1`, l.ID); err != nil {
			return err
		}
		if err := p.releaseUnowned(ctx, tx, by); err != nil {
			return err
		}
		return p.auditTx(ctx, tx, by.Email, "approval_limit.remove", l.ID, l.describe()+": was "+limitText(l.MaxAmount))
	})
}

// releaseUnowned sends on to Procurement the requests whose department no
// longer has anyone to approve them, so none is left waiting for nobody.
func (p *Procurement) releaseUnowned(ctx context.Context, tx pgx.Tx, by Signer) error {
	limits, err := p.approvalLimits(ctx, tx, LimitDepartment)
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT id::text, dept FROM requisitions WHERE status = $1 FOR UPDATE`, StatusAwaitingDepartment)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id, dept string
		if err := rows.Scan(&id, &dept); err != nil {
			rows.Close()
			return err
		}
		if len(forDepartment(limits, dept)) == 0 {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `UPDATE requisitions SET status = 'Pending Approval' WHERE id::text = $1`, id); err != nil {
			return err
		}
		if err := p.auditTx(ctx, tx, by.Email, "department.skip", id, "its department no longer has anyone to approve, sent to Procurement"); err != nil {
			return err
		}
	}
	return nil
}

// DepartmentApprovers are the sign-in emails named for a department, to tell
// them a request waits. People who approve through a role are not listed: this
// service does not know who holds a role.
func (p *Procurement) DepartmentApprovers(ctx context.Context, dept string) ([]string, error) {
	limits, err := p.approvalLimits(ctx, p.pool, LimitDepartment)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range forDepartment(limits, dept) {
		if l.HolderKind == "person" {
			out = append(out, l.Holder)
		}
	}
	return out, nil
}

func (l ApprovalLimit) describe() string {
	where := "Procurement"
	if l.Level == LimitDepartment {
		where = "every department"
		if l.Department != "" {
			where = "department " + l.Department
		}
	}
	return l.HolderName + " (" + l.HolderKind + ") in " + where
}

func limitText(v *float64) string {
	if v == nil {
		return "any amount"
	}
	return "up to " + BaseCurrency() + " " + wholeAmount(*v)
}

// procurementSigner is whose limit a signature is held to: the person signed
// for when one is named on the list, else the signer.
func procurementSigner(ctx context.Context, limits []ApprovalLimit) (Signer, bool) {
	s, ok := signerFrom(ctx)
	if !ok {
		return s, false
	}
	if y := ActingForFrom(ctx); y != "" {
		if _, named := limitOf(limits, Signer{Email: y}); named {
			return Signer{Email: y}, true
		}
	}
	return s, true
}

// assertWithinLimit refuses the last approval of an amount above the signer's
// limit. Nobody on the list, or no limit for this person: the bands decide.
func (p *Procurement) assertWithinLimit(ctx context.Context, tx pgx.Tx, amount float64, currency string) error {
	limits, err := p.approvalLimits(ctx, tx, LimitProcurement)
	if err != nil || len(limits) == 0 {
		return err
	}
	s, ok := procurementSigner(ctx, limits)
	if !ok {
		return nil
	}
	limit, ok := limitOf(limits, s)
	if !ok || limit == nil {
		return nil
	}
	base, err := p.baseOf(ctx, tx, money(amount), currency)
	if err != nil {
		return err
	}
	if v := moneyFloat(base); !covers(limit, v) {
		return refuse(ErrForbidden, overLimit(*limit, v))
	}
	return nil
}

// maySignTier reports whether the caller may sign next. Once limits are set, a
// holder of a later band may also give the last approval, so an amount above
// the limit of everyone in the last band can still be approved.
func (p *Procurement) maySignTier(ctx context.Context, tx pgx.Tx, tiers, required []ApprovalTier, next *ApprovalTier, hasPerm func(string) bool) (bool, error) {
	if hasPerm(next.RequiredPerm) {
		return true, nil
	}
	if next.Tier != required[len(required)-1].Tier {
		return false, nil
	}
	limits, err := p.approvalLimits(ctx, tx, LimitProcurement)
	if err != nil || len(limits) == 0 {
		return false, err
	}
	for _, t := range tiers {
		if t.Tier > next.Tier && hasPerm(t.RequiredPerm) {
			return true, nil
		}
	}
	return false, nil
}

// DepartmentLimitVerdict answers another service about an approval it takes
// itself (Fleet's orders and fuel): "" when the person may approve it.
func (p *Procurement) DepartmentLimitVerdict(ctx context.Context, dept string, s Signer, amount float64) (string, error) {
	limits, err := p.approvalLimits(ctx, p.pool, LimitDepartment)
	if err != nil {
		return "", err
	}
	return departmentVerdict(forDepartment(limits, dept), s, amount), nil
}

// needsDepartment reports whether a request by s waits for its department.
// Someone who may approve it asks with their department's approval already.
func (p *Procurement) needsDepartment(ctx context.Context, tx pgx.Tx, dept string, s Signer, amount float64) (bool, error) {
	limits, err := p.approvalLimits(ctx, tx, LimitDepartment)
	if err != nil {
		return false, err
	}
	limits = forDepartment(limits, dept)
	return len(limits) > 0 && departmentVerdict(limits, s, amount) != "", nil
}

// requestBase is a request's total in base currency. One with no rate yet is
// judged on the figure typed, so a missing rate never blocks asking.
func (p *Procurement) requestBase(ctx context.Context, tx pgx.Tx, total float64, currency string) (float64, error) {
	base, err := p.baseOf(ctx, tx, money(total), currency)
	if errors.Is(err, ErrNoFXRate) {
		return total, nil
	}
	return moneyFloat(base), err
}

// DepartmentRequest is a request waiting for its department.
type DepartmentRequest struct {
	models.Requisition
	// CannotApprove says why the caller may not approve this one.
	CannotApprove string `json:"cannotApprove,omitempty"`
}

// ListDepartmentRequests is what waits for a department the signer approves
// for, oldest first.
func (p *Procurement) ListDepartmentRequests(ctx context.Context, s Signer) ([]DepartmentRequest, error) {
	out := []DepartmentRequest{}
	err := p.inTx(ctx, func(tx pgx.Tx) error {
		limits, err := p.approvalLimits(ctx, tx, LimitDepartment)
		if err != nil || len(limits) == 0 {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT id::text, COALESCE(doc_no, ''), title, dept, requester, priority, status, created_at, needed_by, total, currency,
			       COALESCE(justification, ''), origin_system
			FROM requisitions WHERE status = $1 ORDER BY created_at, doc_no LIMIT 500`, StatusAwaitingDepartment)
		if err != nil {
			return err
		}
		var found []DepartmentRequest
		for rows.Next() {
			var r DepartmentRequest
			var created, needed *time.Time
			if err := rows.Scan(&r.ID, &r.DocNo, &r.Title, &r.Dept, &r.Requester, &r.Priority, &r.Status, &created, &needed, &r.Total, &r.Currency,
				&r.Notes, &r.OriginSystem); err != nil {
				rows.Close()
				return err
			}
			if created != nil {
				r.CreatedAt = created.UTC().Format("2006-01-02")
			}
			if needed != nil {
				r.NeededBy = needed.UTC().Format("2006-01-02")
			}
			found = append(found, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range found {
			own := forDepartment(limits, r.Dept)
			if _, ok := limitOf(own, s); !ok {
				continue
			}
			base, err := p.requestBase(ctx, tx, r.Total, r.Currency)
			if err != nil {
				return err
			}
			r.CannotApprove = departmentVerdict(own, s, base)
			if sameActor(s.Email, r.Requester) {
				r.CannotApprove = "This is your own request. Someone else must approve it."
			}
			out = append(out, r)
		}
		lines := make([]*models.Requisition, len(out))
		for i := range out {
			lines[i] = &out[i].Requisition
		}
		return attachRequisitionLines(ctx, tx, lines)
	})
	return out, err
}

// DecideDepartmentRequest is the department's answer. Approved, the request
// goes to Procurement; declined, it ends here and the reason is kept.
func (p *Procurement) DecideDepartmentRequest(ctx context.Context, id string, approve bool, note string, s Signer) (*models.Requisition, error) {
	note = strings.TrimSpace(note)
	if !approve && note == "" {
		return nil, refuse(ErrInvalidArgument, "Say why it is declined.")
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	req, committed, preReleased, pmReqID, pmOwner, err := p.lockRequisitionForApproval(ctx, tx, strings.TrimSpace(id))
	if err != nil {
		return nil, err
	}
	if req.Status != StatusAwaitingDepartment {
		return nil, refuse(ErrConflict, "This request is no longer waiting for its department.")
	}
	limits, err := p.approvalLimits(ctx, tx, LimitDepartment)
	if err != nil {
		return nil, err
	}
	own := forDepartment(limits, req.Dept)
	if _, ok := limitOf(own, s); !ok {
		return nil, refuse(ErrForbidden, "You are not one of the people who approve for this department.")
	}
	if approve {
		if sameActor(s.Email, req.Requester) {
			return nil, refuse(ErrForbidden, "This is your own request. Someone else must approve it.")
		}
		base, err := p.requestBase(ctx, tx, req.Total, req.Currency)
		if err != nil {
			return nil, err
		}
		if why := departmentVerdict(own, s, base); why != "" {
			return nil, refuse(ErrForbidden, why)
		}
	}
	action, detail := "department.approve", "approved for "+req.Dept+", sent to Procurement"
	req.Status = "Pending Approval"
	if !approve {
		action, detail = "department.decline", "declined by "+req.Dept
		req.Status = "rejected"
		if err := p.applyBudgetCommitment(ctx, tx, req.ID, "rejected", committed, preReleased, req.BudgetID, money(req.Total)); err != nil {
			return nil, err
		}
		if err := p.enqueueRequisitionOutcome(ctx, tx, "rejected", req.ID, pmReqID, pmOwner, s.Email, req.BudgetID, note); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE requisitions SET status = $2 WHERE id = $1`, req.ID, req.Status); err != nil {
		return nil, err
	}
	if note != "" {
		detail += ": " + note
	}
	if err := p.auditTx(ctx, tx, s.Email, action, req.ID, detail); err != nil {
		return nil, err
	}
	return &req, tx.Commit(ctx)
}

// notWithDepartment refuses Procurement's own steps on a request its department
// has still to approve.
func notWithDepartment(status string) error {
	if status == StatusAwaitingDepartment {
		return refuse(ErrConflict, "This request is waiting for its own department to approve it.")
	}
	return nil
}

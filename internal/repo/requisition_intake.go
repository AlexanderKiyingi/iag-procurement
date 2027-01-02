package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"iag-procurement/backend/internal/models"
)

// ErrProcurementRequestExists is returned when a (origin_system, origin_ref)
// request has already been imported.
var ErrProcurementRequestExists = errors.New("procurement request already imported")

// ImportProcurementRequest converts a generic inbound `procurement.requested`
// event (from stores/warehouse, fleet, or any other service) into a
// "Pending Approval" requisition, idempotent on (originSystem, originRef). It
// reuses the normal requisition lifecycle, so the imported request flows through
// approval → PO → receipt like any other. budgetID should be a resolved budget
// (e.g. via ResolveBudgetForDept); empty is stored as NULL and assigned later.
func (p *Procurement) ImportProcurementRequest(
	ctx context.Context,
	originSystem, originRef, title, dept, requester, priority string,
	total float64,
	currency, budgetID, justification, sourceEventID string,
) (*models.Requisition, error) {
	return p.CreateInboundRequest(ctx, InboundRequest{
		OriginSystem:  originSystem,
		OriginRef:     originRef,
		Title:         title,
		Dept:          dept,
		Requester:     requester,
		Priority:      priority,
		Total:         total,
		Currency:      currency,
		BudgetID:      budgetID,
		Justification: justification,
		SourceEventID: sourceEventID,
	})
}

// InboundRequest is a request to buy something that reached procurement from
// outside its own screens: another service's event, the warehouse low-stock
// check, or a member of staff using another department's app.
type InboundRequest struct {
	OriginSystem  string
	OriginRef     string
	Title         string
	Dept          string
	Requester     string
	Priority      string
	Total         float64
	Currency      string
	BudgetID      string // "" = none found yet; procurement assigns it before approval
	Justification string
	SourceEventID string
	NeededBy      *time.Time
	Lines         []RequisitionLineInput
	// AskedBy is the member of staff asking. Their department approves first
	// when it has approvers; nil for a request another service sent, which has
	// been approved there.
	AskedBy *Signer
}

// CreateInboundRequest stores an inbound request as a "Pending Approval"
// requisition, idempotent on (OriginSystem, OriginRef): a repeat returns
// ErrProcurementRequestExists. Priced lines set the total. An empty BudgetID is
// stored as no budget, and approval refuses the requisition until procurement
// sets one, so a request is never lost for want of a budget.
func (p *Procurement) CreateInboundRequest(ctx context.Context, in InboundRequest) (*models.Requisition, error) {
	originSystem := strings.TrimSpace(in.OriginSystem)
	originRef := strings.TrimSpace(in.OriginRef)
	title := strings.TrimSpace(in.Title)
	if originSystem == "" || originRef == "" {
		return nil, fmt.Errorf("%w: originSystem and originRef are required", ErrInvalidArgument)
	}
	if title == "" {
		return nil, fmt.Errorf("%w: title is required", ErrInvalidArgument)
	}
	if err := validateRequisitionLines(in.Lines); err != nil {
		return nil, err
	}
	total := in.Total
	if sum, ok := requisitionLinesTotal(in.Lines); ok {
		total = sum
	}
	if total < 0 {
		return nil, fmt.Errorf("%w: the estimated total cannot be negative", ErrInvalidArgument)
	}

	var exists bool
	if err := p.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM requisitions WHERE origin_system = $1 AND origin_ref = $2)`,
		originSystem, originRef,
	).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrProcurementRequestExists
	}

	currency := currencyOrBase(in.Currency) // blank = platform base (was USD)
	priority := strings.TrimSpace(in.Priority)
	if priority == "" {
		priority = "Medium"
	}
	status := "Pending Approval"
	dept := strings.TrimSpace(in.Dept)
	requester := strings.TrimSpace(in.Requester)
	budgetID := strings.TrimSpace(in.BudgetID)
	justification := strings.TrimSpace(in.Justification)

	now := docNow().UTC()
	createdDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	waits := false
	if in.AskedBy != nil {
		base, err := p.requestBase(ctx, tx, total, currency)
		if err != nil {
			return nil, err
		}
		if waits, err = p.needsDepartment(ctx, tx, dept, *in.AskedBy, base); err != nil {
			return nil, err
		}
		if waits {
			status = StatusAwaitingDepartment
		}
	}

	var id string
	docNo, err := insertWithDocNo(ctx, tx, docKindRequisition, now, requisitionsDocNoKey, func(q pgx.Tx, docNo string) error {
		return q.QueryRow(ctx, `
			INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, needed_by, total, currency, budget_id, justification, origin_system, origin_ref)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,'')::uuid,$12,$13,$14) RETURNING id`,
			docNo, title, dept, requester, priority, status, createdDay, in.NeededBy,
			total, currency, budgetID, justification, originSystem, originRef,
		).Scan(&id)
	})
	if err != nil {
		// Concurrent duplicate: the unique (origin_system, origin_ref) index fired.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrProcurementRequestExists
		}
		return nil, err
	}
	if len(in.Lines) > 0 {
		if err := replaceRequisitionLines(ctx, tx, id, in.Lines); err != nil {
			return nil, err
		}
	}

	detail := fmt.Sprintf("origin=%s ref=%s event=%s total=%.2f %s", originSystem, originRef, strings.TrimSpace(in.SourceEventID), total, currency)
	if waits {
		detail += " waiting for its department"
	}
	if budgetID == "" {
		detail += " budget=none (needs a budget before approval)"
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ($1,$2,$3,$4)`,
		originSystem, "procurement.request.import", id, detail,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	row := &models.Requisition{
		ID:           id,
		DocNo:        docNo,
		Title:        title,
		Dept:         dept,
		Requester:    requester,
		Priority:     priority,
		Status:       status,
		CreatedAt:    createdDay.Format("2006-01-02"),
		Total:        total,
		Currency:     currency,
		BudgetID:     budgetID,
		OriginSystem: originSystem,
		OriginRef:    originRef,
	}
	if in.NeededBy != nil {
		row.NeededBy = in.NeededBy.UTC().Format("2006-01-02")
	}
	if err := attachRequisitionLines(ctx, p.pool, []*models.Requisition{row}); err != nil {
		return nil, err
	}
	return row, nil
}

// GetRequisitionByOrigin looks up the requisition imported for a given source
// system + reference (e.g. originSystem="fleet", originRef="FREQ-…"). It lets
// the originating service reconcile its own record against procurement's
// approval state without holding the procurement requisition id. Returns
// ErrNotFound when no import exists yet.
func (p *Procurement) GetRequisitionByOrigin(ctx context.Context, originSystem, originRef string) (*models.Requisition, error) {
	originSystem = strings.TrimSpace(originSystem)
	originRef = strings.TrimSpace(originRef)
	if originSystem == "" || originRef == "" {
		return nil, fmt.Errorf("%w: originSystem and originRef are required", ErrInvalidArgument)
	}
	var (
		r               models.Requisition
		created, needed *time.Time
	)
	err := p.pool.QueryRow(ctx, `
		SELECT id, COALESCE(doc_no, ''), upstream_approval, title, dept, requester, priority, status, created_at, needed_by, total, currency, COALESCE(budget_id::text, ''), notes,
		       origin_system, origin_ref
		FROM requisitions WHERE origin_system = $1 AND origin_ref = $2`,
		originSystem, originRef,
	).Scan(&r.ID, &r.DocNo, &r.UpstreamApproval, &r.Title, &r.Dept, &r.Requester, &r.Priority, &r.Status,
		&created, &needed, &r.Total, &r.Currency, &r.BudgetID, &r.Notes, &r.OriginSystem, &r.OriginRef)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if created != nil {
		r.CreatedAt = created.UTC().Format("2006-01-02")
	}
	if needed != nil {
		r.NeededBy = needed.UTC().Format("2006-01-02")
	}
	if err := attachRequisitionAssignments(ctx, p.pool, []*models.Requisition{&r}); err != nil {
		return nil, err
	}
	return &r, nil
}

// ListRequisitionsByRequester returns the requisitions a person asked for
// (requester matched case-insensitively), newest first, with their lines.
func (p *Procurement) ListRequisitionsByRequester(ctx context.Context, requester string, limit int) ([]models.Requisition, error) {
	requester = strings.TrimSpace(requester)
	if requester == "" {
		return []models.Requisition{}, nil
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := p.pool.Query(ctx, `
		SELECT id, COALESCE(doc_no, ''), upstream_approval, title, dept, requester, priority, status, created_at, needed_by, total, currency, COALESCE(budget_id::text, ''),
		       COALESCE(pm_requisition_id, ''), notes, origin_system, origin_ref
		FROM requisitions WHERE lower(requester) = lower($1)
		ORDER BY created_at DESC, doc_no DESC LIMIT $2`, requester, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []models.Requisition{}
	for rows.Next() {
		var r models.Requisition
		var created, needed *time.Time
		if err := rows.Scan(&r.ID, &r.DocNo, &r.UpstreamApproval, &r.Title, &r.Dept, &r.Requester, &r.Priority, &r.Status,
			&created, &needed, &r.Total, &r.Currency, &r.BudgetID, &r.PMRequisitionID, &r.Notes,
			&r.OriginSystem, &r.OriginRef); err != nil {
			return nil, err
		}
		r.CreatedAt = dayStr(created)
		r.NeededBy = dayStr(needed)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	ptrs := requisitionPtrs(out)
	if err := attachRequisitionLines(ctx, p.pool, ptrs); err != nil {
		return nil, err
	}
	return out, nil
}

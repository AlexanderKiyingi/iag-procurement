package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

var ErrPMRequisitionExists = errors.New("pm requisition already imported")

// ImportPMRequisition creates a procurement requisition from a PM workspace event (idempotent on pmID).
// pmOwnerUserID is stored so approval/rejection events can route back to the originating PM workspace.
func (p *Procurement) ImportPMRequisition(
	ctx context.Context,
	pmID, pmOwnerUserID, title, dept, requester, priority, status string,
	total float64,
	currency, budgetID, payee, justification, sourceEventID string,
) (*models.Requisition, error) {
	pmID = strings.TrimSpace(pmID)
	if pmID == "" {
		return nil, fmt.Errorf("pm requisition id required")
	}
	var exists bool
	if err := p.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM requisitions WHERE pm_requisition_id = $1)`,
		pmID,
	).Scan(&exists); err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrPMRequisitionExists
	}

	currency = currencyOrBase(currency) // blank = platform base (was USD)
	if priority == "" {
		priority = "Medium"
	}
	if status == "" {
		status = "Pending Approval"
	}
	if strings.TrimSpace(budgetID) == "" {
		return nil, ErrNoBudget
	}

	docNo := newDocNo("PR-2026")
	now := time.Now().UTC()
	createdDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)

	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)

	pmOwner := strings.TrimSpace(pmOwnerUserID)
	var pmOwnerArg any
	if pmOwner == "" {
		pmOwnerArg = nil
	} else {
		pmOwnerArg = pmOwner
	}
	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, needed_by, total, currency, budget_id, pm_requisition_id, pm_workspace_owner, payee, justification)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULL,$8,$9,$10,$11,$12,$13,$14) RETURNING id`,
		docNo, title, dept, requester, priority, status, createdDay, total, currency, budgetID, pmID, pmOwnerArg,
		strings.TrimSpace(payee), strings.TrimSpace(justification),
	).Scan(&id); err != nil {
		return nil, err
	}

	detail := fmt.Sprintf("pmId=%s event=%s total=%.2f %s budget=%s", pmID, sourceEventID, total, currency, budgetID)
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ($1,$2,$3,$4)`,
		"pm-integration", "pm.import", id, detail,
	); err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	return &models.Requisition{
		ID:        id,
		Title:     title,
		Dept:      dept,
		Requester: requester,
		Priority:  priority,
		Status:    status,
		CreatedAt: createdDay.Format("2006-01-02"),
		Total:     total,
		Currency:  currency,
		BudgetID:  budgetID,
	}, nil
}

// PMLink represents the PM workspace fields stored on a procurement requisition.
// Both fields may be empty if the requisition was not imported from PM.
type PMLink struct {
	PMRequisitionID  string
	PMWorkspaceOwner string
}

// GetPMLink returns the PM workspace identifiers for a procurement requisition.
// Returns empty fields (and nil error) if the requisition is not PM-sourced.
// Returns ErrNotFound if the requisition does not exist.
func (p *Procurement) GetPMLink(ctx context.Context, requisitionID string) (PMLink, error) {
	requisitionID = strings.TrimSpace(requisitionID)
	if requisitionID == "" {
		return PMLink{}, fmt.Errorf("requisition id required")
	}
	var pmID, pmOwner *string
	err := p.pool.QueryRow(ctx, `
		SELECT pm_requisition_id, pm_workspace_owner
		FROM requisitions
		WHERE id = $1`,
		requisitionID,
	).Scan(&pmID, &pmOwner)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return PMLink{}, ErrNotFound
		}
		return PMLink{}, err
	}
	link := PMLink{}
	if pmID != nil {
		link.PMRequisitionID = *pmID
	}
	if pmOwner != nil {
		link.PMWorkspaceOwner = *pmOwner
	}
	return link, nil
}

// ErrNoBudget means no budget could be found for an imported request's
// department and no default is configured. The request cannot be stored —
// requisitions.budget_id references budgets(id), and approval reads it — so
// the consumer drops the event with this reason instead of retrying it.
var ErrNoBudget = errors.New("no open budget matches the department and PROCUREMENT_DEFAULT_BUDGET_ID names no open budget")

// ResolveBudgetForDept picks the envelope an imported request is charged to
// when the caller knows only the department. See ResolveBudgetForDeptAccount.
func (p *Procurement) ResolveBudgetForDept(ctx context.Context, dept string) (string, error) {
	return p.ResolveBudgetForDeptAccount(ctx, dept, "")
}

// DefaultBudgetAccount is the finance account preferred when a request does not
// name one (PROCUREMENT_DEFAULT_BUDGET_ACCOUNT, e.g. 5000). Empty = no preference.
func DefaultBudgetAccount() string {
	return strings.TrimSpace(os.Getenv("PROCUREMENT_DEFAULT_BUDGET_ACCOUNT"))
}

// ResolveBudgetForDeptAccount picks the open envelope a request is charged to:
//
//  1. finance-mirrored (FIN:…) envelope for this month on the named account
//     (or PROCUREMENT_DEFAULT_BUDGET_ACCOUNT when none is named);
//  2. the most recent earlier FIN envelope on that account;
//  3. this month's FIN envelope on any account, then earlier ones;
//  4. legacy (non-FIN) envelopes for the dept;
//
// ties broken by the most remaining headroom, then id, so the pick is stable.
// Closed envelopes and future-month FIN envelopes are never picked. Falls back
// to PROCUREMENT_DEFAULT_BUDGET_ID when it names an open envelope, else ErrNoBudget.
//
// It used to order by period DESC then the random UUID id, which ignored the
// account (one dept's plan lines were interchangeable), preferred next month's
// plan over last month's, and could pick a closed envelope.
func (p *Procurement) ResolveBudgetForDeptAccount(ctx context.Context, dept, account string) (string, error) {
	period := time.Now().UTC().Format("2006-01")
	account = strings.TrimSpace(account)
	if account == "" {
		account = DefaultBudgetAccount()
	}
	for _, candidate := range deptMatchCandidates(dept) {
		var id string
		err := p.pool.QueryRow(ctx, `
			SELECT id::text FROM budgets
			WHERE dept ILIKE $1
				AND period_closed_at IS NULL
				AND (code NOT LIKE 'FIN:%' OR period <= $2)
			ORDER BY
				CASE WHEN code LIKE 'FIN:%' AND $3 <> '' AND account_code = $3 AND period = $2 THEN 0
				     WHEN code LIKE 'FIN:%' AND $3 <> '' AND account_code = $3 THEN 1
				     WHEN code LIKE 'FIN:%' AND period = $2 THEN 2
				     WHEN code LIKE 'FIN:%' THEN 3
				     ELSE 4 END,
				period DESC,
				remaining DESC,
				id
			LIMIT 1`,
			candidate, period, account,
		).Scan(&id)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	if def := strings.TrimSpace(os.Getenv("PROCUREMENT_DEFAULT_BUDGET_ID")); def != "" {
		var found string
		err := p.pool.QueryRow(ctx, `
			SELECT id::text FROM budgets WHERE id::text = $1 AND period_closed_at IS NULL`, def).Scan(&found)
		if err == nil {
			return found, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
	}
	return "", ErrNoBudget
}

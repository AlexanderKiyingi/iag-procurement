package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/models"
)

var ErrPMRequisitionExists = errors.New("pm requisition already imported")

// PM import kinds, stored in requisitions.pm_kind so the outcome event can be
// routed to the PM handler that owns the id space.
const (
	PMKindCash       = "cash"       // pm.requisition.submitted (numeric PM id)
	PMKindPurchase   = "purchase"   // pm.purchase_requisition.submitted ("PR-…")
	PMKindGovernance = "governance" // contracts.requisition.approved (no PM workspace)
)

// pmImportKind returns the stored kind, inferring it for rows imported before
// the column existed: a numeric PM id is a cash request, no workspace owner is a
// governance import, anything else is a material (purchase) request.
func pmImportKind(stored, pmReqID, pmOwner string) string {
	if k := strings.TrimSpace(stored); k != "" {
		return k
	}
	pmReqID = strings.TrimSpace(pmReqID)
	if pmReqID == "" {
		return ""
	}
	if strings.TrimSpace(pmOwner) == "" {
		return PMKindGovernance
	}
	if _, err := strconv.Atoi(pmReqID); err == nil {
		return PMKindCash
	}
	return PMKindPurchase
}

// PMImport is one upstream request to import as a requisition.
type PMImport struct {
	PMID          string // idempotency key (PM id or governance number)
	OwnerUserID   string // PM workspace owner; empty for governance
	Kind          string // PMKindCash | PMKindPurchase | PMKindGovernance
	Title         string
	Dept          string
	Requester     string
	Priority      string
	Status        string
	Total         float64
	Currency      string
	BudgetID      string
	Payee         string
	Justification string
	SourceEventID string
	// PMProjectID is the Project Management project, when the upstream request
	// names one (governance requisitions).
	PMProjectID string
	// Upstream is the approval the request already carried upstream, if any.
	// Recorded as context; the requisition still lands Pending Approval.
	Upstream *models.UpstreamApproval
}

// ImportPMRequisition creates a procurement requisition from a PM workspace or
// governance event (idempotent on PMID). The owner is stored so approval and
// rejection events can route back to the originating PM workspace, and the kind
// so they use the event PM expects for that id space.
func (p *Procurement) ImportPMRequisition(ctx context.Context, in PMImport) (*models.Requisition, error) {
	pmID := strings.TrimSpace(in.PMID)
	pmOwnerUserID := in.OwnerUserID
	title, dept, requester, priority, status := in.Title, in.Dept, in.Requester, in.Priority, in.Status
	total, currency, budgetID := in.Total, in.Currency, in.BudgetID
	payee, justification, sourceEventID := in.Payee, in.Justification, in.SourceEventID
	kind := pmImportKind(in.Kind, pmID, pmOwnerUserID)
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
	// D3: an upstream "approved" is not procurement's approval. Imports land
	// Pending Approval (a draft stays a draft) and the upstream approval is
	// kept as context on upstream_approval.
	if !strings.EqualFold(strings.TrimSpace(status), "draft") {
		status = "Pending Approval"
	}
	// Governance imports may arrive with no budget: they are stored and
	// approval refuses them (no envelope), so contract-management still hears an
	// outcome. PM imports keep refusing, as before.
	if strings.TrimSpace(budgetID) == "" && kind != PMKindGovernance {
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
		INSERT INTO requisitions (doc_no, title, dept, requester, priority, status, created_at, needed_by, total, currency, budget_id, pm_requisition_id, pm_workspace_owner, payee, justification, pm_kind, upstream_approval, pm_project_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7,NULL,$8,$9,NULLIF($10,'')::uuid,$11,$12,$13,$14,$15,$16,$17) RETURNING id`,
		docNo, title, dept, requester, priority, status, createdDay, total, currency, strings.TrimSpace(budgetID), pmID, pmOwnerArg,
		strings.TrimSpace(payee), strings.TrimSpace(justification), kind, in.Upstream, strings.TrimSpace(in.PMProjectID),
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
		ID:               id,
		DocNo:            docNo,
		Title:            title,
		Dept:             dept,
		Requester:        requester,
		Priority:         priority,
		Status:           status,
		CreatedAt:        createdDay.Format("2006-01-02"),
		Total:            total,
		Currency:         currency,
		BudgetID:         budgetID,
		UpstreamApproval: in.Upstream,
		PMRequisitionID:  pmID,
		PMProjectID:      strings.TrimSpace(in.PMProjectID),
	}, nil
}

// GovernanceConversion is contract-management converting a governance
// requisition into a contract (contracts.requisition.converted).
type GovernanceConversion struct {
	RequisitionRef string // the governance requisition number (or id): pm_requisition_id here
	ContractID     string
	ContractNumber string
	PMProjectID    string
	At             time.Time
}

// RecordGovernanceConversion marks the imported request converted into its
// contract. It returns the request id, or ErrNotFound when no governance
// request has that reference. A repeat changes nothing; a project already
// known is kept.
func (p *Procurement) RecordGovernanceConversion(ctx context.Context, in GovernanceConversion) (string, error) {
	ref := strings.TrimSpace(in.RequisitionRef)
	if ref == "" {
		return "", fmt.Errorf("%w: requisition reference required", ErrInvalidArgument)
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	var id string
	var already bool
	err = tx.QueryRow(ctx, `
		SELECT id::text, cm_converted_at IS NOT NULL FROM requisitions
		WHERE pm_requisition_id = $1 AND pm_kind = $2
		FOR UPDATE`, ref, PMKindGovernance).Scan(&id, &already)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if already {
		return id, nil
	}
	if _, err := tx.Exec(ctx, `
		UPDATE requisitions SET
		    cm_contract_id = NULLIF($2, ''), cm_contract_number = NULLIF($3, ''), cm_converted_at = $4,
		    pm_project_id = CASE WHEN pm_project_id = '' THEN $5 ELSE pm_project_id END
		WHERE id::text = $1`,
		id, strings.TrimSpace(in.ContractID), strings.TrimSpace(in.ContractNumber), in.At, strings.TrimSpace(in.PMProjectID)); err != nil {
		return "", err
	}
	detail := fmt.Sprintf("converted into contract %s (%s) in contract management", strings.TrimSpace(in.ContractNumber), strings.TrimSpace(in.ContractID))
	if _, err := tx.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		VALUES ($1,$2,$3,$4)`, "contract-management", "requisition.converted_to_contract", id, detail); err != nil {
		return "", err
	}
	return id, tx.Commit(ctx)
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

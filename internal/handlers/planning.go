package handlers

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"iag-procurement/backend/internal/middleware"
	"iag-procurement/backend/internal/rbac"
	"iag-procurement/backend/internal/repo"
)

// Budget planning (migration 045): the three planning tabs of a budget
// allocation. The plan is advisory; nothing here moves budget money.
//
// Who sees and edits which allocation:
//   - procurement staff (a procurement-* group, change_budget, or superuser)
//     see and edit every department's plans;
//   - Finance (a finance-* group, or finance.approve_budgets) sees every
//     department's plans and edits none;
//   - a department head sees and edits only their own department's plans.
//
// The route gates (view_plans or view_seed to read; change_plans or
// change_budget to write) come first; the scope below narrows them.

// deptHeadGroups maps the department-head groups to the department code their
// holders plan for. It mirrors finance's budget scope (handlers/budget_scope.go
// in the finance service) so one person sees the same departments in both.
var deptHeadGroups = map[string]string{
	"hr-manager":             "HR",
	"production-manager":     "PROD",
	"maintenance-supervisor": "MAINT",
	"qc-lab-manager":         "QC",
}

// planScope is what the caller may do with which department's plans.
type planScope struct {
	editAll bool
	readAll bool
	own     map[string]bool // canonical department codes
}

func planScopeOf(c *gin.Context) planScope {
	s := planScope{own: map[string]bool{}}
	if v, ok := c.Get(middleware.CtxSuper); ok {
		if super, _ := v.(bool); super {
			s.editAll = true
		}
	}
	if middleware.HasPerm(c, rbac.ChangeBudget) {
		s.editAll = true
	}
	if middleware.HasPerm(c, "finance.approve_budgets") {
		s.readAll = true
	}
	if claims, ok := middleware.PlatformClaims(c); ok && claims != nil {
		if claims.IsSuperuser {
			s.editAll = true
		}
		for _, g := range claims.Groups {
			g = strings.ToLower(strings.TrimSpace(g))
			switch {
			case strings.HasPrefix(g, "procurement-"):
				s.editAll = true
			case strings.HasPrefix(g, "finance-"):
				s.readAll = true
			}
			if dept, ok := deptHeadGroups[g]; ok {
				s.own[dept] = true
			}
		}
	}
	return s
}

func (s planScope) canRead(dept string) bool {
	return s.editAll || s.readAll || s.own[repo.CanonicalDeptCode(dept)]
}

func (s planScope) canEdit(dept string) bool {
	return s.editAll || s.own[repo.CanonicalDeptCode(dept)]
}

// planBudget loads the allocation and checks the caller's scope on it. A
// department the caller cannot read answers 404, so allocation ids of other
// departments are not confirmed.
func (a *API) planBudget(c *gin.Context, edit bool) (repo.PlanBudget, bool) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "budget planning requires the database-backed store"})
		return repo.PlanBudget{}, false
	}
	b, err := a.procurement.PlanBudgetByID(c.Request.Context(), strings.TrimSpace(c.Param("id")))
	if mapProcurementErr(c, err) {
		return b, false
	}
	s := planScopeOf(c)
	if !s.canRead(b.Dept) {
		c.JSON(http.StatusNotFound, gin.H{"error": "not found"})
		return b, false
	}
	if edit && !s.canEdit(b.Dept) {
		c.JSON(http.StatusForbidden, gin.H{"error": "you can edit plans for your own department only"})
		return b, false
	}
	return b, true
}

// listPlanBudgets serves GET /plans/budgets: the allocations the caller may
// plan or read, with a canEdit flag per row.
func (a *API) listPlanBudgets(c *gin.Context) {
	if a.procurement == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "budget planning requires the database-backed store"})
		return
	}
	s := planScopeOf(c)
	rows, err := a.procurement.ListPlanBudgets(c.Request.Context(), s.canRead)
	if mapProcurementErr(c, err) {
		return
	}
	type row struct {
		repo.PlanBudget
		CanEdit bool `json:"canEdit"`
	}
	out := make([]row, 0, len(rows))
	for _, b := range rows {
		out = append(out, row{PlanBudget: b, CanEdit: s.canEdit(b.Dept)})
	}
	c.JSON(http.StatusOK, out)
}

// getBudgetPlan serves GET /budgets/:id/plan.
func (a *API) getBudgetPlan(c *gin.Context) {
	b, ok := a.planBudget(c, false)
	if !ok {
		return
	}
	plan, err := a.procurement.GetBudgetPlan(c.Request.Context(), b.ID)
	if mapProcurementErr(c, err) {
		return
	}
	c.JSON(http.StatusOK, gin.H{"plan": plan, "canEdit": planScopeOf(c).canEdit(b.Dept)})
}

type objectiveBody struct {
	Ref   string `json:"ref"`
	Title string `json:"title"`
	Owner string `json:"owner"`
	KPI   string `json:"kpi"`
	Risks string `json:"risks"`
}

type activityBody struct {
	ObjectiveID  string `json:"objectiveId"`
	Ref          string `json:"ref"`
	WeekStart    string `json:"weekStart"`
	Owner        string `json:"owner"`
	Title        string `json:"title"`
	Deliverable  string `json:"deliverable"`
	Resources    string `json:"resources"`
	Status       string `json:"status"`
	RecoveryDate string `json:"recoveryDate"`
	Remarks      string `json:"remarks"`
}

type workLineBody struct {
	ActivityID string    `json:"activityId"`
	Ref        string    `json:"ref"`
	Category   string    `json:"category"`
	Title      string    `json:"title"`
	Unit       string    `json:"unit"`
	UnitCost   float64   `json:"unitCost"`
	MonthlyQty []float64 `json:"monthlyQty"`
	Note       string    `json:"note"`
}

type planItemBody struct {
	WorkLineID   string  `json:"workLineId"`
	Ref          string  `json:"ref"`
	Quarter      int     `json:"quarter"`
	NeededBy     string  `json:"neededBy"`
	Item         string  `json:"item"`
	Basis        string  `json:"basis"`
	Qty          float64 `json:"qty"`
	Unit         string  `json:"unit"`
	EstUnitPrice float64 `json:"estUnitPrice"`
	Status       string  `json:"status"`
	Owner        string  `json:"owner"`
	Note         string  `json:"note"`
}

// savePlanEntry creates (no entry id) or replaces (PUT with :entryId) one plan
// entry. A replace takes the whole entry, as its form sends it.
func (a *API) savePlanEntry(c *gin.Context) {
	b, ok := a.planBudget(c, true)
	if !ok {
		return
	}
	ctx, actor := c.Request.Context(), authActorEmail(c)
	entryID := strings.TrimSpace(c.Param("entryId"))
	var (
		id  string
		err error
	)
	switch c.Param("kind") {
	case "objectives":
		var in objectiveBody
		if !bindPlanBody(c, &in) {
			return
		}
		id, err = a.procurement.SaveObjective(ctx, b.ID, entryID, repo.ObjectiveInput{
			Ref: in.Ref, Title: in.Title, Owner: in.Owner, KPI: in.KPI, Risks: in.Risks}, actor)
	case "activities":
		var in activityBody
		if !bindPlanBody(c, &in) {
			return
		}
		id, err = a.procurement.SaveActivity(ctx, b.ID, entryID, repo.ActivityInput{
			ObjectiveID: in.ObjectiveID, Ref: in.Ref, WeekStart: in.WeekStart, Owner: in.Owner, Title: in.Title,
			Deliverable: in.Deliverable, Resources: in.Resources, Status: in.Status, RecoveryDate: in.RecoveryDate,
			Remarks: in.Remarks}, actor)
	case "work-lines":
		var in workLineBody
		if !bindPlanBody(c, &in) {
			return
		}
		id, err = a.procurement.SaveWorkLine(ctx, b.ID, entryID, repo.WorkLineInput{
			ActivityID: in.ActivityID, Ref: in.Ref, Category: in.Category, Title: in.Title, Unit: in.Unit,
			Note: in.Note, UnitCost: in.UnitCost, MonthlyQty: in.MonthlyQty}, actor)
	case "items":
		var in planItemBody
		if !bindPlanBody(c, &in) {
			return
		}
		id, err = a.procurement.SavePlanItem(ctx, b.ID, entryID, repo.PlanItemInput{
			WorkLineID: in.WorkLineID, Ref: in.Ref, NeededBy: in.NeededBy, Item: in.Item, Basis: in.Basis,
			Unit: in.Unit, Status: in.Status, Owner: in.Owner, Note: in.Note, Quarter: in.Quarter, Qty: in.Qty,
			EstUnitPrice: in.EstUnitPrice}, actor)
	default:
		c.JSON(http.StatusNotFound, gin.H{"error": "unknown plan section; use objectives, activities, work-lines or items"})
		return
	}
	if mapProcurementErr(c, err) {
		return
	}
	if entryID == "" {
		c.JSON(http.StatusCreated, gin.H{"id": id})
		return
	}
	c.JSON(http.StatusOK, gin.H{"id": id})
}

func bindPlanBody(c *gin.Context, dst any) bool {
	if err := c.ShouldBindJSON(dst); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body: " + err.Error()})
		return false
	}
	return true
}

// deletePlanEntry serves DELETE /budgets/:id/plan/:kind/:entryId.
func (a *API) deletePlanEntry(c *gin.Context) {
	b, ok := a.planBudget(c, true)
	if !ok {
		return
	}
	err := a.procurement.DeletePlanEntry(c.Request.Context(), b.ID, c.Param("kind"),
		strings.TrimSpace(c.Param("entryId")), authActorEmail(c))
	if mapProcurementErr(c, err) {
		return
	}
	c.Status(http.StatusNoContent)
}

// putQuarterCaps serves PUT /budgets/:id/plan/quarter-caps {"caps": [q1, q2,
// q3, q4]}; {"caps": null} clears them. Caps are advisory.
func (a *API) putQuarterCaps(c *gin.Context) {
	b, ok := a.planBudget(c, true)
	if !ok {
		return
	}
	var in struct {
		Caps []float64 `json:"caps"`
	}
	if !bindPlanBody(c, &in) {
		return
	}
	if mapProcurementErr(c, a.procurement.SetQuarterCaps(c.Request.Context(), b.ID, in.Caps, authActorEmail(c))) {
		return
	}
	c.Status(http.StatusNoContent)
}

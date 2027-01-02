package repo

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

func amt(v float64) *float64 { return &v }

func person(dept, who string, max *float64) ApprovalLimit {
	return ApprovalLimit{Level: LimitDepartment, Department: dept, HolderKind: "person", Holder: who, MaxAmount: max}
}
func role(dept, name string, max *float64) ApprovalLimit {
	return ApprovalLimit{Level: LimitDepartment, Department: dept, HolderKind: "role", Holder: name, MaxAmount: max}
}

func TestDepartmentVerdict(t *testing.T) {
	list := []ApprovalLimit{
		role("HR", "hr-officer", amt(500)), role("HR", "hr-manager", amt(2000)), person("HR", "ann@x.co", amt(900)),
		role("", "staff-lead", nil),
	}
	ann := Signer{Email: "Ann@x.co", Roles: []string{"hr-manager"}}
	officer := Signer{Email: "o@x.co", Roles: []string{"hr-officer"}}
	manager := Signer{Email: "m@x.co", Roles: []string{"HR-Manager", "hr-officer"}}
	lead := Signer{Email: "l@x.co", Roles: []string{"staff-lead"}}
	for _, c := range []struct {
		name   string
		dept   string
		who    Signer
		amount float64
		ok     bool
	}{
		{"at the limit", "Human Resources", officer, 500, true},
		{"over it", "HR", officer, 501, false},
		{"the higher of two roles", "HR", manager, 1999, true},
		{"over everyone: the highest sends it on", "HR", manager, 90000, true},
		{"over everyone, not the highest", "HR", officer, 90000, false},
		{"a person's own limit beats their role", "HR", ann, 1000, false},
		{"a department with its own list leaves the general one out", "HR", lead, 1, false},
		{"the general list for the others", "Production", lead, 1e9, true},
		{"not named", "Production", officer, 1, false},
	} {
		if got := departmentVerdict(forDepartment(list, c.dept), c.who, c.amount); (got == "") != c.ok {
			t.Errorf("%s: %q", c.name, got)
		}
	}
	if departmentVerdict(nil, officer, 5) != "" {
		t.Error("with nobody named there is nothing to wait for")
	}
}

func TestIntegration_ApprovalLimits(t *testing.T) {
	pool, p := budgetControlPool(t)
	ctx := context.Background()
	clear := func() { _, _ = pool.Exec(ctx, `DELETE FROM approval_limits`) }
	clear()
	t.Cleanup(clear)
	tag := uuid.NewString()[:8]
	boss := Signer{Email: "boss-" + tag + "@x.co"}
	asker := Signer{Email: "asker-" + tag + "@x.co", Roles: []string{"staff-" + tag}}
	head := Signer{Email: "head-" + tag + "@x.co"}
	dept := "Dept" + tag
	budget := finLine(t, p, ctx, uuid.NewString(), "FY27", "6100", dept, 100000)
	set := func(l ApprovalLimit) *ApprovalLimit {
		t.Helper()
		out, err := p.SaveApprovalLimit(ctx, l, boss)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	ask := func(total float64, by Signer) (id, status string) {
		t.Helper()
		r, err := p.CreateInboundRequest(ctx, InboundRequest{OriginSystem: "hr", OriginRef: uuid.NewString(), Title: "Chairs", Dept: dept,
			Requester: by.Email, Total: total, BudgetID: budget, AskedBy: &by})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID, r.Status
	}

	// Nobody named: straight to Procurement, as before.
	if _, st := ask(100, asker); st != "Pending Approval" {
		t.Fatalf("no approvers: %s", st)
	}
	line := set(ApprovalLimit{Level: "department", Department: dept, HolderKind: "person", Holder: head.Email, MaxAmount: amt(1000)})
	id, st := ask(100, asker)
	if st != StatusAwaitingDepartment {
		t.Fatalf("with an approver: %s", st)
	}
	if _, st := ask(100, head); st != "Pending Approval" {
		t.Errorf("the approver's own request: %s", st)
	}
	all := func(string) bool { return true }
	if _, _, err := p.ApproveRequisitionTier(ctx, id, boss.Email, all, ""); !errors.Is(err, ErrConflict) {
		t.Errorf("Procurement signing first: %v", err)
	}
	pending := "pending approval"
	if _, err := p.UpdateRequisition(ctx, id, nil, nil, nil, &pending, nil, nil, nil, nil, nil, boss.Email); !errors.Is(err, ErrConflict) {
		t.Errorf("Procurement moving it on by an edit: %v", err)
	}
	if _, err := p.DecideDepartmentRequest(ctx, id, true, "", asker); !errors.Is(err, ErrForbidden) {
		t.Errorf("someone not named: %v", err)
	}
	waiting, err := p.ListDepartmentRequests(ctx, head)
	if err != nil || len(waiting) != 1 || waiting[0].ID != id || waiting[0].CannotApprove != "" {
		t.Fatalf("waiting: %+v %v", waiting, err)
	}
	if r, err := p.DecideDepartmentRequest(ctx, id, true, "ok", head); err != nil || r.Status != "Pending Approval" {
		t.Fatalf("department approval: %v %v", r, err)
	}

	// The last approval in Procurement needs a limit that covers the amount.
	set(ApprovalLimit{Level: "procurement", HolderKind: "person", Holder: boss.Email + ".other", MaxAmount: amt(50)})
	small := WithSigner(ctx, Signer{Email: boss.Email + ".other"})
	if _, _, err := p.ApproveRequisitionTier(small, id, boss.Email+".other", all, ""); !errors.Is(err, ErrForbidden) {
		t.Errorf("over the signer's limit: %v", err)
	}
	// A holder of a later band only may approve it instead.
	later := func(code string) bool { return code == "procurement.approve_requisition_tier3" }
	if r, _, err := p.ApproveRequisitionTier(WithSigner(ctx, boss), id, boss.Email, later, ""); err != nil || r.Status != "approved" {
		t.Errorf("no limit set for this person: %v %v", r, err)
	}

	if ds, err := p.DepartmentsInUse(ctx); err != nil || !slices.Contains(ds, CanonicalDeptCode(dept)) {
		t.Errorf("departments in use: %v %v", ds, err)
	}

	// Declining needs a reason and ends it.
	id, _ = ask(100, asker)
	if _, err := p.DecideDepartmentRequest(ctx, id, false, " ", head); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("decline without a reason: %v", err)
	}
	if r, err := p.DecideDepartmentRequest(ctx, id, false, "Not this year", head); err != nil || r.Status != "rejected" {
		t.Errorf("decline: %v %v", r, err)
	}

	// Nobody changes their own limit, and removing the last approver lets what
	// waited go on.
	if _, err := p.SaveApprovalLimit(ctx, ApprovalLimit{Level: "department", Department: dept, HolderKind: "person", Holder: head.Email}, head); !errors.Is(err, ErrForbidden) {
		t.Errorf("own limit: %v", err)
	}
	if err := p.DeleteApprovalLimit(ctx, line.ID, head); !errors.Is(err, ErrForbidden) {
		t.Errorf("removing one's own limit: %v", err)
	}
	id, _ = ask(100, asker)
	if err := p.DeleteApprovalLimit(ctx, line.ID, boss); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM requisitions WHERE id::text = $1`, id).Scan(&status); err != nil || status != "Pending Approval" {
		t.Errorf("after the last approver left: %q %v", status, err)
	}
	for _, bad := range []ApprovalLimit{
		{Level: "finance", HolderKind: "role", Holder: "x"}, {Level: "procurement", HolderKind: "person", Holder: "Ann"},
		{Level: "procurement", HolderKind: "role", Holder: "x", MaxAmount: amt(0)},
	} {
		if _, err := p.SaveApprovalLimit(ctx, bad, boss); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%+v: %v", bad, err)
		}
	}
}

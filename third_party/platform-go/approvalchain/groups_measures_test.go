package approvalchain

import (
	"errors"
	"testing"
)

func groupChain() Chain {
	return Chain{
		Key:           "quote.discount",
		TerminalLabel: "Approved",
		Desks: []Desk{
			{Key: "rep_lead", Label: "Sales lead", Groups: []string{"sales-lead"}},
			{Key: "sales_manager", Label: "Sales manager", Groups: []string{"Sales-Manager"},
				Measure: "discount_pct", MinAmount: 15},
		},
	}
}

func TestDeskHeldByExactGroup(t *testing.T) {
	reg := MustRegistry(groupChain())
	c, _ := reg.Get("quote.discount")
	d, _ := c.Desk("sales_manager")
	if !d.Holds(Actor{ID: "a", Groups: []string{"sales-manager"}}) {
		t.Fatal("group names should match case-insensitively")
	}
	if !d.Holds(Actor{ID: "a", Roles: []string{" SALES-MANAGER "}}) {
		t.Fatal("a role carrying the group name should hold the desk")
	}
	if d.Holds(Actor{ID: "a", Groups: []string{"sales-manager-deputy"}}) {
		t.Fatal("groups match exactly, never by substring")
	}
	if r, _ := d.MatchedRole(Actor{ID: "a", Roles: []string{"x"}, Groups: []string{"sales-manager"}}); r != "sales-manager" {
		t.Fatalf("matched role = %q, want the group", r)
	}
	if got := reg.DesksForRole("sales-lead")["quote.discount"]; len(got) != 1 || got[0] != "rep_lead" {
		t.Fatalf("desk queue by group = %v", got)
	}
}

func TestDeskNeedsGroupsOrPatterns(t *testing.T) {
	_, err := NewRegistry(Chain{Key: "x", Desks: []Desk{{Key: "a", Groups: []string{"  "}}}})
	if !errors.Is(err, errNoRoles) {
		t.Fatalf("blank groups only: err = %v, want errNoRoles", err)
	}
}

func TestDeskEngagesOnNamedMeasure(t *testing.T) {
	reg := MustRegistry(groupChain())
	c, _ := reg.Get("quote.discount")
	small := c.Engaged(Options{Amount: 1e9, Measures: map[string]float64{"discount_pct": 10}})
	if len(small) != 1 {
		t.Fatalf("10%% discount engaged %d desks; the amount must not stand in for the measure", len(small))
	}
	deep := c.Engaged(Options{Measures: map[string]float64{"discount_pct": 15}})
	if len(deep) != 2 {
		t.Fatalf("15%% discount engaged %d desks, want 2", len(deep))
	}
	if n := len(c.Engaged(Options{})); n != 1 {
		t.Fatalf("missing measure engaged %d desks, want 1 (reads as zero)", n)
	}
}

func TestMeasuresSurviveTheChain(t *testing.T) {
	e := NewEngine(MustRegistry(groupChain()))
	step := newStepper(t)
	s := New("quote.discount", "rep@iag", Options{Measures: map[string]float64{"discount_pct": 20}})
	s = step(e.Submit(s, Actor{ID: "rep@iag"}))
	s = step(e.Advance(s, Actor{ID: "lead@iag", Groups: []string{"sales-lead"}}, ""))
	if s.Status.Terminal() {
		t.Fatal("a 20% discount must still reach the sales manager")
	}
	if w, _ := e.WaitingOn(s); w.Key != "sales_manager" {
		t.Fatalf("waiting on %q", w.Key)
	}
	s = step(e.Advance(s, Actor{ID: "mgr@iag", Groups: []string{"sales-manager"}}, ""))
	if !s.Status.Terminal() {
		t.Fatalf("status %q, want approved", s.Status)
	}
	m := s.Options().Measures
	m["discount_pct"] = 0
	if s.Measures["discount_pct"] != 20 {
		t.Fatal("Options() must return copies, not the state's own maps")
	}
}

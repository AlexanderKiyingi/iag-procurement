package notifications

import (
	"reflect"
	"testing"
	"time"
)

func TestBudgetAlertRecipients(t *testing.T) {
	t.Setenv("BUDGET_ALERT_EMAILS", " finance@x.test, ops@x.test ,,not-an-address")
	t.Setenv("BUDGET_ALERT_EMAILS_PROD", "plant@x.test;Finance@x.test")
	t.Setenv("BUDGET_ALERT_EMAILS_FLEET_OPS", "fleet@x.test")

	cases := []struct {
		dept string
		want []string
	}{
		// Global list plus the department's own, de-duplicated case-insensitively.
		{"PROD", []string{"finance@x.test", "ops@x.test", "plant@x.test"}},
		// Lower-case codes map to the same variable.
		{"prod", []string{"finance@x.test", "ops@x.test", "plant@x.test"}},
		// Non-alphanumerics become '_'.
		{"fleet-ops", []string{"finance@x.test", "ops@x.test", "fleet@x.test"}},
		// No per-department list: global only.
		{"MAINT", []string{"finance@x.test", "ops@x.test"}},
		// Blank department: global only.
		{"", []string{"finance@x.test", "ops@x.test"}},
	}
	for _, c := range cases {
		if got := BudgetAlertRecipients(c.dept); !reflect.DeepEqual(got, c.want) {
			t.Errorf("BudgetAlertRecipients(%q) = %v, want %v", c.dept, got, c.want)
		}
	}

	t.Setenv("BUDGET_ALERT_EMAILS", "")
	if got := BudgetAlertRecipients("MAINT"); len(got) != 0 {
		t.Errorf("nothing configured: got %v, want none", got)
	}
	if got := BudgetAlertRecipients("PROD"); !reflect.DeepEqual(got, []string{"plant@x.test", "Finance@x.test"}) {
		t.Errorf("department list only: got %v", got)
	}
}

func TestBudgetAlertDeptEnvKey(t *testing.T) {
	for in, want := range map[string]string{
		"PROD":      "BUDGET_ALERT_EMAILS_PROD",
		" maint ":   "BUDGET_ALERT_EMAILS_MAINT",
		"fleet-ops": "BUDGET_ALERT_EMAILS_FLEET_OPS",
		"":          "",
	} {
		if got := BudgetAlertDeptEnvKey(in); got != want {
			t.Errorf("BudgetAlertDeptEnvKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBudgetAlertRetryDelay(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		1: time.Minute, 2: 2 * time.Minute, 4: 8 * time.Minute, 7: time.Hour, 20: time.Hour,
	} {
		if got := budgetAlertRetryDelay(attempts); got != want {
			t.Errorf("budgetAlertRetryDelay(%d) = %v, want %v", attempts, got, want)
		}
	}
}

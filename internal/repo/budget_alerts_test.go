package repo

import (
	"os"
	"testing"
)

func TestBudgetAlertThresholdsDefault(t *testing.T) {
	t.Setenv("BUDGET_ALERT_THRESHOLDS", "")
	got := BudgetAlertThresholds()
	if len(got) != 2 || got[0] != 80 || got[1] != 90 {
		t.Fatalf("default thresholds: %v", got)
	}
}

func TestBudgetAlertThresholdsCustom(t *testing.T) {
	t.Setenv("BUDGET_ALERT_THRESHOLDS", "75,85,95")
	got := BudgetAlertThresholds()
	if len(got) != 3 || got[0] != 75 || got[2] != 95 {
		t.Fatalf("custom thresholds: %v", got)
	}
	_ = os.Unsetenv("BUDGET_ALERT_THRESHOLDS")
}

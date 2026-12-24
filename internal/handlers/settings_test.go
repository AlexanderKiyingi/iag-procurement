package handlers

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/alvor-technologies/iag-platform-go/settings"

	"iag-procurement/backend/internal/config"
)

// Every variable the service reads is either listed on IAG Admin's
// Procurement page or deliberately hidden. A new variable anywhere in the
// service's code fails this test until it is declared in settings.go.
func TestEverySettingIsDeclaredOrHidden(t *testing.T) {
	declared := map[string]bool{}
	for _, k := range SettingsRegistry(&config.Config{}).Keys() {
		declared[k] = true
	}
	for _, k := range hiddenSettings {
		if declared[k] {
			t.Errorf("%s is both declared and hidden", k)
		}
		declared[k] = true
	}
	// BASE_CURRENCY is the older name of PROCUREMENT_BASE_CURRENCY, declared there.
	declared["BASE_CURRENCY"] = true
	re := regexp.MustCompile(`(?:getenv|envOr|envTrue|durationEnv|os\.Getenv|os\.LookupEnv)\("([A-Z][A-Z0-9_]+)"`)
	for _, root := range []string{"../../cmd", "../../internal"} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") || strings.HasSuffix(path, "/settings.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, m := range re.FindAllSubmatch(src, -1) {
				if !declared[string(m[1])] {
					t.Errorf("%s reads %s, which is neither declared in settings.go nor in hiddenSettings", path, m[1])
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestSettingsReportHidesSecrets(t *testing.T) {
	t.Setenv("SERVICE_CLIENT_SECRET", "very-secret-value-123")
	t.Setenv("S3_SECRET_ACCESS_KEY", "very-secret-s3-key")
	t.Setenv("UPSTREAM_FINANCE", "http://u:p@iag-finance.railway.internal:8080")
	c := &config.Config{ServiceClientSecret: "very-secret-value-123", S3SecretAccessKey: "very-secret-s3-key",
		UpstreamFinance: os.Getenv("UPSTREAM_FINANCE"), FleetFuelBridgeEnabled: true}
	w := httptest.NewRecorder()
	SettingsRegistry(c).Handler()(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/settings", nil))
	var rep settings.Report
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`very-secret|u:p@`).MatchString(w.Body.String()) {
		t.Fatalf("report leaks a secret: %s", w.Body.String())
	}
	for _, v := range rep.Settings {
		if v.Key == "PROCUREMENT_FLEET_FUEL_BRIDGE_ENABLED" && (v.Value != true || !v.Critical || v.ConnectsTo != "fleet") {
			t.Fatalf("PROCUREMENT_FLEET_FUEL_BRIDGE_ENABLED: %+v", v)
		}
		if v.Key == "UPSTREAM_FINANCE" && (v.Value != "http://iag-finance.railway.internal:8080" || v.Source != "deployment") {
			t.Fatalf("UPSTREAM_FINANCE: %+v", v)
		}
	}
}

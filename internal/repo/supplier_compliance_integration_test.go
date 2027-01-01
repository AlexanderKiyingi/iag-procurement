package repo

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"iag-procurement/backend/internal/models"
	"iag-procurement/backend/internal/outbox"
)

// Supplier documents, the one shared supplier check, and the tax fields.
// Requires TEST_DATABASE_URL.
func TestSupplierComplianceCheck(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetApprovalThreshold(1_000_000_000)
	cat := "Cat-" + uuid.NewString()[:8]
	vendor, err := p.CreateVendor(ctx, "Acme "+uuid.NewString()[:8], "", cat, "", "", "", "UG", "", 0, "Active", "buyer@x")
	if err != nil {
		t.Fatal(err)
	}
	item, _ := p.CreateItem(ctx, "SKU-"+uuid.NewString()[:8], "Widget", "Supplies", "ea", 0, 0, 0, "USD", "", nil, "buyer@x")
	budget, _ := p.CreateBudget(ctx, "BC-"+uuid.NewString(), "FYTEST", 1_000_000, "Ops", "buyer@x")
	order := func() error {
		_, err := p.CreatePurchaseOrder(ctx, vendor.ID, "PO", "", budget.ID, "", nil, []models.PoLine{{ItemID: item.ID, Qty: 1, Price: 10}}, "buyer@x")
		return err
	}
	setMode := func(m string) {
		t.Helper()
		if _, err := p.PutSupplierSettings(ctx, map[string]string{SettingComplianceMode: m}, "admin@x"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		p.PutSupplierSettings(ctx, map[string]string{SettingComplianceMode: "warn"}, "cleanup")
		p.pool.Exec(ctx, `DELETE FROM supplier_document_requirements WHERE category = $1`, cat)
	})
	if _, err := p.ReplaceDocRequirements(ctx, []DocRequirement{{Category: cat, DocType: "Tax Clearance"}, {Category: cat, DocType: "trading_licence"}}, "admin@x"); err != nil {
		t.Fatal(err)
	}
	defer func() { p.ReplaceDocRequirements(ctx, nil, "cleanup") }()

	t.Run("default is warn: nothing is refused, the gap is logged", func(t *testing.T) {
		if mode, _ := supplierSetting(ctx, p.pool, SettingComplianceMode); mode != "warn" {
			t.Fatalf("default mode %q", mode)
		}
		if err := order(); err != nil {
			t.Fatalf("warn mode refused an order: %v", err)
		}
		var n int
		p.pool.QueryRow(ctx, `SELECT count(*) FROM audit_entries WHERE action = 'compliance-warning' AND target = $1 AND detail LIKE '%tax clearance is not on file%'`, vendor.ID).Scan(&n)
		if n == 0 {
			t.Fatal("no warning recorded")
		}
		c, err := p.GetVendorCompliance(ctx, vendor.ID)
		if err != nil || len(c.Items) != 2 || c.BlocksNewWork {
			t.Fatalf("%+v %v", c, err)
		}
	})

	t.Run("block refuses missing, then expired; open work is untouched", func(t *testing.T) {
		setMode("block")
		err := order()
		if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "tax clearance is not on file") || !strings.Contains(err.Error(), "Acme") {
			t.Fatalf("missing: %v", err)
		}
		past := time.Now().UTC().AddDate(0, 0, -3).Format("2006-01-02")
		doc, err := p.AddSupplierDocument(ctx, vendor.ID, SupplierDocInput{DocType: "tax clearance", Number: "TC-1", ExpiresOn: &past}, "clerk@x")
		if err != nil || doc.DocType != "tax_clearance" {
			t.Fatalf("%+v %v", doc, err)
		}
		fut := time.Now().UTC().AddDate(1, 0, 0).Format("2006-01-02")
		if _, err := p.AddSupplierDocument(ctx, vendor.ID, SupplierDocInput{DocType: "trading_licence", ExpiresOn: &fut}, "clerk@x"); err != nil {
			t.Fatal(err)
		}
		if err := order(); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "tax clearance expired on "+past) {
			t.Fatalf("expired: %v", err)
		}
		// A renewal on file lifts it; the newest expiry counts.
		if _, err := p.AddSupplierDocument(ctx, vendor.ID, SupplierDocInput{DocType: "tax_clearance", ExpiresOn: &fut}, "clerk@x"); err != nil {
			t.Fatal(err)
		}
		if err := order(); err != nil {
			t.Fatalf("renewed: %v", err)
		}
	})

	t.Run("expiring soon only warns, even in block mode", func(t *testing.T) {
		soon := time.Now().UTC().AddDate(0, 0, 5).Format("2006-01-02")
		p.pool.Exec(ctx, `DELETE FROM supplier_documents WHERE vendor_id::text = $1`, vendor.ID)
		fut := time.Now().UTC().AddDate(1, 0, 0).Format("2006-01-02")
		p.AddSupplierDocument(ctx, vendor.ID, SupplierDocInput{DocType: "tax_clearance", ExpiresOn: &soon}, "clerk@x")
		p.AddSupplierDocument(ctx, vendor.ID, SupplierDocInput{DocType: "trading_licence", ExpiresOn: &fut}, "clerk@x")
		if err := order(); err != nil {
			t.Fatal(err)
		}
		c, _ := p.GetVendorCompliance(ctx, vendor.ID)
		got := map[string]string{}
		for _, it := range c.Items {
			got[it.DocType] = it.Status
		}
		if got["tax_clearance"] != "expiring" || got["trading_licence"] != "ok" || c.BlocksNewWork {
			t.Fatalf("%v", got)
		}
	})

	t.Run("one check covers invitations and awards", func(t *testing.T) {
		p.pool.Exec(ctx, `DELETE FROM supplier_documents WHERE vendor_id::text = $1`, vendor.ID)
		err := p.pool.QueryRow(ctx, `SELECT 1`).Scan(new(int))
		_ = err
		tx, _ := p.pool.Begin(ctx)
		defer tx.Rollback(ctx)
		if err := assertInvitable(ctx, tx, []string{vendor.ID}); !errors.Is(err, ErrConflict) {
			t.Fatalf("invite in block mode: %v", err)
		}
		if err := assertSupplierUsable(ctx, tx, vendor.ID, useAward); !errors.Is(err, ErrConflict) {
			t.Fatalf("award in block mode: %v", err)
		}
		tx.Rollback(ctx)
		setMode("warn")
		tx, _ = p.pool.Begin(ctx)
		defer tx.Rollback(ctx)
		if err := assertInvitable(ctx, tx, []string{vendor.ID}); err != nil {
			t.Fatalf("invite in warn mode: %v", err)
		}
		if err := assertInvitable(ctx, tx, []string{uuid.NewString()}); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("unknown supplier: %v", err)
		}
	})

	t.Run("inactive: refused for invitations always, for orders only in block mode", func(t *testing.T) {
		p.pool.Exec(ctx, `DELETE FROM supplier_document_requirements WHERE category = $1`, cat)
		p.pool.Exec(ctx, `UPDATE vendors SET status = 'Inactive' WHERE id::text = $1`, vendor.ID)
		tx, _ := p.pool.Begin(ctx)
		defer tx.Rollback(ctx)
		if err := assertInvitable(ctx, tx, []string{vendor.ID}); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("invite inactive: %v", err)
		}
		if err := order(); err != nil {
			t.Fatalf("warn mode must not start refusing inactive suppliers: %v", err)
		}
		setMode("block")
		if err := order(); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "Inactive") {
			t.Fatalf("block mode inactive: %v", err)
		}
	})
}

func TestSupplierTaxFields(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetOutbox(outbox.NewStore(p.pool))
	mk := func(name string) string {
		v, err := p.CreateVendor(ctx, name+" "+uuid.NewString()[:8], "", "Supplies", "", "", "", "UG", "", 0, "Active", "buyer@x")
		if err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	a, b := mk("Alpha"), mk("Beta")
	tin := "1" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	yes := true
	legal := "Alpha Trading Ltd"
	c, err := p.SetVendorTax(ctx, a, VendorTaxChange{TIN: &tin, VATRegistered: &yes, LegalName: &legal}, "clerk@x")
	if err != nil || c.TIN != strings.ToUpper(tin) || !c.VATRegistered || c.WithholdingExempt || c.LegalName != legal {
		t.Fatalf("%+v %v", c, err)
	}
	spaced := " " + strings.ToLower(tin[:4]) + " " + tin[4:] + " "
	if _, err := p.SetVendorTax(ctx, b, VendorTaxChange{TIN: &spaced}, "clerk@x"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "Alpha") {
		t.Fatalf("duplicate tin: %v", err)
	}
	if _, err := p.SetVendorTax(ctx, uuid.NewString(), VendorTaxChange{LegalName: &legal}, "clerk@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown supplier: %v", err)
	}

	t.Run("only finance sets the withholding exemption", func(t *testing.T) {
		no, other := false, "Alpha Renamed Ltd"
		if _, err := p.SetVendorTax(ctx, a, VendorTaxChange{LegalName: &other, WithholdingExempt: &yes}, "clerk@x"); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "Finance") {
			t.Fatalf("change: %v", err)
		}
		if got, _ := p.GetVendorCompliance(ctx, a); got.LegalName != legal || got.WithholdingExempt {
			t.Fatalf("a refused save was kept: %+v", got)
		}
		// The app that is live today sends the unchanged value with every save.
		if _, err := p.SetVendorTax(ctx, a, VendorTaxChange{LegalName: &legal, WithholdingExempt: &no}, "clerk@x"); err != nil {
			t.Fatalf("unchanged value: %v", err)
		}
	})

	t.Run("duplicates are found by tin, then by name", func(t *testing.T) {
		m, err := p.FindVendorDuplicates(ctx, spaced, c.Name+"")
		if err != nil || len(m) != 1 || m[0].Match != "tin" || m[0].ID != a {
			t.Fatalf("%+v %v", m, err)
		}
		m, _ = p.FindVendorDuplicates(ctx, "", strings.ToUpper(strings.ReplaceAll(c.Name, " ", "")))
		if len(m) != 1 || m[0].Match != "name" {
			t.Fatalf("%+v", m)
		}
	})

	t.Run("the tax fields travel on every vendor event, and a finance echo cannot blank them", func(t *testing.T) {
		var party string
		p.pool.QueryRow(ctx, `SELECT party_id::text FROM vendors WHERE id::text = $1`, a).Scan(&party)
		got := outboxPayloads(t, p, ctx, "party.vendor.upserted", party)
		last := got[len(got)-1]
		if last["tin"] != strings.ToUpper(tin) || last["vat_registered"] != true || last["withholding_exempt"] != false || last["legal_name"] != legal {
			t.Fatalf("event %+v", last)
		}
		// An ordinary edit still carries them.
		ph := "0700"
		if _, err := p.UpdateVendor(ctx, a, nil, nil, nil, nil, nil, &ph, nil, nil, nil, nil, "clerk@x"); err != nil {
			t.Fatal(err)
		}
		got = outboxPayloads(t, p, ctx, "party.vendor.upserted", party)
		if last = got[len(got)-1]; last["tin"] != strings.ToUpper(tin) {
			t.Fatalf("edit event lost the tin: %+v", last)
		}
		// Finance's copy of the vendor arriving here changes the contact data only.
		if err := p.UpsertVendorByParty(ctx, party, "", "Alpha renamed", "", "", "", "", ""); err != nil {
			t.Fatal(err)
		}
		after, _ := p.GetVendorCompliance(ctx, a)
		if after.TIN != strings.ToUpper(tin) || !after.VATRegistered || after.LegalName != legal {
			t.Fatalf("echo changed the tax fields: %+v", after)
		}
	})
}

func TestSupplierDocumentsAndRules(t *testing.T) {
	p, ctx := testProcurement(t)
	v, err := p.CreateVendor(ctx, "Docs "+uuid.NewString()[:8], "", "Supplies", "", "", "", "UG", "", 0, "Active", "buyer@x")
	if err != nil {
		t.Fatal(err)
	}
	bad := "31/12/2027"
	if _, err := p.AddSupplierDocument(ctx, v.ID, SupplierDocInput{DocType: "tin", ExpiresOn: &bad}, "c@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("bad date: %v", err)
	}
	if _, err := p.AddSupplierDocument(ctx, v.ID, SupplierDocInput{}, "c@x"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("no type: %v", err)
	}
	if _, err := p.AddSupplierDocument(ctx, uuid.NewString(), SupplierDocInput{DocType: "tin"}, "c@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown supplier: %v", err)
	}
	d, err := p.AddSupplierDocument(ctx, v.ID, SupplierDocInput{DocType: "tin", Number: "N1"}, "c@x")
	if err != nil {
		t.Fatal(err)
	}
	chk, err := p.CheckSupplierDocument(ctx, v.ID, d.ID, "checker@x")
	if err != nil || chk.CheckedBy != "checker@x" || chk.CheckedAt == nil {
		t.Fatalf("%+v %v", chk, err)
	}
	day := "2030-01-01"
	up, err := p.UpdateSupplierDocument(ctx, v.ID, d.ID, SupplierDocInput{ExpiresOn: &day}, "c@x")
	if err != nil || up.CheckedBy != "" || up.Number != "N1" || strVal(up.ExpiresOn) != day {
		t.Fatalf("a change must clear the check and keep the rest: %+v %v", up, err)
	}
	if _, err := p.CheckSupplierDocument(ctx, uuid.NewString(), d.ID, "x@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another supplier's document: %v", err)
	}
	if err := p.DeleteSupplierDocument(ctx, v.ID, d.ID, "c@x"); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteSupplierDocument(ctx, v.ID, d.ID, "c@x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("twice: %v", err)
	}

	t.Run("settings validate and default", func(t *testing.T) {
		for k, v := range map[string]string{SettingComplianceMode: "maybe", SettingComplianceWarnDays: "0", "message.order_approved": "perhaps", SettingMessageTestAddress: "a b", "nope": "1"} {
			if _, err := p.PutSupplierSettings(ctx, map[string]string{k: v}, "a@x"); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("%s=%s: %v", k, v, err)
			}
		}
		all, err := p.ListSupplierSettings(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, s := range all {
			got[s.Key] = s.Value
		}
		if got[SettingComplianceMode] != "warn" || got["message.order_approved"] != "off" || got[SettingComplianceWarnDays] != "30" {
			t.Fatalf("%v", got)
		}
	})
}

// Two people adding the same tax number at once: exactly one wins.
func TestSupplierTinIsUniqueUnderRace(t *testing.T) {
	p, ctx := testProcurement(t)
	tin := "9" + strings.ReplaceAll(uuid.NewString()[:8], "-", "")
	var ids []string
	for i := 0; i < 4; i++ {
		v, err := p.CreateVendor(ctx, "Race "+uuid.NewString()[:8], "", "Supplies", "", "", "", "UG", "", 0, "Active", "buyer@x")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, v.ID)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	won := 0
	refused := 0
	for _, id := range ids {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, err := p.SetVendorTax(ctx, id, VendorTaxChange{TIN: &tin}, "c@x")
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				won++
			} else if errors.Is(err, ErrConflict) {
				refused++
			}
		}(id)
	}
	wg.Wait()
	if won != 1 || refused != 3 {
		t.Fatalf("%d suppliers took the same tax number, %d were refused cleanly", won, refused)
	}
}

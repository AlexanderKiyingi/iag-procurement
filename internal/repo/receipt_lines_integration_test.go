package repo

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"iag-procurement/backend/internal/models"
)

type receiptState struct {
	qty       []float64
	status    string
	spent     float64
	committed float64
}

func readReceiptState(t *testing.T, p *Procurement, ctx context.Context, f p3Fixture) (s receiptState) {
	t.Helper()
	po, err := p.GetPurchaseOrder(ctx, f.poID)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range po.Items {
		s.qty = append(s.qty, l.ReceivedQty)
	}
	s.status = po.Status
	if err := p.pool.QueryRow(ctx, `SELECT spent, committed FROM budgets WHERE id = $1`, f.budgetID).Scan(&s.spent, &s.committed); err != nil {
		t.Fatal(err)
	}
	return
}

func receive(p *Procurement, ctx context.Context, f p3Fixture, status string, lines ...models.GrnLine) (*models.Grn, error) {
	return p.CreateGrn(ctx, f.vendorID, &f.poID, "r", status, nil, lines, false, "", "", "", "t")
}

// Requires TEST_DATABASE_URL.
func TestReceiptIsCheckedAgainstTheOrder(t *testing.T) {
	p, ctx := testProcurement(t)
	f, other := p3PO(t, p, ctx, [2]float64{10, 100}), p3PO(t, p, ctx, [2]float64{1, 1})
	item := f.items[0]

	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: item, Qty: 11}); !errors.Is(err, ErrConflict) {
		t.Fatalf("over the order: %v", err)
	}
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: other.items[0], Qty: 1}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("item not on the order: %v", err)
	}
	if _, err := p.CreateGrn(ctx, other.vendorID, &f.poID, "r", "Draft", nil, nil, false, "", "", "", "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("another supplier: %v", err)
	}
	otherPO, err := p.GetPurchaseOrder(ctx, other.poID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := receive(p, ctx, f, "Draft", models.GrnLine{ItemID: item, Qty: 1, PoLineID: &otherPO.Items[0].ID}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("line of another order: %v", err)
	}

	// The order's price, not the one typed; and the line is named.
	g, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: item, Qty: 8, UnitPrice: 9})
	if err != nil || len(g.Lines) != 1 || g.Lines[0].UnitPrice != 100 || g.Lines[0].PoLineID == nil {
		t.Fatalf("receipt = %+v %v", g, err)
	}
	if s := readReceiptState(t, p, ctx, f); s.qty[0] != 8 || s.status != "Partially Received" || s.spent != 800 || s.committed != 200 {
		t.Fatalf("after 8: %+v", s)
	}
	// A draft may say anything; posting it may not.
	d, err := receive(p, ctx, f, "Draft", models.GrnLine{ItemID: item, Qty: 3})
	if err != nil {
		t.Fatal(err)
	}
	posted := "Posted"
	post := func(id string) error {
		_, err := p.UpdateGrn(ctx, id, nil, nil, nil, nil, &posted, nil, nil, nil, nil, nil, "t")
		return err
	}
	if err := post(d.ID); !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "at most 2 more") {
		t.Fatalf("posting 3 of 2: %v", err)
	}
	// Reversing the first receipt makes room, and both reversals are exact.
	undoPosting(t, p, ctx, g.ID)
	if err := post(d.ID); err != nil {
		t.Fatal(err)
	}
	undoPosting(t, p, ctx, d.ID)
	if s := readReceiptState(t, p, ctx, f); s.qty[0] != 0 || s.status != "Approved" || s.spent != 0 || s.committed != 1000 {
		t.Fatalf("after reversing: %+v", s)
	}
	// A draft made while the order was approved cannot post once it is not.
	if _, err := p.pool.Exec(ctx, `UPDATE purchase_orders SET status = 'Pending Approval' WHERE id = $1`, f.poID); err != nil {
		t.Fatal(err)
	}
	if err := post(d.ID); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("posting against a reopened order: %v", err)
	}
	// Cancelling it is always possible.
	cancelled := "Cancelled"
	if _, err := p.UpdateGrn(ctx, d.ID, nil, nil, nil, nil, &cancelled, nil, nil, nil, nil, nil, "t"); err != nil {
		t.Fatal(err)
	}
}

func TestReceiptToleranceIsPerItemThenCompany(t *testing.T) {
	p, ctx := testProcurement(t)
	p.SetOverReceiptTolerance(10)
	f := p3PO(t, p, ctx, [2]float64{100, 1}, [2]float64{100, 1})
	zero, bad := 0.0, 101.0
	if err := p.SetItemOverReceipt(ctx, f.items[1], &zero, "t"); err != nil {
		t.Fatal(err)
	}
	if err := p.SetItemOverReceipt(ctx, f.items[1], &bad, "t"); !errors.Is(err, ErrInvalidArgument) {
		t.Fatal(err)
	}
	if po, err := p.GetPurchaseOrder(ctx, f.poID); err != nil || po.Items[0].MaxQty != 110 || po.Items[1].MaxQty != 100 {
		t.Fatalf("limits = %+v %v", po, err)
	}
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[1], Qty: 101}); !errors.Is(err, ErrConflict) {
		t.Fatalf("item limit 0%%: %v", err)
	}
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 110.1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("company limit 10%%: %v", err)
	}
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 110}); err != nil {
		t.Fatal(err)
	}
}

// repeatedItemPO is an order with one item on two lines: 10 at 5 and 4 at 7.
func repeatedItemPO(t *testing.T, p *Procurement, ctx context.Context) (p3Fixture, [2]int) {
	t.Helper()
	f := p3PO(t, p, ctx, [2]float64{10, 5})
	lines := []models.PoLine{{ItemID: f.items[0], Qty: 10, Price: 5}, {ItemID: f.items[0], Qty: 4, Price: 7}}
	if _, err := p.UpdatePurchaseOrder(ctx, f.poID, nil, nil, nil, nil, nil, nil, &lines, nil, "t"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.pool.Exec(ctx, `UPDATE purchase_orders SET status = 'Approved' WHERE id = $1`, f.poID); err != nil {
		t.Fatal(err)
	}
	po, err := p.GetPurchaseOrder(ctx, f.poID)
	if err != nil || len(po.Items) != 2 {
		t.Fatalf("%+v %v", po, err)
	}
	return f, [2]int{po.Items[0].ID, po.Items[1].ID}
}

func TestRepeatedItemIsReceivedOnOneLine(t *testing.T) {
	p, ctx := testProcurement(t)
	f, ids := repeatedItemPO(t, p, ctx)
	item := f.items[0]
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: item, Qty: 4}); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "choose which line") {
		t.Fatalf("no line chosen: %v", err)
	}
	if _, err := receive(p, ctx, f, "Draft", models.GrnLine{ItemID: item, Qty: 4}); err != nil {
		t.Fatalf("a draft can wait: %v", err)
	}
	g, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: item, Qty: 4, PoLineID: &ids[1]})
	if err != nil {
		t.Fatal(err)
	}
	if s := readReceiptState(t, p, ctx, f); s.qty[0] != 0 || s.qty[1] != 4 || s.spent != 28 || s.status != "Partially Received" {
		t.Fatalf("second line only: %+v", s)
	}
	// One line left open: nothing to choose.
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: item, Qty: 10}); err != nil {
		t.Fatal(err)
	}
	if s := readReceiptState(t, p, ctx, f); s.qty[0] != 10 || s.status != "Received" || s.committed != 0 {
		t.Fatalf("all in: %+v", s)
	}
	undoPosting(t, p, ctx, g.ID)
	if s := readReceiptState(t, p, ctx, f); s.qty[0] != 10 || s.qty[1] != 0 || s.spent != 50 {
		t.Fatalf("reversed second line: %+v", s)
	}

	// A receipt posted before lines were named counted on both lines; undoing
	// it takes it off both.
	old, _ := repeatedItemPO(t, p, ctx)
	var id string
	if err := p.pool.QueryRow(ctx, `
		INSERT INTO grns (po_id, vendor_id, status, received_date, budget_recognized, recognized_amount, received_qty_applied)
		VALUES ($1, $2, 'Posted', CURRENT_DATE, TRUE, 15, TRUE) RETURNING id::text`, old.poID, old.vendorID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO grn_lines (grn_id, item_id, qty, unit_price) SELECT id, '` + old.items[0] + `', 3, 5 FROM grns WHERE id = $1`,
		`UPDATE po_lines SET received_qty = 3 WHERE po_id = (SELECT po_id FROM grns WHERE id = $1)`,
	} {
		if _, err := p.pool.Exec(ctx, q, id); err != nil {
			t.Fatal(err)
		}
	}
	undoPosting(t, p, ctx, id)
	if s := readReceiptState(t, p, ctx, old); s.qty[0] != 0 || s.qty[1] != 0 {
		t.Fatalf("old receipt reversed: %+v", s)
	}
}

func TestReceiptWithNoLinesTakesWhatIsOpen(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{10, 10}, [2]float64{5, 0})
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 4}); err != nil {
		t.Fatal(err)
	}
	g, err := receive(p, ctx, f, "Posted")
	if err != nil || len(g.Lines) != 2 || g.Lines[0].Qty != 6 || g.Lines[1].Qty != 5 {
		t.Fatalf("rest = %+v %v", g, err)
	}
	if s := readReceiptState(t, p, ctx, f); s.qty[0] != 10 || s.qty[1] != 5 || s.status != "Received" || s.spent != 100 {
		t.Fatalf("all in: %+v", s)
	}
	if _, err := receive(p, ctx, f, "Posted"); !errors.Is(err, ErrConflict) {
		t.Fatalf("nothing left: %v", err)
	}
}

// A free line moves no money, but its quantity still counts and reverses.
func TestFreeLineQuantityCounts(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{2, 50}, [2]float64{5, 0})
	g, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[1], Qty: 5})
	if err != nil {
		t.Fatal(err)
	}
	if s := readReceiptState(t, p, ctx, f); s.qty[1] != 5 || s.spent != 0 {
		t.Fatalf("free line in: %+v", s)
	}
	if _, err := receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[1], Qty: 1}); !errors.Is(err, ErrConflict) {
		t.Fatalf("free line over: %v", err)
	}
	undoPosting(t, p, ctx, g.ID)
	if s := readReceiptState(t, p, ctx, f); s.qty[1] != 0 {
		t.Fatalf("free line out: %+v", s)
	}
}

func TestReceiptsPostedTogetherStayWithinTheOrder(t *testing.T) {
	p, ctx := testProcurement(t)
	f := p3PO(t, p, ctx, [2]float64{10, 1})
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = receive(p, ctx, f, "Posted", models.GrnLine{ItemID: f.items[0], Qty: 4})
		}()
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		} else if !errors.Is(err, ErrConflict) {
			t.Error(err)
		}
	}
	if s := readReceiptState(t, p, ctx, f); ok != 2 || s.qty[0] != 8 {
		t.Fatalf("%d posted, %+v", ok, s)
	}
}

// Migration 057 on rows written before it, and twice.
func TestReceiptLineMigrationBackfill(t *testing.T) {
	p, ctx := testProcurement(t)
	single := p3PO(t, p, ctx, [2]float64{10, 5})
	twice, _ := repeatedItemPO(t, p, ctx)
	sql, err := os.ReadFile("../../migrations/057_receipt_lines.sql")
	if err != nil {
		t.Fatal(err)
	}
	// In a transaction that rolls back, so other tests keep their columns.
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `ALTER TABLE grn_lines DROP COLUMN po_line_id; ALTER TABLE grns DROP COLUMN received_qty_applied`); err != nil {
		t.Fatal(err)
	}
	add := func(f p3Fixture, recognised float64) (id string) {
		t.Helper()
		if err := tx.QueryRow(ctx, `INSERT INTO grns (po_id, vendor_id, status, received_date, budget_recognized, recognized_amount)
			VALUES ($1, $2, 'Posted', CURRENT_DATE, TRUE, $3) RETURNING id::text`, f.poID, f.vendorID, recognised).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO grn_lines (grn_id, item_id, qty, unit_price) VALUES ($1, $2, 1, 5)`, id, f.items[0]); err != nil {
			t.Fatal(err)
		}
		return
	}
	a, b, c := add(single, 5), add(twice, 5), add(single, 0)
	for range 2 {
		if _, err := tx.Exec(ctx, string(sql)); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []struct {
		id            string
		line, applied bool
	}{{a, true, true}, {b, false, true}, {c, true, false}} {
		var line, applied bool
		if err := tx.QueryRow(ctx, `SELECT gl.po_line_id IS NOT NULL, g.received_qty_applied FROM grns g JOIN grn_lines gl ON gl.grn_id = g.id WHERE g.id = $1`, want.id).
			Scan(&line, &applied); err != nil || line != want.line || applied != want.applied {
			t.Errorf("%+v: line=%v applied=%v %v", want, line, applied, err)
		}
	}
}

// undoPosting takes a posted receipt off its order and budget with the same
// step Reverse receipt uses, and leaves it a draft so a test may post it
// again. Posted receipts can no longer be un-posted or deleted, but the
// arithmetic these tests check is that undo step's.
func undoPosting(t *testing.T, p *Procurement, ctx context.Context, id string) {
	t.Helper()
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	var po *string
	if err := tx.QueryRow(ctx, `SELECT po_id::text FROM grns WHERE id = $1`, id).Scan(&po); err != nil {
		t.Fatal(err)
	}
	if err := p.recognizePOSpendOnReceipt(ctx, tx, &models.Grn{ID: id, PoID: po, Status: GrnReversed}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE grns SET status = 'Draft' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

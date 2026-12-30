package events

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

const (
	// TypeReturnPosted says goods went back to the supplier: warehouse takes the
	// stock out, finance reverses the receipt's accrual for the same value.
	TypeReturnPosted = "procurement.return.posted"
	// TypeClaimNoteRaised asks the supplier to credit an invoice already booked
	// for goods that were returned. Finance books it as an AP credit note.
	TypeClaimNoteRaised = "procurement.claim_note.raised"
)

// ReturnPostedLine is one returned line. The names follow grn.posted's lines.
type ReturnPostedLine struct {
	FinanceItemID string
	SKU, UOM      string
	Qty           float64
	UnitPrice     float64
	PoLineID      int
	Reason        string
}

// ReturnPosted is the payload of procurement.return.posted. Value and
// InventoryValue are decimal strings: the value of the returned lines at the
// receipt's cost, and its stockable part, split as grn.posted splits it, so the
// reversal mirrors the accrual.
type ReturnPosted struct {
	ReturnID, ReturnNo, GrnID, PoID, VendorID string
	// Outcome is "replace" or "close".
	Outcome                  string
	Value, InventoryValue    string
	Currency, Dept, Quantity string
	Lines                    []ReturnPostedLine
	// Kind is "receipt_reversal" when a posted service receipt was reversed
	// rather than goods sent back: finance labels the journal so, and there
	// are no lines, so warehouse has nothing to take out.
	Kind string
	// Reason is why the receipt was reversed (receipt reversals only).
	Reason string
}

// ReturnKindReceiptReversal marks a return.posted that reverses a whole
// service receipt.
const ReturnKindReceiptReversal = "receipt_reversal"

// BuildReturnPosted builds the envelope; the partition key is the return id.
func BuildReturnPosted(r ReturnPosted) (key string, payload []byte, err error) {
	data := map[string]any{
		"return_id": r.ReturnID, "return_no": r.ReturnNo, "grn_id": r.GrnID, "po_id": r.PoID,
		"vendor_id": r.VendorID, "outcome": r.Outcome, "amount": r.Value,
	}
	if r.InventoryValue != "" {
		data["inventory_value"] = r.InventoryValue
	}
	if r.Kind != "" {
		data["kind"] = r.Kind
	}
	if r.Reason != "" {
		data["reason"] = r.Reason
	}
	if r.Currency != "" {
		data["currency"] = r.Currency
	}
	if r.Dept != "" {
		data["dept"] = r.Dept
		data["costCenter"] = r.Dept
	}
	if r.Quantity != "" {
		data["quantity"] = r.Quantity
		// Base-unit quantity, as on grn.posted: finance matches on it.
		data["base_quantity"] = r.Quantity
		if u := commonUnit(r.Lines); u != "" {
			data["uom"] = u
		}
	}
	raw := make([]map[string]any, 0, len(r.Lines))
	for _, l := range r.Lines {
		uom := l.UOM
		if uom == "" {
			uom = "ea"
		}
		line := map[string]any{"sku": l.SKU, "qty": l.Qty, "base_qty": l.Qty, "uom": uom, "reason": l.Reason}
		if l.FinanceItemID != "" {
			line["finance_item_id"] = l.FinanceItemID
		}
		if l.UnitPrice > 0 {
			line["unit_price"] = l.UnitPrice
		}
		if l.PoLineID > 0 {
			line["po_line_id"] = l.PoLineID
		}
		raw = append(raw, line)
	}
	data["lines"] = raw
	return marshalEnvelope(TypeReturnPosted, r.ReturnID, data)
}

// ClaimNoteRaised is the payload of procurement.claim_note.raised. Amount is
// the gross credit asked for; finance splits the VAT share in the proportion
// its own booking of the invoice carried it.
type ClaimNoteRaised struct {
	ClaimRef, ReturnNo, InvoiceRef, VendorRef, PartyID, PoRef string
	Amount, Currency, Quantity, Reason                        string
}

// BuildClaimNoteRaised builds the envelope; the partition key is the claim's
// own number, which is also the reference finance books the credit note under,
// so a redelivery cannot book it twice.
func BuildClaimNoteRaised(c ClaimNoteRaised) (key string, payload []byte, err error) {
	data := map[string]any{
		"claimRef": c.ClaimRef, "invoiceRef": c.InvoiceRef, "vendorRef": c.VendorRef,
		"amount": c.Amount, "currency": c.Currency,
	}
	for k, v := range map[string]string{"returnNo": c.ReturnNo, "partyId": c.PartyID, "poRef": c.PoRef, "quantity": c.Quantity, "reason": c.Reason} {
		if v != "" {
			data[k] = v
		}
	}
	return marshalEnvelope(TypeClaimNoteRaised, c.ClaimRef, data)
}

func marshalEnvelope(eventType, key string, data map[string]any) (string, []byte, error) {
	body, err := json.Marshal(platformEvent{
		ID: uuid.NewString(), Type: eventType, Time: time.Now().UTC().Format(time.RFC3339Nano),
		Source: Source, SpecVersion: SpecVersion, Data: data,
	})
	if err != nil {
		return "", nil, err
	}
	return key, body, nil
}

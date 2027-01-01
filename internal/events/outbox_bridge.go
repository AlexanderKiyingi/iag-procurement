package events

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/outbox"
)

// BuildRequisitionOutcome constructs the CloudEvents envelope for a requisition
// approval/rejection and returns the Kafka partition key plus the marshaled
// payload. The repo uses it to enqueue the event transactionally with the
// status change, so the wire shape stays identical to the legacy direct emit.
func BuildRequisitionOutcome(eventType, requisitionID, pmRequisitionID, workspaceOwnerUserID, actor, budgetID string) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	data := map[string]any{
		"requisitionId": requisitionID, // procurement-side ID
		"budgetId":      budgetID,
	}
	// PM keys off its own local int, so surface it as requisitionId and keep
	// the procurement id under procurementRequisitionId for traceability.
	if pmRequisitionID != "" {
		data["requisitionId"] = pmRequisitionID
		data["procurementRequisitionId"] = requisitionID
	}
	if workspaceOwnerUserID != "" {
		data["workspaceOwnerUserId"] = workspaceOwnerUserID
	}
	switch eventType {
	case TypeRequisitionApproved:
		data["approvedBy"] = actor
		data["approvedAt"] = now
	case TypeRequisitionRejected:
		data["rejectedBy"] = actor
		data["rejectedAt"] = now
	}
	evt := platformEvent{
		ID:          uuid.NewString(),
		Type:        eventType,
		Time:        now,
		Source:      Source,
		SpecVersion: SpecVersion,
		Data:        data,
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return "", nil, err
	}
	key = requisitionID
	if pmRequisitionID != "" {
		key = pmRequisitionID
	}
	return key, body, nil
}

// InvoiceReceived is the payload of procurement.invoice.received.
//
// Since decision D5 it is emitted when the invoice is approved (three-way
// match cleared), not when it is created. Amounts are decimal strings; empty
// optional fields are omitted from the wire.
type InvoiceReceived struct {
	// DocumentRef is the invoice number (or the invoice id when it has none);
	// VendorRef is the procurement vendor id. Finance's payment writeback
	// (finance.payment.made) echoes both, and procurement matches on them.
	DocumentRef, VendorRef string
	// PartyID is the vendor's shared party key, when linked.
	PartyID          string
	Amount, Currency string
	PoRef            string
	DueDate          *time.Time
	// DueDateGiven is false when DueDate is only the invoice date standing in
	// for one nobody gave; finance then works it out from the supplier's terms,
	// counting from InvoiceDate.
	DueDateGiven bool
	InvoiceDate  *time.Time
	// Dept is the cost centre (requisition dept, else budget dept). Sent as
	// both dept and costCenter.
	Dept string
	// VatAmount / TaxCode split input VAT; Quantity feeds finance's qty match.
	VatAmount, TaxCode, Quantity string
	// EfrisNumber is the supplier's EFRIS fiscal document number; finance keeps
	// it on the payable. Older finance versions ignore the field.
	EfrisNumber string
}

// BuildInvoiceReceived constructs the CloudEvents envelope for a vendor invoice
// (consumed by iag-finance to open an AP item) and returns the partition key
// plus marshaled payload. The repo enqueues it in the invoice-approval tx, so
// the AP notification can never be lost to a post-commit crash.
func BuildInvoiceReceived(in InvoiceReceived) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	data := map[string]any{
		"documentRef": in.DocumentRef,
		"vendorRef":   in.VendorRef,
		"amount":      in.Amount,
		"currency":    in.Currency,
		"description": "Procurement vendor invoice",
	}
	if in.DueDate != nil {
		data["dueDate"] = in.DueDate.Format("2006-01-02")
		data["dueDateGiven"] = in.DueDateGiven
	}
	if in.InvoiceDate != nil {
		data["invoiceDate"] = in.InvoiceDate.Format("2006-01-02")
	}
	// poRef lets iag-finance clear any goods-received (GR/IR) accrual booked for
	// this PO when the invoice arrives, instead of double-booking the expense.
	if in.PoRef != "" {
		data["poRef"] = in.PoRef
	}
	if in.PartyID != "" {
		data["partyId"] = in.PartyID
	}
	if in.Dept != "" {
		data["dept"] = in.Dept
		data["costCenter"] = in.Dept
	}
	if in.VatAmount != "" {
		data["vatAmount"] = in.VatAmount
	}
	if in.TaxCode != "" {
		data["taxCode"] = in.TaxCode
	}
	if in.Quantity != "" {
		data["quantity"] = in.Quantity
		// Finance matches on base_quantity, the quantity in the item's base
		// unit. Procurement stores and sums quantities in the base unit, so it
		// is the same figure; it is named so the unit is never guessed.
		data["base_quantity"] = in.Quantity
	}
	if in.EfrisNumber != "" {
		data["efrisNumber"] = in.EfrisNumber
	}
	evt := platformEvent{
		ID:          uuid.NewString(),
		Type:        TypeInvoiceReceived,
		Time:        now,
		Source:      Source,
		SpecVersion: SpecVersion,
		Data:        data,
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return "", nil, err
	}
	return in.DocumentRef, body, nil
}

// GrnPosted is the payload of procurement.grn.posted.
//
// Lines and Quantity describe what THIS receipt brought in (the GRN's own
// lines), not the PO's ordered quantities: warehouse drafts an intake from the
// lines and finance matches quantity against the invoice, so sending the PO
// quantity over-received every partial delivery.
type GrnPosted struct {
	GrnID, PoID, VendorID, ReceivedBy string
	// ReceivedValue / InventoryValue are decimal strings ("" when unpriced).
	ReceivedValue, InventoryValue string
	// Currency is the PO's currency (base when the PO names none). Finance
	// defaulted to UGX when it was missing, booking USD receipts as shillings.
	Currency string
	// FXRateToBase is what one unit of Currency is worth, a decimal string, or ""
	// when no rate is known. Warehouse values stock in the base currency with it.
	FXRateToBase string
	// Dept is the cost centre the spend belongs to (the requisition's dept, else
	// the budget's). Sent as both dept and costCenter.
	Dept string
	// Quantity is the total received quantity on this GRN, as a decimal string.
	Quantity string
	Lines    []GrnPostedLine
	// Services are the accepted service lines. They are in the amount and the
	// quantity but never in Lines, which warehouse takes into stock.
	Services []GrnPostedService
}

// BuildGrnPosted constructs the CloudEvents envelope for a posted goods receipt
// (consumed by iag-warehouse to draft an intake, and by iag-finance to accrue
// GR/IR) and returns the partition key plus marshaled payload. The repo
// enqueues it in the GRN-write tx. Existing keys (grn_id, po_id, vendor_id,
// received_by, amount, inventory_value, lines[].sku/qty/uom/unit_price) keep
// their names.
func BuildGrnPosted(g GrnPosted) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	data := map[string]any{
		"grn_id":      g.GrnID,
		"po_id":       g.PoID,
		"vendor_id":   g.VendorID,
		"received_by": g.ReceivedBy,
	}
	// amount is the monetary value of the received lines (qty × unit price), so
	// iag-finance can book the GR/IR accrual at goods receipt rather than
	// waiting for the invoice. This is the ONLY accounting event for a receipt
	// against a purchase order: the warehouse movement for the same goods stands
	// down (see iag-finance SourceDocProcurementGRN), because both booking it
	// credited GR/IR twice for one delivery.
	if g.ReceivedValue != "" {
		data["amount"] = g.ReceivedValue
	}
	// inventory_value is the stockable portion of amount, which finance
	// capitalises; the remainder is period expense. Only procurement can split
	// it, because only procurement owns the item master.
	if g.InventoryValue != "" {
		data["inventory_value"] = g.InventoryValue
	}
	if g.Currency != "" {
		data["currency"] = g.Currency
	}
	if g.FXRateToBase != "" {
		data["fx_rate_to_base"] = json.Number(g.FXRateToBase)
	}
	if g.Dept != "" {
		data["dept"] = g.Dept
		data["costCenter"] = g.Dept
	}
	if g.Quantity != "" {
		data["quantity"] = g.Quantity
		// Quantity is summed from stored line quantities, which are in the
		// item's base unit; finance matches on base_quantity (see invoice).
		data["base_quantity"] = g.Quantity
		if u := commonUnit(g.Lines); u != "" {
			data["uom"] = u
		}
	}
	if len(g.Lines) > 0 {
		raw := make([]map[string]any, 0, len(g.Lines))
		for _, l := range g.Lines {
			uom := l.UOM
			if uom == "" {
				uom = "ea"
			}
			line := map[string]any{"sku": l.SKU, "qty": l.Qty, "base_qty": l.Qty, "uom": uom}
			if l.FinanceItemID != "" {
				line["finance_item_id"] = l.FinanceItemID
			}
			if l.UnitPrice > 0 {
				line["unit_price"] = l.UnitPrice
			}
			if l.PoLineID > 0 {
				line["po_line_id"] = l.PoLineID
			}
			if l.Stockable != nil {
				line["stockable"] = *l.Stockable
			}
			raw = append(raw, line)
		}
		data["lines"] = raw
	}
	if len(g.Services) > 0 {
		data["services"] = g.Services
	}
	evt := platformEvent{
		ID:          uuid.NewString(),
		Type:        TypeGrnPosted,
		Time:        now,
		Source:      Source,
		SpecVersion: SpecVersion,
		Data:        data,
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return "", nil, err
	}
	return g.GrnID, body, nil
}

// BuildPurchaseRequisitionOutcome constructs the PM material-request outcome
// (procurement.purchase_requisition.approved/.rejected). PM's consumer reads
// workspaceOwnerUserId and purchaseRequisitionId (its own "PR-…" id) and
// dead-letters the event without them, so the caller only emits it when both
// are known.
func BuildPurchaseRequisitionOutcome(eventType, procurementReqID, pmPurchaseReqID, workspaceOwnerUserID, actor, budgetID string) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	data := map[string]any{
		"purchaseRequisitionId":    pmPurchaseReqID,
		"procurementRequisitionId": procurementReqID,
		"workspaceOwnerUserId":     workspaceOwnerUserID,
		"budgetId":                 budgetID,
	}
	switch eventType {
	case TypePurchaseRequisitionApproved:
		data["approvedBy"] = actor
		data["approvedAt"] = now
	case TypePurchaseRequisitionRejected:
		data["rejectedBy"] = actor
		data["rejectedAt"] = now
	}
	evt := platformEvent{
		ID:          uuid.NewString(),
		Type:        eventType,
		Time:        now,
		Source:      Source,
		SpecVersion: SpecVersion,
		Data:        data,
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return "", nil, err
	}
	return pmPurchaseReqID, body, nil
}

// BuildGovernanceRequisitionOutcome constructs
// procurement.governance_requisition.approved/.rejected for a requisition
// imported from contract-management (contracts.requisition.approved). The
// partition key is the governance ref. reason is the rejection note ("" on
// approval or when none was given).
func BuildGovernanceRequisitionOutcome(eventType, requisitionRef, procurementReqID, procurementDocNo, actor, reason, budgetID string) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	data := map[string]any{
		"requisitionRef":           requisitionRef,
		"procurementRequisitionId": procurementReqID,
		"procurementDocNo":         procurementDocNo,
		"reason":                   reason,
		"budgetId":                 budgetID,
	}
	switch eventType {
	case TypeGovernanceRequisitionApproved:
		data["approvedBy"] = actor
		data["approvedAt"] = now
	case TypeGovernanceRequisitionRejected:
		data["rejectedBy"] = actor
		data["rejectedAt"] = now
	}
	evt := platformEvent{
		ID:          uuid.NewString(),
		Type:        eventType,
		Time:        now,
		Source:      Source,
		SpecVersion: SpecVersion,
		Data:        data,
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return "", nil, err
	}
	return requisitionRef, body, nil
}

// BuildBudgetOvercommitted flags an envelope whose allocation is now below its
// reservations (pre-committed + committed + spent). Visibility only: nothing
// already reserved is released.
func BuildBudgetOvercommitted(s BudgetCommitmentSnapshot, shortfall decimal.Decimal) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	fmtAmt := func(v decimal.Decimal) string { return v.StringFixed(2) }
	data := map[string]any{
		"budgetId":     s.BudgetID,
		"code":         s.Code,
		"period":       s.Period,
		"dept":         s.Dept,
		"accountCode":  s.AccountCode,
		"entityId":     s.EntityID,
		"allocated":    fmtAmt(s.Allocated),
		"preCommitted": fmtAmt(s.PreCommitted),
		"committed":    fmtAmt(s.Committed),
		"spent":        fmtAmt(s.Spent),
		"shortfall":    fmtAmt(shortfall),
	}
	evt := platformEvent{
		ID:          uuid.NewString(),
		Type:        TypeBudgetOvercommitted,
		Time:        now,
		Source:      Source,
		SpecVersion: SpecVersion,
		Data:        data,
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return "", nil, err
	}
	return s.BudgetID, body, nil
}

// VendorUpsert carries the vendor master fields propagated across the
// SCM ⇄ procurement ⇄ finance mesh. party_id is the canonical shared key.
type VendorUpsert struct {
	PartyID  string
	Code     string
	Name     string
	Category string
	Email    string
	Phone    string
	Country  string
	Currency string
	Status   string
	// Tax is added to the event when set (supplier compliance, migration 063).
	// Left nil, the keys are absent, so a receiver never reads "no tax number"
	// from an event that simply did not carry one.
	Tax *VendorTax
}

// VendorTax is a supplier's tax identity as procurement holds it.
type VendorTax struct {
	TIN               string
	LegalName         string
	VATRegistered     bool
	WithholdingExempt bool
}

// BuildVendorUpserted constructs the CloudEvents envelope for party.vendor.upserted
// and returns the partition key (party_id) plus the marshaled payload. The repo
// enqueues it in the vendor-write tx so the master change can never be lost to a
// post-commit crash. Consumers upsert their local party master keyed on party_id
// and MUST NOT re-emit (the mesh's loop-prevention rule).
func BuildVendorUpserted(v VendorUpsert) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	status := v.Status
	if status == "" {
		status = "Active"
	}
	data := map[string]any{
		"party_id":      v.PartyID,
		"code":          v.Code,
		"name":          v.Name,
		"category":      v.Category,
		"email":         v.Email,
		"phone":         v.Phone,
		"country":       v.Country,
		"currency":      v.Currency,
		"status":        status,
		"supplier_type": "vendor",
		"source":        Source,
	}
	if v.Tax != nil {
		data["tin"] = v.Tax.TIN
		data["legal_name"] = v.Tax.LegalName
		data["vat_registered"] = v.Tax.VATRegistered
		data["withholding_exempt"] = v.Tax.WithholdingExempt
	}
	evt := platformEvent{
		ID:          uuid.NewString(),
		Type:        TypeVendorUpserted,
		Time:        now,
		Source:      Source,
		SpecVersion: SpecVersion,
		Data:        data,
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return "", nil, err
	}
	key = v.PartyID
	if key == "" {
		key = v.Code
	}
	return key, body, nil
}

// BuildBudgetCommitmentChanged snapshots a procurement budget envelope for
// finance (read model). Amounts are decimal strings.
// BudgetCommitmentSnapshot is an envelope's balances for
// procurement.budget.commitment_changed. AccountCode / EntityID are parsed from
// FIN:… codes (” for legacy envelopes); CarriedIn is the period-close
// carry-forward included in Allocated; Closed marks a closed period.
//
// Amounts are decimals scanned straight from the NUMERIC columns and rendered
// with two decimals, the same wire format the float64 version produced.
type BudgetCommitmentSnapshot struct {
	BudgetID, Code, Period, Dept, AccountCode, EntityID  string
	Allocated, PreCommitted, Committed, Spent, Remaining decimal.Decimal
	CarriedIn                                            decimal.Decimal
	Closed                                               bool
}

func BuildBudgetCommitmentChanged(s BudgetCommitmentSnapshot) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	fmtAmt := func(v decimal.Decimal) string { return v.StringFixed(2) }
	budgetID := s.BudgetID
	data := map[string]any{
		"budgetId":     s.BudgetID,
		"code":         s.Code,
		"period":       s.Period,
		"dept":         s.Dept,
		"accountCode":  s.AccountCode,
		"entityId":     s.EntityID,
		"allocated":    fmtAmt(s.Allocated),
		"preCommitted": fmtAmt(s.PreCommitted),
		"committed":    fmtAmt(s.Committed),
		"spent":        fmtAmt(s.Spent),
		"remaining":    fmtAmt(s.Remaining),
		"carriedIn":    fmtAmt(s.CarriedIn),
		"closed":       s.Closed,
	}
	evt := platformEvent{
		ID:          uuid.NewString(),
		Type:        TypeBudgetCommitmentChanged,
		Time:        now,
		Source:      Source,
		SpecVersion: SpecVersion,
		Data:        data,
	}
	body, err := json.Marshal(evt)
	if err != nil {
		return "", nil, err
	}
	return budgetID, body, nil
}

// DispatchOutbox writes a persisted outbox row to Kafka. It implements
// outbox.Dispatcher for the background publisher. A disabled publisher returns
// nil (treated as delivered) so rows aren't retried forever in local/test runs.
func (p *Publisher) DispatchOutbox(ctx context.Context, row outbox.Row) error {
	if !p.Enabled() {
		return nil
	}
	// No Topic here. p.writer is constructed with Topic: TopicCommercial
	// (publisher.go), and kafka-go rejects a Message that sets Topic when the
	// Writer already carries one - "Topic must not be specified for both Writer
	// and Message". That error is returned before anything reaches the broker,
	// so every publish failed while the connection itself was fine.
	return p.writer.WriteMessages(ctx, kafka.Message{
		Key:   []byte(row.EventKey),
		Value: row.Payload,
		Headers: []kafka.Header{
			{Key: "ce-type", Value: []byte(row.EventType)},
			{Key: "ce-source", Value: []byte(Source)},
		},
	})
}

// unitLine is anything with a line unit.
type unitLine interface{ unit() string }

func (l GrnPostedLine) unit() string    { return l.UOM }
func (l ReturnPostedLine) unit() string { return l.UOM }

// commonUnit is the catalogue code of the unit every line shares, or "" when
// the lines differ or have none (a total in mixed units has no unit).
func commonUnit[T unitLine](lines []T) string {
	out := ""
	for _, l := range lines {
		u := strings.TrimSpace(l.unit())
		if u == "" {
			return ""
		}
		if c, ok := uom.Default().Canonical(u); ok {
			u = c
		}
		if out != "" && out != u {
			return ""
		}
		out = u
	}
	return out
}

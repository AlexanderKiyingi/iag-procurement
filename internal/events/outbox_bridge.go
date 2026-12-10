package events

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/segmentio/kafka-go"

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

// BuildInvoiceReceived constructs the CloudEvents envelope for a vendor invoice
// (consumed by iag-finance to open an AP item) and returns the partition key
// plus marshaled payload. The repo enqueues it in the invoice-insert tx, so the
// AP notification can never be lost to a post-commit crash. The wire shape is
// identical to the legacy direct emit.
func BuildInvoiceReceived(documentRef, vendorRef, amount, currency, poRef string, dueDate *time.Time) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	data := map[string]any{
		"documentRef": documentRef,
		"vendorRef":   vendorRef,
		"amount":      amount,
		"currency":    currency,
		"description": "Procurement vendor invoice",
	}
	if dueDate != nil {
		data["dueDate"] = dueDate.Format("2006-01-02")
	}
	// poRef lets iag-finance clear any goods-received (GR/IR) accrual booked for
	// this PO when the invoice arrives, instead of double-booking the expense.
	if poRef != "" {
		data["poRef"] = poRef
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
	return documentRef, body, nil
}

// BuildGrnPosted constructs the CloudEvents envelope for a posted goods receipt
// (consumed by iag-warehouse to draft an intake) and returns the partition key
// plus marshaled payload. The repo enqueues it in the GRN-write tx. The wire
// shape is identical to the legacy direct emit.
func BuildGrnPosted(grnID, poID, vendorID, receivedBy, receivedValue, inventoryValue string, lines []GrnPostedLine) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	data := map[string]any{
		"grn_id":      grnID,
		"po_id":       poID,
		"vendor_id":   vendorID,
		"received_by": receivedBy,
	}
	// amount is the monetary value of the received lines (qty × unit price), so
	// iag-finance can book the GR/IR accrual at goods receipt rather than
	// waiting for the invoice. This is the ONLY accounting event for a receipt
	// against a purchase order: the warehouse movement for the same goods stands
	// down (see iag-finance SourceDocProcurementGRN), because both booking it
	// credited GR/IR twice for one delivery.
	if receivedValue != "" {
		data["amount"] = receivedValue
	}
	// inventory_value is the stockable portion of amount, which finance
	// capitalises; the remainder is period expense. Only procurement can split
	// it, because only procurement owns the item master.
	if inventoryValue != "" {
		data["inventory_value"] = inventoryValue
	}
	if len(lines) > 0 {
		raw := make([]map[string]any, 0, len(lines))
		for _, l := range lines {
			uom := l.UOM
			if uom == "" {
				uom = "ea"
			}
			line := map[string]any{"sku": l.SKU, "qty": l.Qty, "uom": uom}
			if l.UnitPrice > 0 {
				line["unit_price"] = l.UnitPrice
			}
			raw = append(raw, line)
		}
		data["lines"] = raw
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
	return grnID, body, nil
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
type BudgetCommitmentSnapshot struct {
	BudgetID, Code, Period, Dept, AccountCode, EntityID  string
	Allocated, PreCommitted, Committed, Spent, Remaining float64
	CarriedIn                                            float64
	Closed                                               bool
}

func BuildBudgetCommitmentChanged(s BudgetCommitmentSnapshot) (key string, payload []byte, err error) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	fmtAmt := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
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

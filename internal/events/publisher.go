package events

import (
	"github.com/segmentio/kafka-go"
)

const (
	// SpecVersion mirrors the IAG event envelope version used across services.
	SpecVersion = "1.0"
	// Source is the CloudEvents source identifier for procurement-emitted events.
	Source = "iag.procurement"

	// TopicCommercial is the cross-domain bus topic procurement publishes to.
	TopicCommercial = "iag.commercial"

	// Event types procurement emits on iag.commercial.
	TypeRequisitionApproved = "procurement.requisition.approved"
	TypeRequisitionRejected = "procurement.requisition.rejected"
	// The Project Manager *material* request outcome. PM keys these on its own
	// purchaseRequisitionId ("PR-2026-0001"), which is a different id space
	// from the cash requisition events above.
	TypePurchaseRequisitionApproved = "procurement.purchase_requisition.approved"
	TypePurchaseRequisitionRejected = "procurement.purchase_requisition.rejected"
	// The contract-management governance requisition outcome, keyed on the
	// governance requisition ref procurement imported it under.
	TypeGovernanceRequisitionApproved = "procurement.governance_requisition.approved"
	TypeGovernanceRequisitionRejected = "procurement.governance_requisition.rejected"
	// TypeBudgetOvercommitted flags an envelope whose allocation fell below
	// what is already reserved against it (finance cut the plan line).
	TypeBudgetOvercommitted = "procurement.budget.overcommitted"
	TypeInvoiceReceived     = "procurement.invoice.received"
	TypeGrnPosted           = "procurement.grn.posted"
	// TypeBudgetCommitmentChanged is a snapshot of a procurement envelope's
	// three-stage balances for finance reporting (not a GL posting).
	TypeBudgetCommitmentChanged = "procurement.budget.commitment_changed"
	// TypeVendorUpserted is the canonical cross-service vendor/supplier master
	// event (party.vendor.upserted). Procurement emits it on local vendor
	// create/update/delete so iag-finance and iag-supply-chain can keep a
	// matching party master keyed on the shared party_id. Local delete is emitted
	// as an upsert with status "Inactive" (soft deactivate), never a hard delete.
	TypeVendorUpserted = "party.vendor.upserted"
)

// platformEvent is the canonical CloudEvents-compatible envelope used by IAG.
// It matches what consumers across the platform deserialize.
type platformEvent struct {
	ID            string         `json:"id"`
	Type          string         `json:"type"`
	Time          string         `json:"time"`
	Source        string         `json:"source"`
	SpecVersion   string         `json:"specversion"`
	CorrelationID string         `json:"correlationId,omitempty"`
	Data          map[string]any `json:"data"`
}

// Publisher is the Kafka-facing side of the procurement event pipeline: it
// drains the transactional outbox to iag.commercial via DispatchOutbox (see
// outbox_bridge.go). Domain events are built by the Build* helpers and enqueued
// in the writing transaction by the repo, so there is no direct, non-atomic
// emit path. A disabled publisher is a safe no-op.
type Publisher struct {
	writer  *kafka.Writer
	enabled bool
}

// PublisherConfig configures a Publisher.
type PublisherConfig struct {
	Brokers []string
	Enabled bool
}

// NewPublisher constructs a Publisher; disabled config returns a no-op.
func NewPublisher(cfg PublisherConfig) *Publisher {
	if !cfg.Enabled || len(cfg.Brokers) == 0 {
		return &Publisher{enabled: false}
	}
	return &Publisher{
		enabled: true,
		writer: &kafka.Writer{
			Addr:         kafka.TCP(cfg.Brokers...),
			Topic:        TopicCommercial,
			Balancer:     &kafka.Hash{},
			RequiredAcks: kafka.RequireAll,
			Transport:    &kafka.Transport{ClientID: Source},
		},
	}
}

// Enabled reports whether publishing is wired.
func (p *Publisher) Enabled() bool { return p != nil && p.enabled }

// Close flushes and closes the underlying writer.
func (p *Publisher) Close() error {
	if p == nil || !p.enabled {
		return nil
	}
	return p.writer.Close()
}

// GrnPostedLine is one PO line included in procurement.grn.posted for warehouse intake.
type GrnPostedLine struct {
	// FinanceItemID is finance's stock item id when the procurement item is
	// linked to one (items.finance_item_id); "" otherwise. Warehouse links its
	// items to the same id, so it can match on it before the SKU.
	FinanceItemID string  `json:"finance_item_id,omitempty"`
	SKU           string  `json:"sku"`
	Qty           float64 `json:"qty"`
	UOM           string  `json:"uom"`
	// UnitPrice is the purchase cost per unit, so warehouse can value the
	// intake for weighted-average costing instead of receiving it unpriced.
	UnitPrice float64 `json:"unit_price"`
	// PoLineID is the order line received, so an order with one item on two
	// lines can be told apart; 0 (left out) for a receipt with no order line.
	PoLineID int `json:"po_line_id,omitempty"`
	// Stockable says which side of the receipt this line's value was put on:
	// true in inventory_value, false in the expense remainder. Warehouse passes
	// it on when the line turns out to be a fixed asset, so finance takes the
	// cost out of the account it really went to. nil when the receipt's value
	// was not worked out from its lines.
	Stockable *bool `json:"stockable,omitempty"`
}

// GrnPostedService is one accepted service line.
type GrnPostedService struct {
	Description  string  `json:"description"`
	Qty          float64 `json:"qty"`
	UnitPrice    float64 `json:"unit_price"`
	PoLineID     int     `json:"po_line_id,omitempty"`
	WorkOrderNum string  `json:"work_order_num,omitempty"`
}

// All procurement domain events (requisition approval/rejection, invoice
// received, GRN posted) are built by the Build* helpers in outbox_bridge.go and
// enqueued transactionally by the repo, then drained here by DispatchOutbox.
// The legacy direct-publish methods were removed so no event can be lost to a
// post-commit crash or a broker outage.

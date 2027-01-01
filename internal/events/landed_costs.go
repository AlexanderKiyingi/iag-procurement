package events

const (
	// TypeLandedCostPosted carries each received line's share of freight, duty
	// and the like. Warehouse adds it to the stock's value and reports what it
	// did; finance books that report, never this.
	TypeLandedCostPosted = "procurement.landed_cost.posted"
	// TypeLandedCostCancelled takes one back out.
	TypeLandedCostCancelled = "procurement.landed_cost.cancelled"
)

// LandedCostShare is one item's share on a goods receipt, a decimal string in
// the event's currency.
type LandedCostShare struct {
	SKU    string `json:"sku"`
	Amount string `json:"amount"`
}

// LandedCostReceipt is the part of a landed cost that falls on one receipt.
type LandedCostReceipt struct {
	GrnID string            `json:"grn_id"`
	Lines []LandedCostShare `json:"lines"`
}

// BuildLandedCostPosted builds the envelope; the partition key is the landed
// cost's id, so its cancellation is never read first.
func BuildLandedCostPosted(id, docNo, currency, total string, receipts []LandedCostReceipt) (key string, payload []byte, err error) {
	return marshalEnvelope(TypeLandedCostPosted, id, map[string]any{
		"landed_cost_id": id, "landed_cost_no": docNo, "currency": currency, "amount": total, "receipts": receipts,
	})
}

// BuildLandedCostCancelled builds the envelope.
func BuildLandedCostCancelled(id, docNo, reason string) (key string, payload []byte, err error) {
	return marshalEnvelope(TypeLandedCostCancelled, id, map[string]any{
		"landed_cost_id": id, "landed_cost_no": docNo, "reason": reason,
	})
}

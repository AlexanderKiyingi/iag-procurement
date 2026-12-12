package handlers

import (
	"time"

	"iag-procurement/backend/internal/repo"
)

// requisitionAssignmentFields are the optional work-assignment fields
// (migration 044) accepted on requisition create and PATCH. Omitted (or null)
// leaves the column unchanged; "" clears it.
type requisitionAssignmentFields struct {
	Buyer         *string `json:"buyer"`
	NextAction    *string `json:"nextAction"`
	NextActionDue *string `json:"nextActionDue"` // YYYY-MM-DD; "" clears
	// PlanItemID links the procurement plan item (migration 045); "" unlinks.
	PlanItemID *string `json:"planItemId"`
	// Lines replaces the line items (migration 046); [] clears them. Priced
	// lines set the total.
	Lines *[]repo.RequisitionLineInput `json:"lines"`
}

// toRepo validates nextActionDue and maps the fields to a repo update.
func (f requisitionAssignmentFields) toRepo() (repo.RequisitionAssignment, error) {
	out := repo.RequisitionAssignment{Buyer: f.Buyer, NextAction: f.NextAction, PlanItemID: f.PlanItemID, Lines: f.Lines}
	if f.NextActionDue != nil {
		due, err := parseOptionalDay("2006-01-02", *f.NextActionDue)
		if err != nil {
			return out, err
		}
		out.NextActionDue = &due
	}
	return out, nil
}

// poPaymentTermsFields are the optional payment terms (migration 044) accepted
// on PO PATCH and on RFQ award. Omitted (or null) leaves the column unchanged;
// "" clears it.
type poPaymentTermsFields struct {
	PaymentTerms  *string `json:"paymentTerms"`
	PaymentMethod *string `json:"paymentMethod"`
}

func (f poPaymentTermsFields) toRepo() repo.POPaymentTerms {
	return repo.POPaymentTerms{Terms: f.PaymentTerms, Method: f.PaymentMethod}
}

// kampala is the platform's business timezone (EAT, UTC+3, no DST). The fixed
// zone is the fallback for images built without zoneinfo.
func kampala() *time.Location {
	if loc, err := time.LoadLocation("Africa/Kampala"); err == nil {
		return loc
	}
	return time.FixedZone("EAT", 3*60*60)
}

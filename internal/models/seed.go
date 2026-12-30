package models

import (
	"encoding/json"

	"github.com/alvor-technologies/iag-platform-go/uom"
)

// JSON field names match procurement-web/lib/types.ts (SeedData).

type Vendor struct {
	ID string `json:"id"`
	// Code is the readable vendor code (V-0001), migration 051.
	Code       string  `json:"code"`
	Name       string  `json:"name"`
	Logo       string  `json:"logo"`
	Category   string  `json:"category"`
	Contact    string  `json:"contact"`
	Email      string  `json:"email"`
	Phone      string  `json:"phone"`
	Country    string  `json:"country"`
	Terms      string  `json:"terms"`
	Rating     float64 `json:"rating"`
	Status     string  `json:"status"`
	TotalSpend float64 `json:"totalSpend"`
	OpenPOs    int     `json:"openPOs"`
	// Migration 033: procurement's quality decision, and quality's advice.
	QualityStatus       string   `json:"qualityStatus"`
	QualityStatusReason string   `json:"qualityStatusReason"`
	QCRecommendation    string   `json:"qcRecommendation"`
	QCAcceptanceRate    *float64 `json:"qcAcceptanceRate,omitempty"`
	QCReasons           []string `json:"qcReasons"`
	QCRecommendedAt     string   `json:"qcRecommendedAt,omitempty"`
}

type Item struct {
	ID              string  `json:"id"`
	SKU             string  `json:"sku"`
	Name            string  `json:"name"`
	Category        string  `json:"category"`
	UOM             string  `json:"uom"`
	Stock           float64 `json:"stock"`
	Reorder         float64 `json:"reorder"`
	LastPrice       float64 `json:"lastPrice"`
	Currency        string  `json:"currency"`
	PreferredVendor string  `json:"preferredVendor"`
	// FinanceItemID links a stock item to finance's item master, which owns
	// stock items; "" for items finance does not hold (services, fees) and
	// for stock items not linked yet. FinanceStatus mirrors its status
	// (draft, active, retired).
	FinanceItemID string `json:"financeItemId,omitempty"`
	FinanceStatus string `json:"financeStatus,omitempty"`
	// OverReceiptPct is how far over the ordered quantity this item may be
	// received; null = the company setting. Set with PUT /items/:id/over-receipt.
	OverReceiptPct *float64 `json:"overReceiptPct,omitempty"`
	// Units are the alternate units finance lists for the item (1 bag = 60 kg;
	// migration 070); PurchaseUnit is the unit to pre-fill on a purchase line.
	Units        []uom.ItemUnit `json:"units,omitempty"`
	PurchaseUnit string         `json:"purchaseUnit,omitempty"`
	// Attrs is a caller-owned extension bag (migration 030). Procurement stores
	// it and hands it back; it never reads it. Raw JSON so this service takes no
	// position on a shape it does not own.
	Attrs json.RawMessage `json:"attrs,omitempty"`
}

type Budget struct {
	ID             string  `json:"id"`
	Code           string  `json:"code"`
	Period         string  `json:"period"`
	Allocated      float64 `json:"allocated"`
	PreCommitted   float64 `json:"preCommitted"`
	Committed      float64 `json:"committed"`
	Spent          float64 `json:"spent"`
	Remaining      float64 `json:"remaining"`
	Dept           string  `json:"dept"`
	PeriodEnd      string  `json:"periodEnd,omitempty"`
	PeriodClosedAt string  `json:"periodClosedAt,omitempty"`
}

// RequisitionLine is one line a requisition asks for (migration 046).
// EstTotal is Qty × EstUnitPrice.
type RequisitionLine struct {
	ID          string  `json:"id"`
	LineNo      int     `json:"lineNo"`
	ItemID      string  `json:"itemId"`
	Description string  `json:"description"`
	Qty         float64 `json:"qty"`
	UOM         string  `json:"uom"`
	// Service marks work rather than goods (migration 067).
	Service      bool    `json:"service,omitempty"`
	EstUnitPrice float64 `json:"estUnitPrice"`
	EstTotal     float64 `json:"estTotal"`
	// Qty, UOM and EstUnitPrice above are in the item's base unit. These keep
	// what was typed (migration 070); absent on lines written before it.
	EnteredQty      *float64 `json:"enteredQty,omitempty"`
	EnteredUOM      string   `json:"enteredUom,omitempty"`
	UOMFactor       float64  `json:"uomFactor,omitempty"`
	EnteredEstPrice *float64 `json:"enteredEstUnitPrice,omitempty"`
}

type Requisition struct {
	ID string `json:"id"`
	// DocNo is the human-facing number (PR-2026-…, PO-…, GRN-…). Empty on
	// legacy rows whose number was lost in migration 027.
	DocNo     string  `json:"docNo"`
	Title     string  `json:"title"`
	Dept      string  `json:"dept"`
	Requester string  `json:"requester"`
	Priority  string  `json:"priority"`
	Status    string  `json:"status"`
	CreatedAt string  `json:"createdAt"`
	NeededBy  string  `json:"neededBy"`
	Total     float64 `json:"total"`
	Currency  string  `json:"currency"`
	BudgetID  string  `json:"budgetId"`
	// PMRequisitionID is the id of the Project Manager request this row was
	// imported from, cash or material. It was stored from the start but never
	// returned, so a caller could not tell which of its own requests a
	// requisition belonged to — which is what an app needs in order to show the
	// approval ladder's verdict next to the request the user raised.
	PMRequisitionID string `json:"pmRequisitionId,omitempty"`
	// Notes is the requester's free text (migration 032).
	Notes string `json:"notes"`
	// Work assignment (migration 044): the buyer working the requisition and
	// their next step. Not an approval, so editable in any status. "" = unset;
	// NextActionDue is YYYY-MM-DD like the other dates.
	Buyer         string `json:"buyer"`
	NextAction    string `json:"nextAction"`
	NextActionDue string `json:"nextActionDue"`
	// PlanItemID is the procurement plan item this request fulfils (migration
	// 045); "" when it is unplanned.
	PlanItemID string `json:"planItemId"`
	// PMProjectID is the Project Management project the request is for, when
	// it came from contract-management with one (migration 048).
	PMProjectID string `json:"pmProjectId,omitempty"`
	// ContractID / ContractNumber / ConvertedToContractAt: the
	// contract-management contract this request was converted into. A
	// converted request is bought against that contract, not ordered here.
	ContractID            string `json:"contractId,omitempty"`
	ContractNumber        string `json:"contractNumber,omitempty"`
	ConvertedToContractAt string `json:"convertedToContractAt,omitempty"`
	// Lines are the requisition's line items (migration 046), in order; empty
	// when it asks for one estimated total.
	Lines []RequisitionLine `json:"lines"`
	// OriginSystem and OriginRef name the request this requisition was raised
	// from in another service — fleet, operations, project manager — and its
	// reference there (migration 016). Stored by every intake consumer, never
	// returned, so the procurement approver could not see that a requisition
	// was fleet request FREQ-123.
	OriginSystem string `json:"originSystem,omitempty"`
	OriginRef    string `json:"originRef,omitempty"`
	// UpstreamApproval records an approval the request already carried in the
	// system it came from (project management, contract-management). It is
	// context only: the requisition still runs procurement's own approval.
	UpstreamApproval *UpstreamApproval `json:"upstreamApproval,omitempty"`
}

// UpstreamApproval is the approval a requisition carried when it was imported.
type UpstreamApproval struct {
	System     string `json:"system"`
	Ref        string `json:"ref"`
	ApprovedBy string `json:"approvedBy,omitempty"`
	ApprovedAt string `json:"approvedAt,omitempty"`
}

type Rfq struct {
	ID string `json:"id"`
	// DocNo is the human-facing number (PR-2026-…, PO-…, GRN-…). Empty on
	// legacy rows whose number was lost in migration 027.
	DocNo          string   `json:"docNo"`
	Title          string   `json:"title"`
	Status         string   `json:"status"`
	DueDate        string   `json:"dueDate"`
	CreatedAt      string   `json:"createdAt"`
	WinnerVendor   *string  `json:"winnerVendor"`
	InvitedVendors []string `json:"invitedVendors"`
	// InvitedVendorIDs is InvitedVendors under the name the tender UI uses.
	InvitedVendorIDs []string `json:"invitedVendorIds"`
	// RequisitionID is the source requisition this RFQ was raised for. Stored
	// since migration 013 but never returned until now.
	RequisitionID string `json:"requisitionId,omitempty"`
	// Migration 042 (full tender). Lines are what is being sourced. Sealed RFQs
	// hide quote prices from buyers until SealedUntil (end of the due date).
	Lines              []RfqLine `json:"lines"`
	Sealed             bool      `json:"sealed"`
	SealedUntil        *string   `json:"sealedUntil"`
	AwardJustification string    `json:"awardJustification,omitempty"`
	AwardedQuoteID     *string   `json:"awardedQuoteId,omitempty"`
}

// RfqLine is one line of an RFQ.
type RfqLine struct {
	ID          string  `json:"id"`
	ItemID      *string `json:"itemId,omitempty"`
	Description string  `json:"description"`
	Qty         float64 `json:"qty"`
	UOM         string  `json:"uom"`
	// Service marks work rather than goods (migration 067).
	Service bool `json:"service,omitempty"`
}

// RfqQuote is a vendor quote against an RFQ, entered by a buyer or submitted
// by the vendor through the portal.
type RfqQuote struct {
	ID string `json:"id"`
	// DocNo is the human-facing number (PR-2026-…, PO-…, GRN-…). Empty on
	// legacy rows whose number was lost in migration 027.
	DocNo    string `json:"docNo"`
	RfqID    string `json:"rfqId"`
	VendorID string `json:"vendorId"`
	// Amount is the sum of unitPrice × qty over the lines (the entered amount
	// on a legacy quote with no lines). Null to buyers while the RFQ is sealed.
	Amount    *float64       `json:"amount"`
	Currency  string         `json:"currency"`
	Notes     string         `json:"notes"`
	CreatedAt string         `json:"createdAt"`
	CreatedBy string         `json:"createdBy"`
	Lines     []RfqQuoteLine `json:"lines"`
	// SealedUntil is set while the prices are hidden (RFQ due date end, UTC).
	SealedUntil *string `json:"sealedUntil"`
	SubmittedBy string  `json:"submittedBy"`
	SubmittedAt string  `json:"submittedAt"`
}

// RfqQuoteLine is a quote's offer for one RFQ line. UnitPrice is null to
// buyers while the RFQ is sealed.
type RfqQuoteLine struct {
	RfqLineID    string   `json:"rfqLineId"`
	UnitPrice    *float64 `json:"unitPrice"`
	Qty          float64  `json:"qty"`
	LeadTimeDays *int     `json:"leadTimeDays,omitempty"`
	// NoBid marks a line the supplier declined (migration 047): no price,
	// qty 0, left out of the amount, evaluation and award.
	NoBid bool `json:"noBid,omitempty"`
}

type PoLine struct {
	// ID names the line, for a receipt to say which one it was received on.
	ID int `json:"id,omitempty"`
	// ItemID is "" on a service line, which Description names (migration 066).
	ItemID      string  `json:"itemId"`
	Description string  `json:"description,omitempty"`
	UOM         string  `json:"uom,omitempty"`
	Qty         float64 `json:"qty"`
	Price       float64 `json:"price"`
	ReceivedQty float64 `json:"receivedQty"`
	// MaxQty is the most that may be received on the line in all: Qty plus the
	// over-receipt percentage. Set on the order list and detail.
	MaxQty float64 `json:"maxQty,omitempty"`
	// Qty and Price are in the item's base unit on an item line; these keep
	// what was typed (migration 070). On input, UOM names the unit Qty and
	// Price are in; blank means the base unit.
	EnteredQty   *float64 `json:"enteredQty,omitempty"`
	EnteredUOM   string   `json:"enteredUom,omitempty"`
	UOMFactor    float64  `json:"uomFactor,omitempty"`
	EnteredPrice *float64 `json:"enteredPrice,omitempty"`
	// WorkOrderNum is the maintenance work order this line is for.
	WorkOrderNum string `json:"workOrderNum,omitempty"`
	// ClosedQty is the part of Qty a return closed: it will not be delivered
	// (migration 060). The line expects Qty - ClosedQty.
	ClosedQty float64 `json:"closedQty,omitempty"`
}

type Po struct {
	ID string `json:"id"`
	// DocNo is the human-facing number (PR-2026-…, PO-…, GRN-…). Empty on
	// legacy rows whose number was lost in migration 027.
	DocNo         string   `json:"docNo"`
	VendorID      string   `json:"vendorId"`
	Title         string   `json:"title"`
	Total         float64  `json:"total"`
	Currency      string   `json:"currency"`
	Status        string   `json:"status"`
	PaymentStatus string   `json:"paymentStatus"`
	CreatedAt     string   `json:"createdAt"`
	ExpectedDate  string   `json:"expectedDate"`
	BudgetID      string   `json:"budgetId"`
	Items         []PoLine `json:"items"`
	// Agreed payment terms and method (migration 044), set on PATCH or carried
	// from the RFQ award. "" = unset.
	PaymentTerms string `json:"paymentTerms"`
	// Where the order is delivered and whom to ask for there (migration 069).
	DeliveryAddress string `json:"deliveryAddress"`
	DeliveryContact string `json:"deliveryContact"`
	DeliveryPhone   string `json:"deliveryPhone"`
	// Issued: the order was given to its supplier at some point, so it can be
	// cancelled but not deleted.
	Issued bool `json:"issued"`
	// Migration 047: the supplier's answer to the order through the portal.
	// AckStatus is "" (no answer yet), "Accepted" or "Declined"; AckNote is
	// the reason given; AckAt is RFC 3339.
	AckStatus     string `json:"ackStatus"`
	AckNote       string `json:"ackNote"`
	AckAt         string `json:"ackAt"`
	PaymentMethod string `json:"paymentMethod"`
	// RequisitionID is the source requisition this PO fulfils. Stored since
	// migration 013 but never returned until now.
	RequisitionID string `json:"requisitionId,omitempty"`
	// ContractID is the supplier contract the PO is ordered against;
	// CMContractID the contract-management contract it falls under (its own,
	// else its supplier contract's). Migration 049.
	ContractID   string `json:"contractId"`
	CMContractID string `json:"cmContractId"`
	// BaseTotal is Total in the base currency, at the PO's frozen FX rate (or
	// the current one when it was never stamped). Null when no rate is known.
	BaseTotal *float64 `json:"baseTotal"`
	// Warnings are findings from the buying rules that did not stop the order:
	// off-contract items, and limits that are not enforced yet. Set on create
	// and award only.
	Warnings []string `json:"warnings,omitempty"`
	// Approval is the tiered approval position (same object as
	// GET /purchase-orders/:id/approval). Omitted where it was not loaded.
	Approval *POApproval `json:"approval,omitempty"`
}

// POSignature is one tier signature on a purchase order.
type POSignature struct {
	Tier int    `json:"tier"`
	By   string `json:"by"`
	At   string `json:"at"`
	Note string `json:"note"`
}

// POApproval is a PO's position in the tiered flow.
type POApproval struct {
	RequiredTiers []int         `json:"requiredTiers"`
	Signed        []POSignature `json:"signed"`
	Complete      bool          `json:"complete"`
}

type Grn struct {
	ID string `json:"id"`
	// DocNo is the human-facing number (PR-2026-…, PO-…, GRN-…). Empty on
	// legacy rows whose number was lost in migration 027.
	DocNo        string    `json:"docNo"`
	PoID         *string   `json:"poId"`
	VendorID     string    `json:"vendorId"`
	ReceivedDate string    `json:"receivedDate"`
	ReceivedBy   string    `json:"receivedBy"`
	Status       string    `json:"status"`
	Lines        []GrnLine `json:"lines,omitempty"`
	// Migration 032. A quality-critical receipt cannot be posted until QC
	// status is Released; the repo enforces that.
	QualityCritical bool   `json:"qualityCritical"`
	QCStatus        string `json:"qcStatus"`
	Warehouse       string `json:"warehouse"`
	Notes           string `json:"notes"`
	// Who accepted the work on service lines, and the days it covers.
	AcceptedBy  string `json:"acceptedBy,omitempty"`
	AcceptedAt  string `json:"acceptedAt,omitempty"`
	ServiceFrom string `json:"serviceFrom,omitempty"`
	ServiceTo   string `json:"serviceTo,omitempty"`
	// A reversed service receipt (migration 076): who, when and why.
	ReversedBy     string `json:"reversedBy,omitempty"`
	ReversedAt     string `json:"reversedAt,omitempty"`
	ReversalReason string `json:"reversalReason,omitempty"`
}

// GrnLine is one received line on a goods receipt; its qty*unitPrice drives
// proportional budget spend recognition.
type GrnLine struct {
	// ID names the received line, for a return to say which one came back.
	ID int `json:"id,omitempty"`
	// PoLineID is the order line received (migration 057). Needed only when the
	// order has the item on more than one open line. Unit price comes from the
	// order line; UnitPrice is used only on a receipt with no order.
	PoLineID *int   `json:"poLineId,omitempty"`
	ItemID   string `json:"itemId"`
	// Description names a service line; it comes from the order line.
	Description string  `json:"description,omitempty"`
	Qty         float64 `json:"qty"`
	UnitPrice   float64 `json:"unitPrice"`
	// UOM is the unit Qty (and UnitPrice) are entered in on input; blank means
	// the item's base unit. Stored Qty is in the base unit (migration 070).
	UOM        string   `json:"uom,omitempty"`
	EnteredQty *float64 `json:"enteredQty,omitempty"`
	// EnteredUOM and UOMFactor are output only: what was typed and its factor.
	EnteredUOM string  `json:"enteredUom,omitempty"`
	UOMFactor  float64 `json:"uomFactor,omitempty"`
}

type Invoice struct {
	ID string `json:"id"`
	// DocNo is the human-facing number (PR-2026-…, PO-…, GRN-…). Empty on
	// legacy rows whose number was lost in migration 027.
	DocNo         string   `json:"docNo"`
	InvoiceNo     *string  `json:"invoiceNo,omitempty"`
	VendorID      string   `json:"vendorId"`
	PoID          *string  `json:"poId"`
	GrnID         *string  `json:"grnId"`
	Amount        float64  `json:"amount"`
	Total         *float64 `json:"total,omitempty"`
	Currency      string   `json:"currency"`
	Status        string   `json:"status"`
	MatchStatus   string   `json:"matchStatus"`
	InvoiceDate   string   `json:"invoiceDate"`
	PaymentDate   string   `json:"paymentDate,omitempty"`
	PaymentMethod string   `json:"paymentMethod,omitempty"`
	// Migration 032. VarianceResolution is the buyer's note explaining a
	// PO/invoice amount difference; approval past the tolerance requires it.
	VarianceResolution string `json:"varianceResolution"`
	DueDate            string `json:"dueDate,omitempty"`
	// AmountPaid is the cumulative settlement finance has reported
	// (finance.payment.made). Status reads "Part paid" until it covers Amount.
	AmountPaid float64 `json:"amountPaid"`
	// Migration 041. Quantity is the invoiced quantity (null when not given);
	// VatAmount/TaxCode split input VAT in finance. Amount stays gross.
	Quantity  *float64 `json:"quantity"`
	VatAmount float64  `json:"vatAmount"`
	TaxCode   string   `json:"taxCode"`
	// Inputs of the last three-way match: the received value of the PO, what
	// other invoices on the PO already claim, and the vendor/currency checks.
	ReceivedValue    float64 `json:"receivedValue"`
	InvoicedToDate   float64 `json:"invoicedToDate"`
	VendorMismatch   bool    `json:"vendorMismatch"`
	CurrencyMismatch bool    `json:"currencyMismatch"`
	ApprovedAt       string  `json:"approvedAt,omitempty"`
	ApprovedBy       string  `json:"approvedBy,omitempty"`
	// EnteredBy is who recorded the invoice, or for a supplier's portal invoice
	// the buyer who accepted it. They cannot approve it (migration 058). Empty
	// when not known.
	EnteredBy string `json:"enteredBy,omitempty"`
	// EfrisNumber is the supplier's EFRIS fiscal document number (migration 059).
	EfrisNumber string `json:"efrisNumber"`
	// Migration 047. SubmittedVia is "portal" for an invoice the supplier
	// submitted (status "Submitted by Supplier" until a buyer accepts or
	// rejects it), else "buyer". ReviewNote is the buyer's reason on reject.
	SubmittedVia string `json:"submittedVia"`
	SupplierNote string `json:"supplierNote"`
	ReviewNote   string `json:"reviewNote"`
	// PossibleDuplicateOf names other invoices from this supplier with the same
	// amount, currency and date. Set on the create and edit responses only: a
	// prompt to check, not a refusal.
	PossibleDuplicateOf []string `json:"possibleDuplicateOf,omitempty"`
}

// CMPaymentPosition is a contract's payments as Contract Management sent them.
// Authorized includes what has since been paid; the figures are net of
// retention, and currencies are never added together.
type CMPaymentPosition struct {
	AsOf       string              `json:"asOf"`
	Currencies []CMCurrencyPayment `json:"currencies"`
	Payments   []CMPayment         `json:"payments"`
}

type CMCurrencyPayment struct {
	Currency          string  `json:"currency"`
	Value             float64 `json:"value"`
	Scheduled         float64 `json:"scheduled"`
	InApproval        float64 `json:"inApproval"`
	Authorized        float64 `json:"authorized"`
	Paid              float64 `json:"paid"`
	RetentionHeld     float64 `json:"retentionHeld"`
	RetentionReleased float64 `json:"retentionReleased"`
}

type CMPayment struct {
	PaymentID       string  `json:"paymentId"`
	Milestone       string  `json:"milestone"`
	Currency        string  `json:"currency"`
	Amount          float64 `json:"amount"`
	RetentionAmount float64 `json:"retentionAmount"`
	Payable         float64 `json:"payable"`
	Status          string  `json:"status"`
	At              string  `json:"at"`
}

type Contract struct {
	ID string `json:"id"`
	// DocNo is the human-facing number (PR-2026-…, PO-…, GRN-…). Empty on
	// legacy rows whose number was lost in migration 027.
	DocNo     string  `json:"docNo"`
	VendorID  string  `json:"vendorId"`
	Title     string  `json:"title"`
	StartDate string  `json:"startDate"`
	EndDate   string  `json:"endDate"`
	Value     float64 `json:"value"`
	Currency  string  `json:"currency"`
	Status    string  `json:"status"`
	// CommittedVolume is the volume the contract binds the vendor to
	// (migration 032).
	CommittedVolume float64 `json:"committedVolume"`
	// Notes (migration 041) is free text from the contract form.
	Notes string `json:"notes"`
	// CMContractID / CMContractNumber: the contract-management contract this
	// supplier agreement sits under (migration 049), empty when none.
	CMContractID     string `json:"cmContractId"`
	CMContractNumber string `json:"cmContractNumber"`
	// Source is "contract-management" for a copy of a Contract Management
	// contract (migration 053), "" for procurement's own. A copy's title,
	// dates, value, currency and status are Contract Management's and
	// read-only here; its supplier is matched, or picked here when none was.
	Source string `json:"source"`
	// CMContractor / CMPartyID: the contractor named in Contract Management,
	// and its supplier party, on a copy.
	CMContractor string `json:"cmContractor"`
	CMPartyID    string `json:"cmPartyId"`
	// CMManagerName is who manages the contract, chosen in Contract Management.
	CMManagerName string `json:"cmManagerName"`
	// CMPayments is where the contract's payments stand in Contract Management
	// (migration 079); absent until it has sent them.
	CMPayments *CMPaymentPosition `json:"cmPayments,omitempty"`
	// POCount / OrderedTotal: purchase orders raised against this contract
	// (rejected and cancelled ones left out), totals in the contract currency.
	POCount      int     `json:"poCount"`
	OrderedTotal float64 `json:"orderedTotal"`
}

type Payment struct {
	ID string `json:"id"`
	// DocNo is the human-facing number (PR-2026-…, PO-…, GRN-…). Empty on
	// legacy rows whose number was lost in migration 027.
	DocNo       string  `json:"docNo"`
	InvoiceID   string  `json:"invoiceId"`
	VendorID    string  `json:"vendorId"`
	Amount      float64 `json:"amount"`
	Currency    string  `json:"currency"`
	Date        string  `json:"date"`
	Method      string  `json:"method"`
	Reference   string  `json:"reference"`
	Status      string  `json:"status"`
	InitiatedBy string  `json:"initiatedBy"`
}

type AuditEntry struct {
	ID        int    `json:"id"`
	Timestamp string `json:"timestamp"`
	User      string `json:"user"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Detail    string `json:"detail"`
}

type SeedData struct {
	Vendors      []Vendor      `json:"vendors"`
	Items        []Item        `json:"items"`
	Budgets      []Budget      `json:"budgets"`
	Requisitions []Requisition `json:"requisitions"`
	Rfqs         []Rfq         `json:"rfqs"`
	Pos          []Po          `json:"pos"`
	Grns         []Grn         `json:"grns"`
	Invoices     []Invoice     `json:"invoices"`
	Contracts    []Contract    `json:"contracts"`
	Payments     []Payment     `json:"payments"`
	Audit        []AuditEntry  `json:"audit"`
}

// DeliveryNote is what a supplier says it shipped against an order (migration
// 047). Status: Submitted, Received (a goods receipt was raised from it, GrnID)
// or Withdrawn.
type DeliveryNote struct {
	ID          string             `json:"id"`
	DocNo       string             `json:"docNo"`
	VendorID    string             `json:"vendorId"`
	VendorName  string             `json:"vendorName"`
	PoID        string             `json:"poId"`
	PoDocNo     string             `json:"poDocNo"`
	SupplierRef string             `json:"supplierRef"`
	ShipDate    string             `json:"shipDate"`
	Carrier     string             `json:"carrier"`
	Tracking    string             `json:"tracking"`
	Notes       string             `json:"notes"`
	Status      string             `json:"status"`
	GrnID       *string            `json:"grnId"`
	CreatedAt   string             `json:"createdAt"`
	Lines       []DeliveryNoteLine `json:"lines"`
}

// DeliveryNoteLine is one shipped item.
type DeliveryNoteLine struct {
	LineNo   int     `json:"lineNo"`
	ItemID   string  `json:"itemId"`
	ItemName string  `json:"itemName"`
	Qty      float64 `json:"qty"`
}

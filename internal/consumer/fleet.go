package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/segmentio/kafka-go"

	"iag-procurement/backend/internal/repo"
)

// Event types procurement consumes on iag.fleet. Fleet writes ONLY to its own
// domain topic post-cutover, so — like finance and notifications — procurement
// subscribes to iag.fleet and translates the events it cares about: the life of
// a fuel request, which procurement tracks as a sourcing requisition.
//
//	request_approved  -> import as a "Pending Approval" requisition
//	request_cancelled -> withdraw it and release its reservation
//	fuel.recorded     -> settle it: reservation released, actual added to spent
const (
	fuelRequestApproved  = "fleet.fuel.request_approved"
	fuelRequestCancelled = "fleet.fuel.request_cancelled"
	fuelRecorded         = "fleet.fuel.recorded"
	// fuelRequestSnapshot is one past fuel request in its final state, sent
	// when fleet's history is republished (POST /admin/fuel-requests/republish).
	fuelRequestSnapshot = "fleet.fuel.request_snapshot"
	// A purchase order Fleet's own department approved. It becomes a
	// requisition like any other, so this service's desks sign for the amount;
	// fleet reads the decision back. Cancelled withdraws it.
	purchaseOrderApproved  = "fleet.purchase_order.approved"
	purchaseOrderCancelled = "fleet.purchase_order.cancelled"
)

// fleetFuelDefaultDept is where a fuel request with no requesting department is
// charged: FLEET, the cost centre finance books fleet fuel to by default, so
// the reservation and the payable land on the same envelope.
const fleetFuelDefaultDept = "FLEET"

type FleetConfig struct {
	Brokers []string
	GroupID string
	Topic   string
	// Since, when set, skips the live fuel events (approved, cancelled,
	// recorded) that happened before it (PROCUREMENT_FLEET_FUEL_SINCE). A new
	// consumer group starts at the oldest retained message, so without it the
	// first switch-on replays old requests as if they were new and charges
	// them to this month. History arrives as snapshots instead, which are
	// never skipped.
	Since time.Time
}

type Fleet struct {
	cfg  FleetConfig
	repo *repo.Procurement
}

func NewFleet(cfg FleetConfig, p *repo.Procurement) *Fleet {
	return &Fleet{cfg: cfg, repo: p}
}

func (c *Fleet) Run(ctx context.Context) error {
	if len(c.cfg.Brokers) == 0 {
		return nil
	}
	r := kafka.NewReader(kafka.ReaderConfig{
		Brokers:  c.cfg.Brokers,
		GroupID:  c.cfg.GroupID,
		Topic:    c.cfg.Topic,
		MinBytes: 1,
		MaxBytes: 10e6,
	})
	defer r.Close()

	log.Printf("procurement fleet consumer started topic=%s group=%s", c.cfg.Topic, c.cfg.GroupID)
	for {
		msg, err := r.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("procurement fleet fetch: %v", err)
			continue
		}
		if err := c.handle(ctx, msg.Value); err != nil {
			log.Printf("procurement fleet handle: %v", err)
			continue
		}
		if err := r.CommitMessages(ctx, msg); err != nil {
			log.Printf("procurement fleet commit: %v", err)
		}
	}
}

type fleetEnvelope struct {
	Type   string          `json:"type"`
	ID     string          `json:"id"`
	Source string          `json:"source"`
	Time   string          `json:"time"`
	Data   json.RawMessage `json:"data"`
}

// before reports whether the event happened before Since. An event with no
// readable time is never skipped.
func (c *Fleet) before(env fleetEnvelope) bool {
	if c.cfg.Since.IsZero() {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(env.Time))
	if err != nil {
		return false
	}
	return t.Before(c.cfg.Since)
}

// fuelRequestApprovedData mirrors the enriched payload fleet publishes when a
// fuel request is approved (handlers/fuel_requests.go emitApproved). Numbers
// arrive as strings, matching the fleet.fuel.recorded shape.
type fuelRequestApprovedData struct {
	RequestID string `json:"requestId"`
	// RequestNo and VehiclePlate are what people read. Fleet sends them since
	// 2026-12; an older event has only the ids, which are never shown.
	RequestNo    string `json:"requestNo"`
	VehiclePlate string `json:"vehiclePlate"`
	Status       string `json:"status"`
	ApprovedBy   string `json:"approvedBy"`
	Litres       string `json:"litres"`
	EstTotal     string `json:"estTotal"`
	Currency     string `json:"currency"`
	Station      string `json:"station"`
	Requester    string `json:"requester"`
	Dept         string `json:"dept"`
	Purpose      string `json:"purpose"`
}

func (c *Fleet) handle(ctx context.Context, raw []byte) error {
	var env fleetEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	switch env.Type {
	case fuelRequestApproved, fuelRequestCancelled, fuelRecorded:
		if c.before(env) {
			return nil // history: comes in as a snapshot
		}
	}
	switch env.Type {
	case fuelRequestSnapshot:
		return c.handleFuelRequestSnapshot(ctx, env.Data)
	case fuelRequestApproved:
		return c.handleFuelRequestApproved(ctx, env.ID, env.Data)
	case fuelRequestCancelled:
		return c.handleFuelRequestCancelled(ctx, env.Data)
	case fuelRecorded:
		return c.handleFuelRecorded(ctx, env.Data)
	case purchaseOrderApproved:
		return c.handlePurchaseOrderApproved(ctx, env.ID, env.Data)
	case purchaseOrderCancelled:
		return c.handlePurchaseOrderCancelled(ctx, env.Data)
	default:
		return nil
	}
}

// handleFuelRequestApproved imports an approved fleet fuel request as a
// "Pending Approval" requisition, idempotent on (origin_system=fleet,
// origin_ref=requestId). Rejected requests carry status="rejected" on the same
// event type and are ignored — only an approved request should be sourced.
func (c *Fleet) handleFuelRequestApproved(ctx context.Context, eventID string, raw json.RawMessage) error {
	var d fuelRequestApprovedData
	if err := json.Unmarshal(raw, &d); err != nil {
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(d.Status), "approved") {
		return nil // reject / other transitions are not sourcing events
	}
	originRef := strings.TrimSpace(d.RequestID)
	if originRef == "" {
		log.Printf("procurement fleet: dropping fuel.request_approved with no requestId (event=%s)", eventID)
		return nil
	}

	total, _ := strconv.ParseFloat(strings.TrimSpace(d.EstTotal), 64)
	dept := strings.TrimSpace(d.Dept)
	if dept == "" {
		// A standalone fuel request carries no requesting department. It used
		// to resolve no budget and be dropped, which left fleet with no
		// requisition to wait for — so the request skipped every desk.
		dept = fleetFuelDefaultDept
	}
	budgetID, err := c.repo.ResolveBudgetForDept(ctx, dept)
	if errors.Is(err, repo.ErrNoBudget) {
		// Kept without a budget rather than dropped: procurement sets one
		// before approval (approval refuses a requisition with none).
		log.Printf("procurement: fuel request %s for dept %q has no open budget; importing it unbudgeted", originRef, dept)
		budgetID, err = "", nil
	}
	if err != nil {
		return err
	}

	title := fuelRequisitionTitle(d)
	justification := strings.TrimSpace(d.Purpose)
	if justification == "" {
		justification = strings.TrimSpace("Fleet fuel request "+strings.TrimSpace(d.RequestNo)) + " approved by " + strings.TrimSpace(d.ApprovedBy)
	}

	row, err := c.repo.ImportProcurementRequest(ctx,
		"fleet", originRef, title, dept, strings.TrimSpace(d.Requester),
		"Medium", total, strings.TrimSpace(d.Currency), budgetID, justification, eventID)
	if errors.Is(err, repo.ErrProcurementRequestExists) {
		return nil // already imported — idempotent no-op
	}
	if err != nil {
		return err
	}
	log.Printf("procurement: imported fleet fuel request ref=%s -> %s", originRef, row.ID)
	return nil
}

// fuelRequisitionTitle names the requisition by what people know it by, e.g.
// "Fuel — 120.00L (UBA 001A, FR-2026-000012)". Never a database id.
func fuelRequisitionTitle(d fuelRequestApprovedData) string {
	title := "Fuel"
	if litres := strings.TrimSpace(d.Litres); litres != "" {
		title += " — " + litres + "L"
	}
	var names []string
	for _, n := range []string{d.VehiclePlate, d.RequestNo} {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	if len(names) > 0 {
		title += " (" + strings.Join(names, ", ") + ")"
	}
	return title
}

// purchaseOrderData mirrors fleet's handlers/purchase_orders.go send.
type purchaseOrderData struct {
	OrderID      string `json:"orderId"`
	Reference    string `json:"reference"`
	Supplier     string `json:"supplier"`
	Part         string `json:"part"`
	Quantity     string `json:"quantity"`
	UnitCost     string `json:"unitCost"`
	Total        string `json:"total"`
	Currency     string `json:"currency"`
	Dept         string `json:"dept"`
	ExpectedDate string `json:"expectedDate"`
	ApprovedBy   string `json:"approvedBy"`
	Notes        string `json:"notes"`
}

// handlePurchaseOrderApproved imports an order Fleet approved as a "Pending
// Approval" requisition, once per order.
func (c *Fleet) handlePurchaseOrderApproved(ctx context.Context, eventID string, raw json.RawMessage) error {
	var d purchaseOrderData
	if err := json.Unmarshal(raw, &d); err != nil {
		return err
	}
	ref, part := strings.TrimSpace(d.OrderID), strings.TrimSpace(d.Part)
	qty := parseNum(d.Quantity)
	if ref == "" || part == "" || !(qty > 0) {
		log.Printf("procurement fleet: dropping purchase_order.approved without an order, a part or a quantity (event=%s)", eventID)
		return nil
	}
	dept := strings.TrimSpace(d.Dept)
	if dept == "" {
		dept = fleetFuelDefaultDept
	}
	budgetID, err := c.repo.ResolveBudgetForDept(ctx, dept)
	if errors.Is(err, repo.ErrNoBudget) {
		// Kept without one; approval refuses it until procurement sets a budget.
		log.Printf("procurement: fleet order %s for dept %q has no open budget; importing it unbudgeted", ref, dept)
		budgetID, err = "", nil
	}
	if err != nil {
		return err
	}
	in := repo.InboundRequest{
		OriginSystem: "fleet", OriginRef: ref, Title: purchaseOrderTitle(d), Dept: dept,
		Requester: strings.TrimSpace(d.ApprovedBy), Total: parseNum(d.Total), Currency: strings.TrimSpace(d.Currency),
		BudgetID: budgetID, Justification: purchaseOrderReason(d), SourceEventID: eventID,
		Lines: []repo.RequisitionLineInput{{Description: part, Qty: qty, EstUnitPrice: parseNum(d.UnitCost)}},
	}
	if day, err := time.Parse("2006-01-02", strings.TrimSpace(d.ExpectedDate)); err == nil {
		in.NeededBy = &day
	}
	row, err := c.repo.CreateInboundRequest(ctx, in)
	if errors.Is(err, repo.ErrProcurementRequestExists) {
		return nil
	}
	if errors.Is(err, repo.ErrInvalidArgument) {
		log.Printf("procurement fleet: order %s refused: %v", ref, err)
		return nil
	}
	if err != nil {
		return err
	}
	log.Printf("procurement: imported fleet order ref=%s -> %s", ref, row.ID)
	return nil
}

// purchaseOrderTitle names the requisition by what people know it by, e.g.
// "Brake pads × 4 (Fleet order PO-7)". Never a database id.
func purchaseOrderTitle(d purchaseOrderData) string {
	title := strings.TrimSpace(d.Part) + " × " + strings.TrimSpace(d.Quantity)
	if r := strings.TrimSpace(d.Reference); r != "" {
		return title + " (Fleet order " + r + ")"
	}
	return title + " (Fleet order)"
}

func purchaseOrderReason(d purchaseOrderData) string {
	out := "Fleet order"
	if a := strings.TrimSpace(d.ApprovedBy); a != "" {
		out += " approved in Fleet by " + a
	}
	if s := strings.TrimSpace(d.Supplier); s != "" {
		out += ". Supplier asked for: " + s
	}
	if n := strings.TrimSpace(d.Notes); n != "" {
		out += ". " + n
	}
	return out
}

// handlePurchaseOrderCancelled withdraws the requisition of an order Fleet
// cancelled. One never imported, or already closed, is a no-op.
func (c *Fleet) handlePurchaseOrderCancelled(ctx context.Context, raw json.RawMessage) error {
	var d purchaseOrderData
	if err := json.Unmarshal(raw, &d); err != nil {
		return err
	}
	if strings.TrimSpace(d.OrderID) == "" {
		return nil
	}
	_, err := c.repo.WithdrawFleetRequisition(ctx, d.OrderID, "")
	return err
}

type fuelRequestCancelledData struct {
	RequestID   string `json:"requestId"`
	CancelledBy string `json:"cancelledBy"`
}

// handleFuelRequestCancelled withdraws the requisition imported for a fuel
// request fleet cancelled after approving it. A request procurement never
// imported, or one already closed, is a no-op.
func (c *Fleet) handleFuelRequestCancelled(ctx context.Context, raw json.RawMessage) error {
	var d fuelRequestCancelledData
	if err := json.Unmarshal(raw, &d); err != nil {
		return err
	}
	ref := strings.TrimSpace(d.RequestID)
	if ref == "" {
		return nil
	}
	done, err := c.repo.WithdrawFleetRequisition(ctx, ref, d.CancelledBy)
	if err != nil {
		return err
	}
	if done {
		log.Printf("procurement: withdrew requisition for cancelled fleet fuel request %s", ref)
	}
	return nil
}

type fuelRecordedData struct {
	Amount        string `json:"amount"`
	Currency      string `json:"currency"`
	DocumentRef   string `json:"documentRef"`
	FuelRequestID string `json:"fuelRequestId"`
}

// handleFuelRecorded settles the requisition of the fuel request a fuel record
// fulfils. Fuel logged directly, without a request, carries no fuelRequestId
// and has no requisition to settle.
func (c *Fleet) handleFuelRecorded(ctx context.Context, raw json.RawMessage) error {
	var d fuelRecordedData
	if err := json.Unmarshal(raw, &d); err != nil {
		return err
	}
	ref := strings.TrimSpace(d.FuelRequestID)
	if ref == "" {
		return nil
	}
	amount, err := strconv.ParseFloat(strings.TrimSpace(d.Amount), 64)
	if err != nil {
		log.Printf("procurement: fleet fuel record for %s has unreadable amount %q; settling without spend", ref, d.Amount)
		amount = 0
	}
	done, err := c.repo.SettleFleetFuelRequisition(ctx, repo.FleetFuelSettlement{
		OriginRef:   ref,
		DocumentRef: strings.TrimSpace(d.DocumentRef),
		Amount:      amount,
		Currency:    strings.TrimSpace(d.Currency),
	})
	if err != nil {
		return err
	}
	if done {
		log.Printf("procurement: settled requisition for fleet fuel request %s (%s)", ref, d.DocumentRef)
	}
	return nil
}

// fuelRequestSnapshotData mirrors fleet's handlers/fuel_request_history.go.
type fuelRequestSnapshotData struct {
	RequestID  string `json:"requestId"`
	RequestNo  string `json:"requestNo"`
	Status     string `json:"status"`
	VehicleID  string `json:"vehicleId"`
	Requester  string `json:"requester"`
	Dept       string `json:"dept"`
	Station    string `json:"station"`
	Purpose    string `json:"purpose"`
	Litres     string `json:"litres"`
	EstTotal   string `json:"estTotal"`
	Currency   string `json:"currency"`
	RaisedAt   string `json:"raisedAt"`
	ApprovedAt string `json:"approvedAt"`
	ApprovedBy string `json:"approvedBy"`
	Fill       *struct {
		RecordID    string `json:"recordId"`
		FillNo      string `json:"fillNo"`
		DocumentRef string `json:"documentRef"`
		Date        string `json:"date"`
		Total       string `json:"total"`
		Litres      string `json:"litres"`
	} `json:"fill"`
}

func parseNum(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
	return t
}

// handleFuelRequestSnapshot back-fills one past fuel request (see
// repo.BackfillFleetFuelRequest). A snapshot with no requestId is dropped.
func (c *Fleet) handleFuelRequestSnapshot(ctx context.Context, raw json.RawMessage) error {
	var d fuelRequestSnapshotData
	if err := json.Unmarshal(raw, &d); err != nil {
		return err
	}
	if strings.TrimSpace(d.RequestID) == "" {
		log.Printf("procurement fleet: dropping fuel.request_snapshot with no requestId")
		return nil
	}
	s := repo.FleetFuelSnapshot{
		RequestID: d.RequestID, RequestNo: d.RequestNo, Status: d.Status,
		Dept: d.Dept, Requester: d.Requester, VehicleID: d.VehicleID,
		Station: d.Station, Purpose: d.Purpose, ApprovedBy: d.ApprovedBy,
		Currency: d.Currency, Litres: parseNum(d.Litres), EstTotal: parseNum(d.EstTotal),
		RaisedAt: parseTime(d.RaisedAt), ApprovedAt: parseTime(d.ApprovedAt),
	}
	if d.Fill != nil {
		s.Fill = &repo.FleetFuelSnapshotFill{
			RecordID: d.Fill.RecordID, FillNo: d.Fill.FillNo, DocumentRef: d.Fill.DocumentRef,
			Date: parseTime(d.Fill.Date), Total: parseNum(d.Fill.Total), Litres: parseNum(d.Fill.Litres),
		}
	}
	res, err := c.repo.BackfillFleetFuelRequest(ctx, s)
	if errors.Is(err, repo.ErrInvalidArgument) {
		log.Printf("procurement fleet: snapshot %s refused: %v", d.RequestID, err)
		return nil
	}
	if err != nil {
		return err
	}
	if res.Outcome != repo.BackfillUnchanged || res.Note != "" {
		log.Printf("procurement: fleet fuel history %s -> %s %s %s", d.RequestID, res.Outcome, res.Status, res.Note)
	}
	return nil
}

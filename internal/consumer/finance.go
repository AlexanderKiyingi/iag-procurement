package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"strings"

	"github.com/alvor-technologies/iag-platform-go/uom"
	"github.com/segmentio/kafka-go"
	"github.com/shopspring/decimal"

	"iag-procurement/backend/internal/repo"
)

// financePaymentMade is emitted by iag-finance when an open item is settled.
// Procurement subscribes to iag.finance and, for AP (vendor) payments, reflects
// the settlement back onto the originating invoice + PO so its read model stops
// showing a stale "Not Issued" / "Pending Approval" state.
const (
	financePaymentMade    = "finance.payment.made"
	financeBudgetUpserted = "finance.budget.upserted"
	// financeBudgetControlChanged carries a department's (or Finance-wide)
	// budget control level: hard, warn or off, plus a tolerance.
	financeBudgetControlChanged = "finance.budget.control_changed"
)

type FinanceConfig struct {
	Brokers []string
	GroupID string
	Topic   string
	// PaymentWriteback enables finance.payment.made → vendor payment reflection.
	// Budget mirror (finance.budget.upserted) is always on when this consumer runs.
	PaymentWriteback bool
	// FollowItems applies finance.stock_item.* to procurement's items
	// (PROCUREMENT_FOLLOW_ITEMS). Off, those events are ignored.
	FollowItems bool
}

type Finance struct {
	cfg  FinanceConfig
	repo *repo.Procurement
}

func NewFinance(cfg FinanceConfig, p *repo.Procurement) *Finance {
	return &Finance{cfg: cfg, repo: p}
}

func (c *Finance) Run(ctx context.Context) error {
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

	log.Printf("procurement finance consumer started topic=%s group=%s paymentWriteback=%v",
		c.cfg.Topic, c.cfg.GroupID, c.cfg.PaymentWriteback)
	for {
		msg, err := r.FetchMessage(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			log.Printf("procurement finance fetch: %v", err)
			continue
		}
		if err := c.handle(ctx, msg.Value); err != nil {
			// At-least-once: leave uncommitted so a transient failure retries on
			// restart. Handlers are idempotent (processed_events / FIN code).
			log.Printf("procurement finance handle: %v", err)
			continue
		}
		if err := r.CommitMessages(ctx, msg); err != nil {
			log.Printf("procurement finance commit: %v", err)
		}
	}
}

type financeEnvelope struct {
	Type string          `json:"type"`
	ID   string          `json:"id"`
	Data json.RawMessage `json:"data"`
}

// paymentMadeData mirrors finance's paymentMadeOutbox payload. amount arrives as
// a decimal string; documentRef is the finance AP document_ref, which for a
// procurement-sourced AP item is the procurement invoice id/number.
type paymentMadeData struct {
	Direction   string `json:"direction"`
	OpenItemID  string `json:"openItemId"`
	DocumentRef string `json:"documentRef"`
	Amount      string `json:"amount"`
	Currency    string `json:"currency"`
	PaymentRef  string `json:"paymentRef"`
	// VendorRef is the procurement vendor id procurement sent on
	// invoice.received; PartyID the shared party key. Either disambiguates
	// supplier invoice numbers that repeat across vendors.
	VendorRef string `json:"vendorRef"`
	PartyID   string `json:"partyId"`
}

type budgetUpsertedData struct {
	EntityID       string `json:"entityId"`
	Period         string `json:"period"`
	AccountCode    string `json:"accountCode"`
	Amount         string `json:"amount"`
	CostCenterID   string `json:"costCenterId"`
	CostCenterCode string `json:"costCenterCode"`
	BudgetID       string `json:"budgetId"` // finance budgets.id (contract v2)
	Version        int64  `json:"version"`  // finance budgets.version; 0 = older sender
}

func (c *Finance) handle(ctx context.Context, raw []byte) error {
	var env financeEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	switch env.Type {
	case financePaymentMade:
		if !c.cfg.PaymentWriteback {
			return nil
		}
		return c.handlePaymentMade(ctx, env)
	case financeBudgetUpserted:
		return c.handleBudgetUpserted(ctx, env)
	case financeBudgetControlChanged:
		return c.handleBudgetControlChanged(ctx, env)
	case uom.EventUnitCreated, uom.EventUnitUpdated, uom.EventUnitRetired:
		// Finance owns units: a unit added or changed there is known here at once.
		// Always on; a malformed event is dropped (retrying cannot fix it).
		var data map[string]any
		if err := json.Unmarshal(env.Data, &data); err != nil {
			log.Printf("procurement finance: unreadable %s: %v", env.Type, err)
			return nil
		}
		u, err := uom.UnitFromEvent(data)
		if err != nil {
			log.Printf("procurement finance: dropping %s: %v", env.Type, err)
			return nil
		}
		uom.ApplyUnit(u)
		return nil
	case repo.FinanceBaseUnitChanged:
		// Before the plain item events: this one rescales.
		if !c.cfg.FollowItems {
			return nil
		}
		return c.handleBaseUnitChanged(ctx, env)
	case repo.FinanceItemCreated, repo.FinanceItemUpdatedEvent, repo.FinanceItemStatusChanged:
		if !c.cfg.FollowItems {
			return nil
		}
		return c.handleStockItem(ctx, env)
	default:
		return nil
	}
}

func (c *Finance) handlePaymentMade(ctx context.Context, env financeEnvelope) error {
	if env.ID != "" {
		if done, err := c.repo.IsEventProcessed(ctx, env.ID); err != nil {
			return err
		} else if done {
			return nil
		}
	}

	var d paymentMadeData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return err
	}
	// Only vendor (AP) payments concern procurement; AR settlements are sales.
	if !strings.EqualFold(strings.TrimSpace(d.Direction), "ap") {
		return c.repo.MarkEventProcessed(ctx, env.ID)
	}
	invoiceRef := strings.TrimSpace(d.DocumentRef)
	if invoiceRef == "" {
		return c.repo.MarkEventProcessed(ctx, env.ID) // no ref to correlate — not retryable
	}
	amount, _ := strconv.ParseFloat(strings.TrimSpace(d.Amount), 64)

	if err := c.repo.RecordVendorPayment(ctx, repo.VendorPayment{
		DocumentRef: invoiceRef,
		VendorRef:   strings.TrimSpace(d.VendorRef),
		PartyID:     strings.TrimSpace(d.PartyID),
		PaymentRef:  strings.TrimSpace(d.PaymentRef),
		Amount:      amount,
		Currency:    strings.TrimSpace(d.Currency),
	}); err != nil {
		return err
	}
	log.Printf("procurement: reflected finance payment ref=%s for invoice=%s", strings.TrimSpace(d.PaymentRef), invoiceRef)
	return c.repo.MarkEventProcessed(ctx, env.ID)
}

type budgetControlChangedData struct {
	EntityID        string `json:"entityId"`
	CostCenterCode  string `json:"costCenterCode"` // '' = Finance-wide default
	AccountCode     string `json:"accountCode"`    // '' = whole department
	Level           string `json:"level"`          // hard | warn | off
	TolerancePct    string `json:"tolerancePct"`
	ToleranceAmount string `json:"toleranceAmount"`
	Version         int64  `json:"version"`
	Removed         bool   `json:"removed"`
}

// handleBudgetControlChanged mirrors a Finance control level. A malformed or
// stale event is logged and dropped: a retry cannot fix it.
func (c *Finance) handleBudgetControlChanged(ctx context.Context, env financeEnvelope) error {
	if env.ID != "" {
		if done, err := c.repo.IsEventProcessed(ctx, env.ID); err != nil {
			return err
		} else if done {
			return nil
		}
	}
	var d budgetControlChangedData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		log.Printf("procurement: dropping unreadable budget control event: %v", err)
		return c.repo.MarkEventProcessed(ctx, env.ID)
	}
	dec := func(s string) decimal.Decimal {
		v, err := decimal.NewFromString(strings.TrimSpace(s))
		if err != nil || v.IsNegative() {
			return decimal.Zero
		}
		return v
	}
	err := c.repo.ApplyFinanceBudgetControl(ctx, repo.FinanceBudgetControl{
		EntityID: d.EntityID, Dept: d.CostCenterCode, AccountCode: d.AccountCode,
		Level: d.Level, TolerancePct: dec(d.TolerancePct), ToleranceAmount: dec(d.ToleranceAmount),
		Version: d.Version, Removed: d.Removed,
	})
	switch {
	case errors.Is(err, repo.ErrStaleFinanceBudget), errors.Is(err, repo.ErrInvalidArgument):
		log.Printf("procurement: ignoring finance budget control dept=%s account=%s: %v", d.CostCenterCode, d.AccountCode, err)
	case err != nil:
		return err
	default:
		log.Printf("procurement: mirrored finance budget control dept=%s account=%s level=%s removed=%v v%d",
			d.CostCenterCode, d.AccountCode, d.Level, d.Removed, d.Version)
	}
	return c.repo.MarkEventProcessed(ctx, env.ID)
}

func (c *Finance) handleBudgetUpserted(ctx context.Context, env financeEnvelope) error {
	if env.ID != "" {
		if done, err := c.repo.IsEventProcessed(ctx, env.ID); err != nil {
			return err
		} else if done {
			return nil
		}
	}

	var d budgetUpsertedData
	if err := json.Unmarshal(env.Data, &d); err != nil {
		return err
	}
	cc := strings.TrimSpace(d.CostCenterCode)
	if cc == "" && strings.TrimSpace(d.CostCenterID) == "" {
		// Entity-wide finance plan lines have no department envelope to mirror.
		return c.repo.MarkEventProcessed(ctx, env.ID)
	}
	if cc == "" {
		cc = strings.TrimSpace(d.CostCenterID) // last resort; ResolveBudgetForDept wants a code
	}
	cc = repo.CanonicalDeptCode(cc)
	// Parsed as an exact decimal: the plan amount is the envelope ceiling, and
	// a float here would make every later overspend comparison inexact.
	amount, err := decimal.NewFromString(strings.TrimSpace(d.Amount))
	if err != nil {
		log.Printf("procurement: dropping finance budget with bad amount %q", d.Amount)
		return c.repo.MarkEventProcessed(ctx, env.ID)
	}
	period := strings.TrimSpace(d.Period)
	account := strings.TrimSpace(d.AccountCode)
	entity := strings.TrimSpace(d.EntityID)
	if period == "" || account == "" {
		return c.repo.MarkEventProcessed(ctx, env.ID)
	}
	ccKey := cc
	if ccKey == "" {
		ccKey = "_"
	}
	code := "FIN:" + entity + ":" + period + ":" + account + ":" + ccKey
	b, err := c.repo.UpsertBudgetFromFinance(ctx, repo.FinancePlanLine{
		Code: code, Period: period, Amount: amount, Dept: cc,
		Account: account, EntityID: entity, Version: d.Version,
	})
	if errors.Is(err, repo.ErrStaleFinanceBudget) {
		log.Printf("procurement: ignoring stale finance budget code=%s: %v", code, err)
		return c.repo.MarkEventProcessed(ctx, env.ID)
	}
	if err != nil {
		return err
	}
	log.Printf("procurement: mirrored finance budget code=%s dept=%s plan=%s allocated=%.2f v%d id=%s",
		code, cc, amount.StringFixed(2), b.Allocated, d.Version, b.ID)
	if env.ID != "" {
		return c.repo.MarkEventProcessed(ctx, env.ID)
	}
	return nil
}

// handleStockItem makes procurement's item list follow one finance stock
// item (finance owns stock items). A malformed event is logged and dropped:
// it will not get better on a retry.
func (c *Finance) handleStockItem(ctx context.Context, env financeEnvelope) error {
	var data map[string]any
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			log.Printf("procurement: dropping malformed %s %s: %v", env.Type, env.ID, err)
			return nil
		}
	}
	fi, err := repo.ParseFinanceItem(data)
	if err != nil {
		log.Printf("procurement: dropping %s %s: %v", env.Type, env.ID, err)
		return nil
	}
	outcome, err := c.repo.ApplyFinanceItem(ctx, fi)
	if err != nil {
		return err
	}
	if outcome != repo.FinanceItemUpdated {
		log.Printf("procurement: finance item %s: %s", fi.Code, outcome)
	}
	return nil
}

// handleBaseUnitChanged rescales one item for finance's base unit change. The
// change_id makes a replay a no-op. A malformed event is logged and dropped.
func (c *Finance) handleBaseUnitChanged(ctx context.Context, env financeEnvelope) error {
	var data map[string]any
	if len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, &data); err != nil {
			log.Printf("procurement: dropping malformed %s %s: %v", env.Type, env.ID, err)
			return nil
		}
	}
	ch, err := repo.ParseBaseUnitChange(data)
	if err != nil {
		log.Printf("procurement: dropping %s %s: %v", env.Type, env.ID, err)
		return nil
	}
	outcome, err := c.repo.ApplyBaseUnitChange(ctx, ch)
	if err != nil {
		return err
	}
	log.Printf("procurement: finance item %s base unit change %s: %s", ch.Item.Code, ch.ChangeID, outcome)
	return nil
}

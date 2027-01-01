package repo

import (
	"os"
	"strconv"
	"strings"
)

// Controls are the buying rules of phase 3 (contract limits, minimum quotes,
// orders above a requisition). Each refusal is OFF by default: with its switch
// off the same check still runs and its finding comes back as a warning on the
// order, so the owner can see what would have been refused before turning the
// rule on. Numbers are the company's choice, with the defaults of decisions
// E6 and E7.
type Controls struct {
	// EnforceContractLimits refuses an order line priced above the contract's
	// agreed price or ordered past its maximum quantity, and an order that takes
	// a contract past its value. Env PROCUREMENT_ENFORCE_CONTRACT_LIMITS.
	EnforceContractLimits bool
	// EnforceMinQuotes refuses an award on fewer quotes than the rule asks for
	// unless the award's justification explains why. Env
	// PROCUREMENT_ENFORCE_MIN_QUOTES.
	EnforceMinQuotes bool
	// MinQuotes is how many quotes an award of MinQuotesFrom (base currency)
	// or more needs: decision E7, 3 from UGX 5,000,000 (the tier 2 band). Env
	// PROCUREMENT_MIN_QUOTES, PROCUREMENT_MIN_QUOTES_FROM.
	MinQuotes     int
	MinQuotesFrom float64
	// EnforceRequisitionOverage refuses an order that takes the orders on a
	// requisition more than RequisitionOveragePct percent over its approved
	// amount. Env PROCUREMENT_ENFORCE_REQUISITION_OVERAGE,
	// PROCUREMENT_REQUISITION_OVERAGE_PCT.
	EnforceRequisitionOverage bool
	RequisitionOveragePct     float64
	// ContractRemindDays are the days before a contract ends on which an
	// in-app reminder is raised. Env PROCUREMENT_CONTRACT_REMIND_DAYS.
	ContractRemindDays []int
	// RequireCashCheck refuses a requisition's approval until Finance has
	// confirmed the cash for its amount. Env PROCUREMENT_REQUIRE_CASH_CHECK.
	RequireCashCheck bool
	// RequireAwardApproval refuses an award that is not the approved
	// recommendation. Env PROCUREMENT_REQUIRE_AWARD_APPROVAL.
	RequireAwardApproval bool
	// CEOInvoiceFrom is the invoice amount from which the approver must also
	// hold the permission of the top order approval band; 0 asks nothing more.
	// PettyCashLimit is the largest
	// petty cash voucher. Both in base currency. Env
	// PROCUREMENT_CEO_INVOICE_FROM, PROCUREMENT_PETTY_CASH_LIMIT.
	CEOInvoiceFrom float64
	PettyCashLimit float64
}

// DefaultControls is what an unconfigured service runs with.
func DefaultControls() Controls {
	return Controls{MinQuotes: 3, MinQuotesFrom: 5_000_000, RequisitionOveragePct: 10, ContractRemindDays: []int{60, 30},
		CEOInvoiceFrom: 20_000_000, PettyCashLimit: 500_000}
}

// ControlsFromEnv reads the switches and numbers from the environment.
func ControlsFromEnv() Controls {
	c := DefaultControls()
	c.EnforceContractLimits = envTrue("PROCUREMENT_ENFORCE_CONTRACT_LIMITS")
	c.EnforceMinQuotes = envTrue("PROCUREMENT_ENFORCE_MIN_QUOTES")
	c.EnforceRequisitionOverage = envTrue("PROCUREMENT_ENFORCE_REQUISITION_OVERAGE")
	c.RequireCashCheck = envTrue("PROCUREMENT_REQUIRE_CASH_CHECK")
	c.RequireAwardApproval = envTrue("PROCUREMENT_REQUIRE_AWARD_APPROVAL")
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("PROCUREMENT_CEO_INVOICE_FROM")), 64); err == nil && v >= 0 {
		c.CEOInvoiceFrom = v
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("PROCUREMENT_PETTY_CASH_LIMIT")), 64); err == nil && v >= 0 {
		c.PettyCashLimit = v
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("PROCUREMENT_MIN_QUOTES"))); err == nil && n > 0 {
		c.MinQuotes = n
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("PROCUREMENT_MIN_QUOTES_FROM")), 64); err == nil && v >= 0 {
		c.MinQuotesFrom = v
	}
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("PROCUREMENT_REQUISITION_OVERAGE_PCT")), 64); err == nil && v >= 0 {
		c.RequisitionOveragePct = v
	}
	if v := strings.TrimSpace(os.Getenv("PROCUREMENT_CONTRACT_REMIND_DAYS")); v != "" {
		var days []int
		for _, s := range strings.Split(v, ",") {
			if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n > 0 {
				days = append(days, n)
			}
		}
		if len(days) > 0 {
			c.ContractRemindDays = days
		}
	}
	return c
}

func envTrue(key string) bool { return strings.EqualFold(strings.TrimSpace(os.Getenv(key)), "true") }

// SetControls sets the buying rules; without it DefaultControls apply.
func (p *Procurement) SetControls(c Controls) {
	p.ctlMu.Lock()
	defer p.ctlMu.Unlock()
	p.controls, p.controlsSet = c, true
}

func (p *Procurement) ctl() Controls {
	p.ctlMu.RLock()
	defer p.ctlMu.RUnlock()
	if !p.controlsSet {
		return DefaultControls()
	}
	return p.controls
}

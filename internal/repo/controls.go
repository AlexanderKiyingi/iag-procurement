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
	// ContractRemindDays are the days before a contract ends on which an
	// in-app reminder is raised. Env PROCUREMENT_CONTRACT_REMIND_DAYS.
	ContractRemindDays []int
}

// DefaultControls is what an unconfigured service runs with.
func DefaultControls() Controls {
	return Controls{ContractRemindDays: []int{60, 30}}
}

// ControlsFromEnv reads the switches and numbers from the environment.
func ControlsFromEnv() Controls {
	c := DefaultControls()
	c.EnforceContractLimits = envTrue("PROCUREMENT_ENFORCE_CONTRACT_LIMITS")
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

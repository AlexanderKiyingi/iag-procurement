package handlers

import (
	"os"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/settings"

	"iag-procurement/backend/internal/config"
	"iag-procurement/backend/internal/repo"
)

// hiddenSettings are variables this service reads that IAG Admin does not
// list: secrets it must never show and platform plumbing (ports, audiences,
// topics, groups, migrations, the old local sign-in) nobody should change
// from a settings page. settings_test.go fails when the code reads a variable
// that is in neither list.
var hiddenSettings = []string{
	"ENVIRONMENT", "SERVICE_NAME", "PORT", "GIN_MODE", "DATABASE_URL", "REDIS_URL", "AUTO_MIGRATE",
	"SEED_ON_STARTUP", "SEED_CACHE_TTL_SECONDS", "SIGNAL_REDIS_CHANNEL",
	"AUTH_MODE", "JWT_ISSUER", "JWKS_URL", "AUDIENCE", "JWT_SECRET", "JWT_TTL_HOURS", "DEFAULT_ADMIN_PASSWORD",
	"SERVICE_CLIENT_ID", "SERVICE_CLIENT_SECRET", "AUTH_TOKEN_URL",
	"NOTIFICATIONS_CLIENT_ID", "NOTIFICATIONS_CLIENT_SECRET", "NOTIFICATIONS_AUDIENCE",
	"KAFKA_COMMERCIAL_TOPIC", "KAFKA_SUPPLY_CHAIN_TOPIC", "KAFKA_OPERATIONS_TOPIC", "KAFKA_FLEET_TOPIC",
	"KAFKA_FINANCE_TOPIC", "KAFKA_QUALITY_TOPIC", "KAFKA_CONSUMER_GROUP", "KAFKA_SUPPLY_CHAIN_GROUP",
	"KAFKA_OPERATIONS_GROUP", "KAFKA_FLEET_GROUP", "KAFKA_FINANCE_GROUP", "KAFKA_VENDOR_SYNC_GROUP",
	"KAFKA_QUALITY_GROUP",
	"S3_REGION", "S3_ACCESS_KEY_ID", "S3_SECRET_ACCESS_KEY", "S3_USE_SSL",
	// A budget's database id: not something to show or type on a settings page.
	"PROCUREMENT_DEFAULT_BUDGET_ID",
	// Older names of CORS_ALLOWED_ORIGINS, UPSTREAM_FINANCE and UPSTREAM_ERP (declared below).
	"CORS_ALLOW_ORIGIN", "CORS_ORIGIN", "ALLOWED_ORIGINS", "CORS_ORIGINS", "FINANCE_URL", "ERP_URL",
}

// SettingsRegistry describes Procurement's settings for IAG Admin
// (GET /api/v1/admin/settings, through the gateway under /api/v1/procurement).
func SettingsRegistry(c *config.Config) *settings.Registry {
	// The buying rules are read once at start-up by ControlsFromEnv; the same
	// function gives the same answer here.
	ctl := func() repo.Controls { return repo.ControlsFromEnv() }
	return settings.New("iag-procurement",
		// Approvals
		settings.Setting{
			Key: "APPROVAL_CHAINS_FROM_DB", Group: "Approvals", Kind: settings.Bool, Default: "false",
			Label:       "Use the approval chains set in IAG Admin",
			Description: "Approvals follow the chains admins edit in IAG Admin (who approves, in what order, above which amounts), each record keeping the chain version it started on. Off: the built-in rules apply. Turn on one service at a time after a rehearsal.",
			Critical:    true,
			Current:     func() any { return c.ApprovalChainsFromDB },
		},

		// Approvals
		settings.Setting{
			Key: "PROCUREMENT_APPROVAL_THRESHOLD", Group: "Approvals", Kind: settings.Decimal, Default: "0",
			Label:       "Purchase orders below this amount are approved automatically",
			Description: "A purchase order at or above the amount waits for approval. 0: every purchase order waits.",
			Critical:    true,
			Current:     func() any { return c.ApprovalThreshold },
		},
		settings.Setting{
			Key: "PROCUREMENT_REQUIRE_TIERED_APPROVAL", Group: "Approvals", Kind: settings.Bool, Default: "false",
			Label:       "Requisitions are approved only through the approval tiers",
			Description: "On: a requisition becomes approved only by collecting the signatures its amount band needs; setting the status directly is refused.",
			Current:     func() any { return c.RequireTieredApproval },
		},

		// Budgets
		settings.Setting{
			Key: "PROCUREMENT_REQUIRE_BUDGET", Group: "Budgets", Kind: settings.Bool, Default: "true",
			Label:       "Approvals and orders must be charged to an open budget",
			Description: "On: nothing is approved or ordered without an open budget with room for it. Off: the overspend check is skipped when no budget applies.",
			Current:     func() any { return repo.RequireBudget() },
		},
		settings.Setting{
			Key: "PROCUREMENT_BUDGET_DEFAULT_CONTROL", Group: "Budgets", Kind: settings.Choice, Default: "warn",
			Choices:     []string{"warn", "hard", "off"},
			Label:       "What an overspend does where Finance set no control level",
			Description: "warn: it goes through, is marked over budget and the budget holder is told. hard: it is refused. off: it goes through and is only recorded. Finance's control levels (per department) always win over this.",
			Current:     func() any { return repo.DefaultBudgetLevel() },
		},
		settings.Setting{
			Key: "PROCUREMENT_DEFAULT_BUDGET_ACCOUNT", Group: "Budgets", Kind: settings.Text,
			Label:       "Finance account charged when a request names none",
			Description: "The account code (for example 5000) preferred when an imported request has none. Unset: no preference.",
			ConnectsTo:  "finance",
			Current:     func() any { return repo.DefaultBudgetAccount() },
		},
		settings.Setting{
			Key: "PROCUREMENT_BASE_CURRENCY", Group: "Budgets", Kind: settings.Text, Default: "UGX",
			Label:       "Currency budgets are kept in",
			Description: "Amounts in other currencies are converted to this one. BASE_CURRENCY is the older name.",
			Current:     func() any { return repo.BaseCurrency() },
		},
		settings.Setting{
			Key: "BUDGET_ALERT_THRESHOLDS", Group: "Budgets", Kind: settings.List, Default: "80,90",
			Label:       "Warn when a budget is this percent used",
			Description: "Comma-separated percentages. Each time one is crossed an in-app alert and an email go out.",
			Current:     func() any { return repo.BudgetAlertThresholds() },
		},
		settings.Setting{
			Key: "BUDGET_ALERT_EMAILS", Group: "Budgets", Kind: settings.Emails,
			Label:       "Email budget warnings to",
			Description: "Addresses for every budget warning. A department can have its own list in BUDGET_ALERT_EMAILS_<DEPARTMENT>, which is not shown here.",
			Current:     func() any { return strings.TrimSpace(os.Getenv("BUDGET_ALERT_EMAILS")) },
		},
		settings.Setting{
			Key: "PROCUREMENT_PERIOD_CLOSE_ENABLED", Group: "Budgets", Kind: settings.Bool, Default: "false",
			Label:       "Close budgets automatically when their period ends",
			Description: "A daily job closes budgets past their end date. Off: budgets are closed by hand.",
			Critical:    true,
			Current:     func() any { return c.PeriodCloseEnabled },
		},
		settings.Setting{
			Key: "PROCUREMENT_PERIOD_CLOSE_POLICY", Group: "Budgets", Kind: settings.Choice, Default: "lapse", Choices: []string{"lapse", "carry"},
			Label:       "What happens to open commitments when a budget closes",
			Description: "lapse: they are released. carry: they are kept.",
			Critical:    true,
			Current:     func() any { return c.PeriodClosePolicy },
		},

		// Buying rules
		settings.Setting{
			Key: "PROCUREMENT_ENFORCE_CONTRACT_LIMITS", Group: "Buying rules", Kind: settings.Bool, Default: "false",
			Label:       "Refuse orders that break a contract's limits",
			Description: "On: a line priced above the contract price, past its maximum quantity or past its value is refused. Off: it is only flagged as a warning.",
			ConnectsTo:  "contracts",
			Current:     func() any { return ctl().EnforceContractLimits },
		},
		settings.Setting{
			Key: "PROCUREMENT_ENFORCE_MIN_QUOTES", Group: "Buying rules", Kind: settings.Bool, Default: "false",
			Label:       "Refuse awards with too few quotes",
			Description: "On: an award needs the minimum number of quotes unless its justification explains why. Off: only a warning.",
			Current:     func() any { return ctl().EnforceMinQuotes },
		},
		settings.Setting{
			Key: "PROCUREMENT_MIN_QUOTES", Group: "Buying rules", Kind: settings.Int, Default: "3",
			Label:   "Quotes needed for a large award",
			Current: func() any { return ctl().MinQuotes },
		},
		settings.Setting{
			Key: "PROCUREMENT_MIN_QUOTES_FROM", Group: "Buying rules", Kind: settings.Decimal, Default: "5000000",
			Label:       "Awards of this amount or more need that many quotes",
			Description: "In the budget currency.",
			Current:     func() any { return ctl().MinQuotesFrom },
		},
		settings.Setting{
			Key: "PROCUREMENT_REQUIRE_CASH_CHECK", Group: "Buying rules", Kind: settings.Bool, Default: "false",
			Label:       "Requests wait for Finance's cash check",
			Description: "On: a request cannot be approved until Finance confirms the cash for its amount. Off: the check can be recorded but nothing waits for it.",
			Current:     func() any { return ctl().RequireCashCheck },
		},
		settings.Setting{
			Key: "PROCUREMENT_REQUIRE_AWARD_APPROVAL", Group: "Buying rules", Kind: settings.Bool, Default: "false",
			Label:       "Awards need an approved recommendation",
			Description: "On: only the offer the committee recommended, and an approver approved, can be awarded. Off: a recommendation can be recorded but nothing waits for it.",
			Current:     func() any { return ctl().RequireAwardApproval },
		},
		settings.Setting{
			Key: "PROCUREMENT_CEO_INVOICE_FROM", Group: "Buying rules", Kind: settings.Decimal, Default: "20000000",
			Label:       "Invoices of this amount or more are for the CEO",
			Description: "In the budget currency. Only someone who may sign the largest purchase orders can approve them. 0 turns the rule off.",
			Current:     func() any { return ctl().CEOInvoiceFrom },
		},
		settings.Setting{
			Key: "PROCUREMENT_PETTY_CASH_LIMIT", Group: "Buying rules", Kind: settings.Decimal, Default: "500000",
			Label:       "Largest petty cash voucher",
			Description: "In the budget currency.",
			Current:     func() any { return ctl().PettyCashLimit },
		},
		settings.Setting{
			Key: "PROCUREMENT_ENFORCE_REQUISITION_OVERAGE", Group: "Buying rules", Kind: settings.Bool, Default: "false",
			Label:       "Refuse orders far above their requisition",
			Description: "On: orders that take a requisition's total past the allowed overage are refused. Off: only a warning.",
			Current:     func() any { return ctl().EnforceRequisitionOverage },
		},
		settings.Setting{
			Key: "PROCUREMENT_REQUISITION_OVERAGE_PCT", Group: "Buying rules", Kind: settings.Decimal, Default: "10",
			Label:   "Orders may exceed their requisition by (percent)",
			Current: func() any { return ctl().RequisitionOveragePct },
		},
		settings.Setting{
			Key: "PROCUREMENT_CONTRACT_REMIND_DAYS", Group: "Buying rules", Kind: settings.List, Default: "60,30",
			Label:       "Remind about a contract this many days before it ends",
			Description: "Comma-separated days.",
			ConnectsTo:  "contracts",
			Current:     func() any { return ctl().ContractRemindDays },
		},
		settings.Setting{
			Key: "INVOICE_VARIANCE_TOLERANCE_PCT", Group: "Buying rules", Kind: settings.Decimal, Default: "2",
			Label:       "Invoices may differ from their order by (percent)",
			Description: "Beyond this an invoice needs a recorded variance resolution before it is approved.",
			Current:     func() any { return c.InvoiceVariancePct },
		},
		settings.Setting{
			Key: "OVER_RECEIPT_TOLERANCE_PCT", Group: "Buying rules", Kind: settings.Decimal, Default: "0",
			Label:       "Goods may be received over the ordered quantity by (percent)",
			Description: "Applies to items with no tolerance of their own.",
			Current:     func() any { return c.OverReceiptPct },
		},

		// Finance
		settings.Setting{
			Key: "PROCUREMENT_INVOICES_IN_FINANCE", Group: "Finance", Kind: settings.Bool, Default: "false",
			Label:       "Supplier bills are entered in Finance",
			Description: "On: new invoices cannot be created here; existing ones and supplier-portal submissions are unchanged.",
			Critical:    true,
			ConnectsTo:  "finance",
			Current:     func() any { return c.InvoicesInFinance },
		},
		settings.Setting{
			Key: "PROCUREMENT_LANDED_COSTS", Group: "Finance", Kind: settings.Bool, Default: "false",
			Label:       "Add freight, duty and other costs to the value of goods received",
			Description: "On: landed costs can be recorded and posted. Switch it on only after the Warehouse works out the cost of stock and Finance has chosen its account for landed costs not yet billed.",
			Critical:    true,
			ConnectsTo:  "warehouse",
			Current:     func() any { return c.LandedCosts },
		},
		settings.Setting{
			Key: "PROCUREMENT_BUDGETS_FROM_FINANCE", Group: "Budgets", Kind: settings.Bool, Default: "false",
			Label:       "Budgets are made in Finance",
			Description: "On: budgets cannot be created or deleted here. Budgets that come from Finance are always read-only here, whatever this says.",
			Critical:    true,
			ConnectsTo:  "finance",
			Current:     func() any { return c.BudgetsFromFinance },
		},
		settings.Setting{
			Key: "PROCUREMENT_FINANCE_PAYMENT_WRITEBACK_ENABLED", Group: "Finance", Kind: settings.Bool, Default: "false",
			Label:       "Mark invoices and orders paid when Finance pays them",
			Description: "Follow Finance's payment events and settle the matching invoice and purchase order.",
			Critical:    true,
			ConnectsTo:  "finance",
			Current:     func() any { return c.FinancePaymentWritebackEnabled },
		},
		settings.Setting{
			Key: "PROCUREMENT_FOLLOW_ITEMS", Group: "Finance", Kind: settings.Bool, Default: "false",
			Label:       "Stock items follow Finance's item list",
			Description: "Link, refresh and create Procurement items from Finance's stock items. After switching on, have Finance resend its list.",
			ConnectsTo:  "finance",
			Current:     func() any { return c.FollowItems },
		},
		settings.Setting{
			Key: "UOM_STRICT", Group: "Units of measure", Kind: settings.Bool, Default: "false",
			Label:       "Refuse units that do not convert to the item's unit",
			Description: "On: such a line is refused. Off: it is accepted at 1:1 and logged.",
			Current:     func() any { return c.UOMStrict },
		},
		settings.Setting{
			Key: "UNITS_REFRESH_INTERVAL", Group: "Units of measure", Kind: settings.Duration, Default: "15m",
			Label:      "Re-read Finance's units every",
			ConnectsTo: "finance",
			Current:    func() any { return c.UnitsRefresh },
		},

		// Fleet and Warehouse
		settings.Setting{
			Key: "PROCUREMENT_FLEET_FUEL_BRIDGE_ENABLED", Group: "Fleet and Warehouse", Kind: settings.Bool, Default: "false",
			Label:       "Turn approved Fleet fuel requests and purchase orders into requisitions",
			Description: "Each fuel request or purchase order Fleet approves becomes a requisition, once each, and Procurement's own desks approve it.",
			Critical:    true,
			ConnectsTo:  "fleet",
			Current:     func() any { return c.FleetFuelBridgeEnabled },
		},
		settings.Setting{
			Key: "PROCUREMENT_FLEET_FUEL_SINCE", Group: "Fleet and Warehouse", Kind: settings.Text,
			Label:       "Ignore fleet fuel requests older than",
			Description: "A date (YYYY-MM-DD) or time (RFC 3339, UTC). Set it to when the link was switched on. Unset: no cut-off.",
			ConnectsTo:  "fleet",
			Current: func() any {
				if c.FleetFuelSince.IsZero() {
					return ""
				}
				return c.FleetFuelSince.Format(time.RFC3339)
			},
		},
		settings.Setting{
			Key: "PROCUREMENT_LOW_STOCK_REQUISITIONS", Group: "Fleet and Warehouse", Kind: settings.Bool, Default: "false",
			Label:      "Raise a requisition when Warehouse reports low stock",
			ConnectsTo: "warehouse",
			Current:    func() any { return c.LowStockRequisitions },
		},
		settings.Setting{
			Key: "PROCUREMENT_LOW_STOCK_DEPT", Group: "Fleet and Warehouse", Kind: settings.Text,
			Label:       "Department charged for low-stock requisitions",
			Description: "Used when Warehouse names no department. For shared (General) stock the in-app setting lowstock.shared-department takes precedence when it is set.",
			ConnectsTo:  "warehouse",
			Current:     func() any { return c.LowStockDept },
		},

		// Alerts and suppliers
		settings.Setting{
			Key: "NOTIFY_DEFAULT_RECIPIENT", Group: "Alerts", Kind: settings.Text,
			Label:       "Send procurement alerts to",
			Description: "Used until the approvals desk is routed. Unset: such alerts are dropped.",
			Current:     func() any { return strings.TrimSpace(os.Getenv("NOTIFY_DEFAULT_RECIPIENT")) },
		},
		settings.Setting{
			Key: "SUPPLIER_PORTAL_URL", Group: "Alerts", Kind: settings.Address,
			Label:       "Supplier portal address",
			Description: "Messages to suppliers link to their records here. Unset: messages name the record without a link.",
			Current:     func() any { return strings.TrimRight(strings.TrimSpace(os.Getenv("SUPPLIER_PORTAL_URL")), "/") },
		},
		settings.Setting{
			Key: "EVENT_BUS_ENABLED", Group: "Integrations", Kind: settings.Bool, Default: "false",
			Label:       "Publish and follow events",
			Description: "Off: Procurement neither announces its records nor follows other tools' events.",
			Current:     func() any { return c.EventBusEnabled },
		},

		// Connections
		settings.Setting{Key: "UPSTREAM_FINANCE", Group: "Connections", Kind: settings.Address, ConnectsTo: "finance",
			Label: "Finance address", Description: "Item units are read from here. FINANCE_URL is the older name. Unset: built-in units only.",
			Current: func() any { return c.UpstreamFinance }},
		settings.Setting{Key: "UPSTREAM_ERP", Group: "Connections", Kind: settings.Address, ConnectsTo: "hr",
			Label: "HR address", Description: "Departments are read from HR here. ERP_URL is the older name. Unset: departments are typed in.",
			Current: func() any { return c.UpstreamERP }},
		settings.Setting{
			Key: "PROCUREMENT_DEPARTMENTS_FROM_HR", Group: "Connections", Kind: settings.Bool, Default: "false", ConnectsTo: "hr",
			Label:       "Only accept HR departments",
			Description: "On: a budget or requisition whose department is not in HR's list is refused. Off: any department name is accepted.",
			Current:     func() any { return c.DepartmentsFromHR },
		},
		settings.Setting{Key: "NOTIFICATIONS_URL", Group: "Connections", Kind: settings.Address, ConnectsTo: "platform",
			Label: "Notifications address", Description: "Unset: alerts are not sent.",
			Current: func() any { return c.NotificationsURL }},
		settings.Setting{Key: "KAFKA_BROKERS", Group: "Connections", Kind: settings.Address,
			Label: "Event bus", Current: func() any { return c.KafkaBrokers }},
		settings.Setting{Key: "S3_ENDPOINT", Group: "Connections", Kind: settings.Address,
			Label: "File storage address", Description: "Where attachments are kept. Unset: uploads are unavailable.",
			Current: func() any { return c.S3Endpoint }},
		settings.Setting{Key: "S3_BUCKET", Group: "Connections", Kind: settings.Text,
			Label: "File storage bucket", Current: func() any { return c.S3Bucket }},
		settings.Setting{Key: "CORS_ALLOWED_ORIGINS", Group: "Connections", Kind: settings.List,
			Label: "Web apps allowed to call Procurement", Description: "Older names of this variable are also read.",
			Current: func() any { return c.CORSAllowOrigin }},
	)
}

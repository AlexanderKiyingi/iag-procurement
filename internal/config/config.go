package config

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const devJWTSecret = "dev-insecure-change-me"

type Config struct {
	Environment     string
	ServiceName     string
	Port            string
	DatabaseURL     string
	RedisURL        string
	AutoMigrate     bool
	SeedOnStartup   bool
	SeedCacheTTL    time.Duration
	CORSAllowOrigin string

	// Central notifications service (iag-notifications) integration.
	// When NotificationsURL is empty, procurement falls back to a Noop
	// dispatcher so local dev does not require auth + notifications to
	// be running. In production, the four NOTIFICATIONS_* env vars are
	// required and procurement uses an OAuth2 client_credentials token
	// (minted from AuthTokenURL) to call POST /v1/dispatch.
	NotificationsURL          string
	NotificationsClientID     string
	NotificationsClientSecret string
	NotificationsAudience     string
	AuthTokenURL              string
	ServiceClientID           string
	ServiceClientSecret       string
	// UpstreamFinance is Finance's base URL (UPSTREAM_FINANCE or FINANCE_URL, no
	// /v1). Procurement reads the unit list from it with the service token.
	// Unset = built-in unit list only.
	UpstreamFinance string
	// UnitsRefresh is how often that list is re-read (UNITS_REFRESH_INTERVAL, default 15m).
	UnitsRefresh time.Duration

	SignalRedisChannel string

	JWTSecret            string
	JWTTTL               time.Duration
	DefaultAdminPassword string

	KafkaBrokers          []string
	EventBusEnabled       bool
	KafkaCommercialTopic  string
	KafkaSupplyChainTopic string
	KafkaOperationsTopic  string
	// LowStockRequisitions: warehouse low-stock reports raise restock
	// requisitions (PROCUREMENT_LOW_STOCK_REQUISITIONS=true). Off by default.
	LowStockRequisitions bool
	// LowStockDept is charged when the warehouse names no using department.
	LowStockDept string
	// FollowItems: finance.stock_item.* links, refreshes and creates
	// procurement items (PROCUREMENT_FOLLOW_ITEMS=true). Finance owns every
	// stock item. Off by default; switch on, then have finance resend its
	// list (POST /v1/admin/stock-items/republish on finance).
	FollowItems bool
	// InvoicesInFinance: supplier bills are entered in Finance (accounts
	// payable), so POST /api/v1/invoices answers 409
	// (PROCUREMENT_INVOICES_IN_FINANCE=true). Reads, edits of existing
	// invoices and supplier-portal submissions are unchanged. Off by default.
	InvoicesInFinance bool

	// LandedCosts: freight, duty and the like can be added to the value of
	// goods received (PROCUREMENT_LANDED_COSTS=true). Off by default: the
	// warehouse must be valuing stock first, and finance must have an account
	// for costs not billed yet.
	LandedCosts bool

	// BudgetsFromFinance: budgets are made in Finance; POST and DELETE /budgets
	// are refused (PROCUREMENT_BUDGETS_FROM_FINANCE).
	BudgetsFromFinance bool
	// UpstreamERP is HR's base URL (UPSTREAM_ERP or ERP_URL). Set, the
	// department picker and the department check read HR's departments.
	UpstreamERP string
	// DepartmentsFromHR refuses a budget or requisition department that is not
	// in HR's list (PROCUREMENT_DEPARTMENTS_FROM_HR=true). Off by default:
	// match the existing department names to HR's first.
	DepartmentsFromHR bool
	// UOMStrict refuses a line unit that does not convert to the item's base
	// unit (UOM_STRICT=true). Off, it is accepted at factor 1 and logged.
	UOMStrict bool

	KafkaFleetTopic       string
	KafkaFinanceTopic     string
	KafkaConsumerGroup    string
	KafkaSupplyChainGroup string
	KafkaOperationsGroup  string
	KafkaFleetGroup       string
	KafkaFinanceGroup     string
	KafkaVendorSyncGroup  string
	// KafkaQualityTopic / Group: quality-control's qc.supplier.scorecard.
	KafkaQualityTopic string
	KafkaQualityGroup string

	// FinancePaymentWritebackEnabled subscribes procurement to iag.finance and
	// reflects finance.payment.made (AP) settlements back onto the originating
	// invoice + PO. Default false keeps the consumer off until enabled via
	// PROCUREMENT_FINANCE_PAYMENT_WRITEBACK_ENABLED.
	FinancePaymentWritebackEnabled bool

	// FleetFuelBridgeEnabled subscribes procurement to iag.fleet and turns an
	// approved fleet fuel request (fleet.fuel.request_approved) into a sourcing
	// requisition, idempotent on (origin_system=fleet, origin_ref=requestId).
	// Default false keeps the consumer off until the bridge is rolled out. Set
	// via PROCUREMENT_FLEET_FUEL_BRIDGE_ENABLED.
	FleetFuelBridgeEnabled bool
	// FleetFuelSince skips live fleet fuel events older than it
	// (PROCUREMENT_FLEET_FUEL_SINCE, RFC 3339 or YYYY-MM-DD in UTC). Set it to
	// the moment the bridge is switched on: older requests arrive as history
	// snapshots, dated and budgeted in their own month. Zero = no cut-off.
	FleetFuelSince time.Time

	// AuthMode is "jwt" (platform Bearer+aud, production default) or "legacy"
	// (local DB-backed users + HS256, kept for the standalone procurement app
	// and integration tests). The pre-cutover "gateway" header-trust path has
	// been removed.
	AuthMode  string
	JWTIssuer string
	JWKSURL   string
	Audience  string

	// ApprovalThreshold is the PO total at/above which a purchase order is
	// created as "Pending Approval"; below it the PO is auto-"Approved" (and an
	// awarded RFQ becomes an approved draft PO). 0 (the default) means every PO
	// requires approval. Set via PROCUREMENT_APPROVAL_THRESHOLD.
	ApprovalThreshold float64

	// RequireTieredApproval enforces the amount-band approval matrix: when true,
	// requisitions can only reach "approved" through POST /requisitions/:id/approve
	// (which collects the per-tier signatures), and a direct PATCH status=approved
	// is rejected. Default false keeps the legacy flat PATCH path working so the
	// feature can be rolled out before the UI adopts the new endpoint. Set via
	// PROCUREMENT_REQUIRE_TIERED_APPROVAL.
	RequireTieredApproval bool

	// InvoiceVariancePct is the percentage by which an invoice may differ from
	// its purchase order total and still be approved without a recorded
	// variance resolution. Default 2.0. Set via INVOICE_VARIANCE_TOLERANCE_PCT.
	InvoiceVariancePct float64

	// OverReceiptPct is how far over the ordered quantity goods may be
	// received, in percent, for items with no percentage of their own.
	// Default 0. Set via OVER_RECEIPT_TOLERANCE_PCT.
	OverReceiptPct float64

	// PeriodCloseEnabled turns on the daily background job that closes budgets
	// whose period_end has passed. PeriodClosePolicy is the policy it applies
	// ("lapse" releases open encumbrances, "carry" retains them).
	PeriodCloseEnabled bool
	PeriodClosePolicy  string
	// ApprovalChainsFromDB moves the requisition desk chains onto platform-go's
	// chainstore: versions, a change log, draft then confirm, desks held by
	// group, and the shared admin API. Off by default. APPROVAL_CHAINS_FROM_DB.
	ApprovalChainsFromDB bool
	// S3-compatible object storage for procurement attachments (supplier
	// invoices, delivery notes). Unset means uploads are unavailable rather
	// than silently written somewhere ephemeral.
	S3Endpoint        string
	S3Region          string
	S3Bucket          string
	S3AccessKeyID     string
	S3SecretAccessKey string
	S3UseSSL          bool
}

func Load() (*Config, error) {
	_ = godotenv.Load()

	env := strings.ToLower(strings.TrimSpace(getenv("ENVIRONMENT", "development")))
	if env != "development" && env != "staging" && env != "production" {
		return nil, fmt.Errorf("ENVIRONMENT must be development, staging, or production")
	}

	ttl := 30 * time.Second
	if s := os.Getenv("SEED_CACHE_TTL_SECONDS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			ttl = time.Duration(n) * time.Second
		}
	}

	jwtTTL := 72 * time.Hour
	if s := os.Getenv("JWT_TTL_HOURS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			jwtTTL = time.Duration(n) * time.Hour
		}
	}

	seedDefault := "true"
	if env == "production" {
		seedDefault = "false"
	}

	authMode := strings.ToLower(strings.TrimSpace(getenv("AUTH_MODE", "jwt")))
	switch authMode {
	case "jwt", "legacy":
	default:
		return nil, fmt.Errorf("AUTH_MODE must be jwt or legacy (got %q)", authMode)
	}

	jwtSecret := getenv("JWT_SECRET", devJWTSecret)
	if jwtSecret == devJWTSecret && env == "development" {
		log.Printf("config: using default JWT_SECRET (set JWT_SECRET in production)")
	}

	c := &Config{
		Environment:     env,
		ServiceName:     getenv("SERVICE_NAME", "procurement"),
		Port:            getenv("PORT", "4009"),
		DatabaseURL:     strings.TrimSpace(os.Getenv("DATABASE_URL")),
		RedisURL:        getenv("REDIS_URL", "redis://127.0.0.1:6379/0"),
		AutoMigrate:     getenv("AUTO_MIGRATE", "true") != "false",
		SeedOnStartup:   getenv("SEED_ON_STARTUP", seedDefault) == "true",
		SeedCacheTTL:    ttl,
		CORSAllowOrigin: corsAllowOrigin(),

		NotificationsURL:          strings.TrimSpace(os.Getenv("NOTIFICATIONS_URL")),
		NotificationsClientID:     strings.TrimSpace(os.Getenv("NOTIFICATIONS_CLIENT_ID")),
		NotificationsClientSecret: os.Getenv("NOTIFICATIONS_CLIENT_SECRET"),
		NotificationsAudience:     getenv("NOTIFICATIONS_AUDIENCE", "iag.notifications"),
		AuthTokenURL:              strings.TrimSpace(os.Getenv("AUTH_TOKEN_URL")),
		ServiceClientID:           strings.TrimSpace(getenv("SERVICE_CLIENT_ID", "iag-procurement")),
		ServiceClientSecret:       os.Getenv("SERVICE_CLIENT_SECRET"),
		UpstreamFinance:           strings.TrimSpace(getenv("UPSTREAM_FINANCE", os.Getenv("FINANCE_URL"))),
		UnitsRefresh:              durationEnv("UNITS_REFRESH_INTERVAL", 15*time.Minute),

		SignalRedisChannel: getenv("SIGNAL_REDIS_CHANNEL", "procurement:signals"),

		JWTSecret:            jwtSecret,
		JWTTTL:               jwtTTL,
		DefaultAdminPassword: os.Getenv("DEFAULT_ADMIN_PASSWORD"),

		KafkaBrokers:          parseBrokers(os.Getenv("KAFKA_BROKERS")),
		EventBusEnabled:       strings.EqualFold(os.Getenv("EVENT_BUS_ENABLED"), "true"),
		KafkaCommercialTopic:  getenv("KAFKA_COMMERCIAL_TOPIC", "iag.commercial"),
		KafkaSupplyChainTopic: getenv("KAFKA_SUPPLY_CHAIN_TOPIC", "iag.supply-chain"),
		KafkaOperationsTopic:  getenv("KAFKA_OPERATIONS_TOPIC", "iag.operations"),
		LowStockRequisitions:  strings.EqualFold(os.Getenv("PROCUREMENT_LOW_STOCK_REQUISITIONS"), "true"),
		LowStockDept:          strings.TrimSpace(os.Getenv("PROCUREMENT_LOW_STOCK_DEPT")),
		FollowItems:           strings.EqualFold(strings.TrimSpace(os.Getenv("PROCUREMENT_FOLLOW_ITEMS")), "true"),
		InvoicesInFinance:     strings.EqualFold(strings.TrimSpace(os.Getenv("PROCUREMENT_INVOICES_IN_FINANCE")), "true"),
		LandedCosts:           strings.EqualFold(strings.TrimSpace(os.Getenv("PROCUREMENT_LANDED_COSTS")), "true"),
		BudgetsFromFinance:    strings.EqualFold(strings.TrimSpace(os.Getenv("PROCUREMENT_BUDGETS_FROM_FINANCE")), "true"),
		UpstreamERP:           strings.TrimSpace(getenv("UPSTREAM_ERP", os.Getenv("ERP_URL"))),
		DepartmentsFromHR:     strings.EqualFold(strings.TrimSpace(os.Getenv("PROCUREMENT_DEPARTMENTS_FROM_HR")), "true"),
		UOMStrict:             strings.EqualFold(strings.TrimSpace(os.Getenv("UOM_STRICT")), "true"),
		KafkaFleetTopic:       getenv("KAFKA_FLEET_TOPIC", "iag.fleet"),
		KafkaFinanceTopic:     getenv("KAFKA_FINANCE_TOPIC", "iag.finance"),
		KafkaConsumerGroup:    getenv("KAFKA_CONSUMER_GROUP", "iag.procurement.commercial"),
		KafkaSupplyChainGroup: getenv("KAFKA_SUPPLY_CHAIN_GROUP", "iag.procurement.supply-chain"),
		KafkaOperationsGroup:  getenv("KAFKA_OPERATIONS_GROUP", "iag.procurement.operations"),
		KafkaFleetGroup:       getenv("KAFKA_FLEET_GROUP", "iag.procurement.fleet"),
		KafkaFinanceGroup:     getenv("KAFKA_FINANCE_GROUP", "iag.procurement.finance"),
		KafkaVendorSyncGroup:  getenv("KAFKA_VENDOR_SYNC_GROUP", "iag.procurement.vendor-sync"),
		KafkaQualityTopic:     getenv("KAFKA_QUALITY_TOPIC", "iag.quality"),
		KafkaQualityGroup:     getenv("KAFKA_QUALITY_GROUP", "iag.procurement.quality"),

		FleetFuelBridgeEnabled:         strings.EqualFold(os.Getenv("PROCUREMENT_FLEET_FUEL_BRIDGE_ENABLED"), "true"),
		FinancePaymentWritebackEnabled: strings.EqualFold(os.Getenv("PROCUREMENT_FINANCE_PAYMENT_WRITEBACK_ENABLED"), "true"),

		AuthMode:  authMode,
		JWTIssuer: getenv("JWT_ISSUER", "http://localhost:3001"),
		JWKSURL:   getenv("JWKS_URL", "http://127.0.0.1:3001/.well-known/jwks.json"),
		Audience:  getenv("AUDIENCE", "iag.procurement"),

		ApprovalThreshold: parseFloat(os.Getenv("PROCUREMENT_APPROVAL_THRESHOLD"), 0),

		RequireTieredApproval: strings.EqualFold(os.Getenv("PROCUREMENT_REQUIRE_TIERED_APPROVAL"), "true"),

		InvoiceVariancePct: parseFloat(os.Getenv("INVOICE_VARIANCE_TOLERANCE_PCT"), 2.0),
		OverReceiptPct:     parseFloat(os.Getenv("OVER_RECEIPT_TOLERANCE_PCT"), 0),

		PeriodCloseEnabled:   strings.EqualFold(os.Getenv("PROCUREMENT_PERIOD_CLOSE_ENABLED"), "true"),
		ApprovalChainsFromDB: strings.EqualFold(os.Getenv("APPROVAL_CHAINS_FROM_DB"), "true"),
		PeriodClosePolicy:    strings.ToLower(getenv("PROCUREMENT_PERIOD_CLOSE_POLICY", "lapse")),
		S3Endpoint:           getenv("S3_ENDPOINT", ""),
		// "auto" matches Cloudflare R2 and the rest of the platform.
		S3Region:          getenv("S3_REGION", "auto"),
		S3Bucket:          getenv("S3_BUCKET", ""),
		S3AccessKeyID:     getenv("S3_ACCESS_KEY_ID", ""),
		S3SecretAccessKey: getenv("S3_SECRET_ACCESS_KEY", ""),
		// Only a literal "false" disables TLS, so a typo fails safe.
		S3UseSSL: !strings.EqualFold(getenv("S3_USE_SSL", "true"), "false"),
	}

	if c.DatabaseURL == "" {
		return nil, fmt.Errorf("DATABASE_URL is required")
	}
	since, err := parseSince(os.Getenv("PROCUREMENT_FLEET_FUEL_SINCE"))
	if err != nil {
		return nil, err
	}
	c.FleetFuelSince = since
	if c.AuthTokenURL == "" {
		c.AuthTokenURL = strings.TrimRight(c.JWTIssuer, "/") + "/oauth/token"
	}
	return c, c.Validate()
}

func (c *Config) Validate() error {
	if c.AuthMode == "jwt" {
		if c.JWKSURL == "" {
			return fmt.Errorf("AUTH_MODE=jwt requires JWKS_URL")
		}
		if c.Audience == "" {
			return fmt.Errorf("AUTH_MODE=jwt requires AUDIENCE (e.g. iag.procurement)")
		}
	}
	if c.Environment == "production" && c.AuthMode != "jwt" {
		return fmt.Errorf("AUTH_MODE must be jwt in production (got %q)", c.AuthMode)
	}
	if c.Environment == "production" && c.AuthMode == "legacy" {
		if c.JWTSecret == "" || c.JWTSecret == devJWTSecret {
			return fmt.Errorf("production legacy auth requires JWT_SECRET (not the dev default)")
		}
		if len(c.JWTSecret) < 32 {
			return fmt.Errorf("production JWT_SECRET must be at least 32 characters")
		}
	}
	if c.Environment == "production" && c.SeedOnStartup && c.AuthMode == "legacy" {
		if len(c.DefaultAdminPassword) < 12 {
			return fmt.Errorf("production with SEED_ON_STARTUP=true requires DEFAULT_ADMIN_PASSWORD (min 12 chars)")
		}
	}
	if c.Environment == "production" && hasWildcardCORS(c.CORSAllowOrigin) {
		return fmt.Errorf("CORS allowlist must not include '*' in production")
	}
	return nil
}

func corsAllowOrigin() string {
	for _, key := range []string{"CORS_ALLOWED_ORIGINS", "CORS_ALLOW_ORIGIN", "CORS_ORIGIN", "ALLOWED_ORIGINS", "CORS_ORIGINS"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return "http://localhost:3000,http://localhost:5173"
}

func hasWildcardCORS(allowed string) bool {
	if allowed == "*" {
		return true
	}
	for _, o := range strings.Split(allowed, ",") {
		if strings.TrimSpace(o) == "*" {
			return true
		}
	}
	return false
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func parseFloat(s string, def float64) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return def
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return def
	}
	return v
}

func parseBrokers(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// parseSince reads PROCUREMENT_FLEET_FUEL_SINCE. A value that does not parse
// is an error rather than "no cut-off", which would replay all of history.
func parseSince(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("PROCUREMENT_FLEET_FUEL_SINCE=%q: use RFC 3339 (2026-12-20T09:00:00Z) or YYYY-MM-DD", raw)
}

// durationEnv reads a Go duration ("15m"); unset, invalid or non-positive gives def.
func durationEnv(key string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(strings.TrimSpace(os.Getenv(key))); err == nil && d > 0 {
		return d
	}
	return def
}

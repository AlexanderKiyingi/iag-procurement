package repo

import (
	"context"
	"encoding/base64"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/lpo"
)

// Supplier rules that someone may want to change without a deploy. Every one
// has a default here, so an empty supplier_settings table means "as shipped":
// documents only warn, no supplier email goes out, no reminder is sent.
const (
	SettingComplianceMode     = "compliance_mode"      // warn | block
	SettingComplianceWarnDays = "compliance_warn_days" // days before expiry
	SettingMessageTestAddress = "message_test_address" // redirect every supplier email here
	SettingRemindersOn        = "reminders_enabled"
	SettingRemindAfterDays    = "reminder_after_days"    // working days
	SettingEscalateAfterDays  = "reminder_escalate_days" // working days
	settingMessagePrefix      = "message."               // message.<type> = on|off
)

type settingKind int

const (
	kindChoiceWarnBlock settingKind = iota
	kindPositiveInt
	kindOnOff
	kindEmail
	kindLine     // one line of text
	kindText     // an address
	kindLongText // conditions of purchase
	kindVAT
	kindLogo
)

type settingDef struct {
	key, def string
	kind     settingKind
}

// SupplierMessageTypes are the supplier emails of plan 4.3, each switched on
// by its own setting message.<type>.
var SupplierMessageTypes = []string{
	"tender_invited", "tender_deadline_changed", "tender_closing_soon", "tender_decided",
	"order_approved", "order_changed", "order_cancelled", MsgOrderLPO,
	"invoice_accepted", "invoice_returned", "invoice_paid",
}

func supplierSettingDefs() map[string]settingDef {
	defs := map[string]settingDef{
		SettingComplianceMode:     {SettingComplianceMode, "warn", kindChoiceWarnBlock},
		SettingComplianceWarnDays: {SettingComplianceWarnDays, "30", kindPositiveInt},
		SettingMessageTestAddress: {SettingMessageTestAddress, "", kindEmail},
		SettingRemindersOn:        {SettingRemindersOn, "off", kindOnOff},
		SettingRemindAfterDays:    {SettingRemindAfterDays, "2", kindPositiveInt},
		SettingEscalateAfterDays:  {SettingEscalateAfterDays, "5", kindPositiveInt},
	}
	for _, t := range SupplierMessageTypes {
		k := settingMessagePrefix + t
		def := "off"
		if t == MsgOrderLPO {
			def = "on" // sent only when a buyer presses "Email LPO"
		}
		defs[k] = settingDef{k, def, kindOnOff}
	}
	for _, d := range lpoSettingDefs() {
		defs[d.key] = d
	}
	return defs
}

// SupplierSetting is one rule with its current and shipped values.
type SupplierSetting struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Default string `json:"default"`
}

func normalizeSetting(d settingDef, v string) (string, error) {
	v = strings.TrimSpace(v)
	switch d.kind {
	case kindLine:
		return cleanText(d.key, v, 200, true)
	case kindText:
		return cleanText(d.key, v, 500, false)
	case kindLongText:
		return cleanText(d.key, v, 6000, false)
	case kindVAT:
		v = strings.ToLower(v)
		if v != "" && lpo.VATText(v) == "" {
			return "", fmt.Errorf("%w: %s must be inclusive, exclusive, exempt or blank", ErrInvalidArgument, d.key)
		}
	case kindLogo:
		if v == "" {
			return "", nil
		}
		mime, img, err := decodeLogo(v)
		if err != nil {
			return "", err
		}
		return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img), nil
	case kindChoiceWarnBlock:
		v = strings.ToLower(v)
		if v != "warn" && v != "block" {
			return "", fmt.Errorf("%w: %s must be warn or block", ErrInvalidArgument, d.key)
		}
	case kindPositiveInt:
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 3650 {
			return "", fmt.Errorf("%w: %s must be a whole number of days, 1 or more", ErrInvalidArgument, d.key)
		}
	case kindOnOff:
		switch strings.ToLower(v) {
		case "on", "true", "yes", "1":
			v = "on"
		case "off", "false", "no", "0", "":
			v = "off"
		default:
			return "", fmt.Errorf("%w: %s must be on or off", ErrInvalidArgument, d.key)
		}
	case kindEmail:
		if v != "" && (!strings.Contains(v, "@") || strings.ContainsAny(v, " ,;")) {
			return "", fmt.Errorf("%w: %s must be one email address, or blank", ErrInvalidArgument, d.key)
		}
	}
	return v, nil
}

type pgQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// supplierSetting returns the stored value of a setting, or its default.
func supplierSetting(ctx context.Context, q pgQuerier, key string) (string, error) {
	var v string
	err := q.QueryRow(ctx, `SELECT value FROM supplier_settings WHERE key = $1`, key).Scan(&v)
	if err == nil {
		return v, nil
	}
	if d, ok := supplierSettingDefs()[key]; ok {
		return d.def, nil
	}
	return "", nil
}

func supplierSettingInt(ctx context.Context, q pgQuerier, key string) (int, error) {
	v, err := supplierSetting(ctx, q, key)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		n, _ = strconv.Atoi(supplierSettingDefs()[key].def)
	}
	return n, nil
}

func supplierSettingOn(ctx context.Context, q pgQuerier, key string) (bool, error) {
	v, err := supplierSetting(ctx, q, key)
	return v == "on", err
}

// ListSupplierSettings returns every supplier rule with its current value.
func (p *Procurement) ListSupplierSettings(ctx context.Context) ([]SupplierSetting, error) {
	rows, err := p.pool.Query(ctx, `SELECT key, value FROM supplier_settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stored := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		stored[k] = v
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []SupplierSetting
	for k, d := range supplierSettingDefs() {
		v, ok := stored[k]
		if !ok {
			v = d.def
		}
		out = append(out, SupplierSetting{Key: k, Value: v, Default: d.def})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// PutSupplierSettings changes the named rules (key -> value) in one go. An
// unknown key or a bad value changes nothing.
func (p *Procurement) PutSupplierSettings(ctx context.Context, changes map[string]string, by string) ([]SupplierSetting, error) {
	defs := supplierSettingDefs()
	clean := map[string]string{}
	for k, v := range changes {
		d, ok := defs[k]
		if !ok {
			return nil, fmt.Errorf("%w: %s is not a supplier setting", ErrInvalidArgument, k)
		}
		nv, err := normalizeSetting(d, v)
		if err != nil {
			return nil, err
		}
		clean[k] = nv
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	for k, v := range clean {
		if _, err := tx.Exec(ctx, `
			INSERT INTO supplier_settings (key, value, updated_by, updated_at) VALUES ($1,$2,$3, now())
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_by = EXCLUDED.updated_by, updated_at = now()`,
			k, v, by); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,'update',$2,$3)`,
			auditName(by), k, auditedSetting(k, v)); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return p.ListSupplierSettings(ctx)
}

// auditedSetting words a change for the audit trail, without the picture itself.
func auditedSetting(key, v string) string {
	if key == SettingLPOLogo {
		if v == "" {
			return "logo removed"
		}
		return "logo changed"
	}
	return "supplier setting set to " + v
}

func auditName(u string) string {
	if strings.TrimSpace(u) == "" {
		return "unknown"
	}
	return u
}

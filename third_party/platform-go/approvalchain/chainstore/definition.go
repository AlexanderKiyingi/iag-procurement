package chainstore

import (
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
)

// Version statuses.
const (
	StatusDraft     = "draft"
	StatusActive    = "active"
	StatusRetired   = "retired"
	StatusDiscarded = "discarded"
)

// Definition is one stored version of a chain, in the shape the admin screen
// edits. On input only the chain settings and desks are read; the rest is
// filled in by the store.
type Definition struct {
	Key                  string     `json:"key"`
	Version              int        `json:"version"`
	Status               string     `json:"status"`
	Label                string     `json:"label"`
	TerminalLabel        string     `json:"terminalLabel"`
	AllowAutoApprove     bool       `json:"allowAutoApprove"`
	NoSuccessiveApprover bool       `json:"noSuccessiveApprover"`
	NoRepeatApprover     bool       `json:"noRepeatApprover"`
	MovesMoney           bool       `json:"movesMoney"`
	Note                 string     `json:"note,omitempty"`
	DraftedBy            string     `json:"draftedBy,omitempty"`
	DraftedAt            time.Time  `json:"draftedAt"`
	ConfirmedBy          string     `json:"confirmedBy,omitempty"`
	ConfirmedAt          *time.Time `json:"confirmedAt,omitempty"`
	Desks                []DeskDef  `json:"desks"`
}

// DeskDef is one desk of a stored chain.
type DeskDef struct {
	Key            string   `json:"key"`
	Label          string   `json:"label"`
	Groups         []string `json:"groups"`
	RolePatterns   []string `json:"rolePatterns,omitempty"`
	Measure        string   `json:"measure,omitempty"`
	MinValue       float64  `json:"minValue"`
	RequiredPerm   string   `json:"requiredPerm,omitempty"`
	ActionLabel    string   `json:"actionLabel,omitempty"`
	StatusLabel    string   `json:"statusLabel,omitempty"`
	ScopeBy        string   `json:"scopeBy,omitempty"`
	AllowRequester bool     `json:"allowRequester,omitempty"`
	// Skippable lets a request leave this desk out (Options.Skip). The engine
	// does not check skips; the service asks Store.Skippable before opening.
	Skippable bool `json:"skippable,omitempty"`
}

// FromChain turns a code-defined chain into a definition.
func FromChain(c approvalchain.Chain) Definition {
	d := Definition{
		Key:                  strings.TrimSpace(c.Key),
		Label:                c.Label,
		TerminalLabel:        c.TerminalLabel,
		AllowAutoApprove:     c.AllowAutoApprove,
		NoSuccessiveApprover: c.NoSuccessiveApprover,
		NoRepeatApprover:     c.NoRepeatApprover,
		Desks:                make([]DeskDef, 0, len(c.Desks)),
	}
	for _, k := range c.Desks {
		d.Desks = append(d.Desks, DeskDef{
			Key: string(k.Key), Label: k.Label,
			Groups:       append([]string{}, k.Groups...),
			RolePatterns: append([]string(nil), k.RolePatterns...),
			Measure:      k.Measure, MinValue: k.MinAmount, RequiredPerm: k.RequiredPerm,
			ActionLabel: k.ActionLabel, StatusLabel: k.StatusLabel, ScopeBy: k.ScopeBy,
			AllowRequester: k.AllowRequester,
		})
	}
	return d.normalised()
}

// toChain builds the engine chain under the given key.
func (d Definition) toChain(key string) approvalchain.Chain {
	c := approvalchain.Chain{
		Key:                  key,
		Label:                d.Label,
		TerminalLabel:        d.TerminalLabel,
		AllowAutoApprove:     d.AllowAutoApprove,
		NoSuccessiveApprover: d.NoSuccessiveApprover,
		NoRepeatApprover:     d.NoRepeatApprover,
	}
	for _, k := range d.Desks {
		c.Desks = append(c.Desks, approvalchain.Desk{
			Key: approvalchain.DeskKey(k.Key), Label: k.Label,
			Groups:       append([]string(nil), k.Groups...),
			RolePatterns: append([]string(nil), k.RolePatterns...),
			Measure:      k.Measure, MinAmount: k.MinValue, RequiredPerm: k.RequiredPerm,
			ActionLabel: k.ActionLabel, StatusLabel: k.StatusLabel, ScopeBy: k.ScopeBy,
			AllowRequester: k.AllowRequester,
		})
	}
	if strings.TrimSpace(c.Label) == "" {
		c.Label = d.summary()
	}
	return c
}

// summary is "Accounts Assistant → CFO → Paid", used when no label is set.
func (d Definition) summary() string {
	parts := make([]string, 0, len(d.Desks)+1)
	for _, k := range d.Desks {
		parts = append(parts, firstNonBlank(k.Label, k.Key))
	}
	parts = append(parts, firstNonBlank(d.TerminalLabel, "Approved"))
	return strings.Join(parts, " → ")
}

// normalised trims text and drops blank list entries, so two definitions that
// differ only in spacing are stored the same.
func (d Definition) normalised() Definition {
	d.Label = strings.TrimSpace(d.Label)
	d.TerminalLabel = strings.TrimSpace(d.TerminalLabel)
	desks := make([]DeskDef, 0, len(d.Desks))
	for _, k := range d.Desks {
		k.Key = strings.TrimSpace(k.Key)
		k.Label = strings.TrimSpace(k.Label)
		k.Groups = cleanList(k.Groups)
		k.RolePatterns = cleanList(k.RolePatterns)
		k.Measure = strings.TrimSpace(k.Measure)
		if k.Measure == approvalchain.MeasureAmount {
			k.Measure = ""
		}
		k.RequiredPerm = strings.TrimSpace(k.RequiredPerm)
		k.ActionLabel = strings.TrimSpace(k.ActionLabel)
		k.StatusLabel = strings.TrimSpace(k.StatusLabel)
		k.ScopeBy = strings.TrimSpace(k.ScopeBy)
		desks = append(desks, k)
	}
	d.Desks = desks
	return d
}

func cleanList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := map[string]bool{}
	for _, v := range in {
		v = strings.TrimSpace(v)
		if v == "" || seen[strings.ToLower(v)] {
			continue
		}
		seen[strings.ToLower(v)] = true
		out = append(out, v)
	}
	return out
}

func firstNonBlank(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

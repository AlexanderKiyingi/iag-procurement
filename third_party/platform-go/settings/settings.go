// Package settings lets a service describe its own settings (the on/off
// switches, links to other tools and other values it reads from its
// environment) so IAG Admin can show every tool's settings on one page.
//
// Each setting is declared once, next to the code that uses it:
//
//	reg := settings.New("iag-production",
//		settings.Setting{
//			Key:         "AUTO_WAREHOUSE_ON_RUN_COMPLETE",
//			Label:       "Post finished goods to Warehouse when a run completes",
//			Group:       "Warehouse",
//			Kind:        settings.Bool,
//			Default:     "false",
//			ConnectsTo:  "warehouse",
//			Current:     func() any { return cfg.AutoWarehouseOnRunComplete },
//		},
//	)
//	admin.GET("/settings", gin.WrapF(reg.Handler()))
//
// Current reports the value the service is actually using (after its own
// parsing and defaults), so the page never claims a switch is on when the
// service reads it as off. Whether the variable is set on the deployment is
// read separately, to tell "set on Railway" from "built-in default".
//
// This is phase 1 (read only). Secrets are never reported, only whether they
// are set; addresses lose any user:password and query string.
package settings

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

// Kind is how the console shows and checks a value.
type Kind string

const (
	Bool     Kind = "bool"
	Int      Kind = "int"
	Decimal  Kind = "decimal"
	Text     Kind = "text"
	Choice   Kind = "choice"   // one of Choices
	Emails   Kind = "emails"   // comma-separated addresses
	List     Kind = "list"     // comma-separated values
	Duration Kind = "duration" // Go duration or a number of the unit in Label
	Address  Kind = "address"  // URL or host of another tool or outside system
	Secret   Kind = "secret"   // never reported; only whether it is set
)

var kinds = map[Kind]bool{Bool: true, Int: true, Decimal: true, Text: true, Choice: true, Emails: true, List: true, Duration: true, Address: true, Secret: true}

// Applies says when a change to the setting takes effect.
type Applies string

const (
	// NextDeploy: read once at start-up. The default, and true of almost
	// every setting today.
	NextDeploy Applies = "next-deploy"
	// Live: read while running, so a change applies without a restart.
	Live Applies = "live"
)

// Need is a setting this one depends on in another tool, e.g. Production's
// posting to Warehouse needs Warehouse's costing on. The console checks it
// against that tool's own report and warns when they disagree.
type Need struct {
	Tool  string `json:"tool"`  // tool id, e.g. "warehouse"
	Key   string `json:"key"`   // that tool's setting key
	Value string `json:"value"` // the value it must have, e.g. "true"
	Why   string `json:"why,omitempty"`
}

// Setting is one declared setting.
type Setting struct {
	Key         string
	Label       string // plain-English name
	Description string // one line on what it does
	Group       string // feature it belongs to, e.g. "Payments"
	Kind        Kind
	Default     string // the built-in value when the variable is not set
	Choices     []string
	Applies     Applies // empty = NextDeploy
	// Critical: changing it moves money, posts to the ledger, pays people or
	// emails customers. The console asks for extra confirmation (phase 4).
	Critical bool
	// ConnectsTo is the tool this setting links to, if any ("warehouse",
	// "finance", ...). Settings with it are listed on the Connections tab.
	ConnectsTo string
	Needs      []Need
	// Current returns the value in use. Not called for secrets.
	Current func() any
}

// Value is a setting as reported to the console.
type Value struct {
	Key         string   `json:"key"`
	Label       string   `json:"label"`
	Description string   `json:"description,omitempty"`
	Group       string   `json:"group"`
	Kind        Kind     `json:"kind"`
	Default     string   `json:"default,omitempty"`
	Choices     []string `json:"choices,omitempty"`
	Applies     Applies  `json:"applies"`
	Critical    bool     `json:"critical,omitempty"`
	ConnectsTo  string   `json:"connectsTo,omitempty"`
	Needs       []Need   `json:"needs,omitempty"`
	// Value is what the service uses now; absent for secrets.
	Value any `json:"value,omitempty"`
	// IsSet: the variable is set (non-empty) on the deployment.
	IsSet bool `json:"isSet"`
	// Source is "deployment" when set there, else "default".
	Source string `json:"source"`
}

// Report is the GET /admin/settings answer.
type Report struct {
	Service     string    `json:"service"`
	GeneratedAt time.Time `json:"generatedAt"`
	Settings    []Value   `json:"settings"`
}

// Registry is a service's declared settings.
type Registry struct {
	service   string
	settings  []Setting
	lookupEnv func(string) (string, bool)
	now       func() time.Time
}

// New declares a service's settings. It panics on a declaration mistake
// (duplicate or empty key, missing label, group or Current, unknown kind) so
// the mistake fails the service's tests and start-up, not the admin page.
func New(service string, list ...Setting) *Registry {
	r := &Registry{service: service, lookupEnv: os.LookupEnv, now: time.Now}
	if err := r.add(list); err != nil {
		panic("settings: " + err.Error())
	}
	return r
}

// Add declares more settings, e.g. from another package of the service.
func (r *Registry) Add(list ...Setting) *Registry {
	if err := r.add(list); err != nil {
		panic("settings: " + err.Error())
	}
	return r
}

func (r *Registry) add(list []Setting) error {
	seen := map[string]bool{}
	for _, s := range r.settings {
		seen[s.Key] = true
	}
	for _, s := range list {
		switch {
		case strings.TrimSpace(s.Key) == "":
			return fmt.Errorf("a setting has no key")
		case seen[s.Key]:
			return fmt.Errorf("%s is declared twice", s.Key)
		case strings.TrimSpace(s.Label) == "":
			return fmt.Errorf("%s has no label", s.Key)
		case strings.TrimSpace(s.Group) == "":
			return fmt.Errorf("%s has no group", s.Key)
		case !kinds[s.Kind]:
			return fmt.Errorf("%s has unknown kind %q", s.Key, s.Kind)
		case s.Kind != Secret && s.Current == nil:
			return fmt.Errorf("%s has no Current", s.Key)
		case s.Kind == Choice && len(s.Choices) == 0:
			return fmt.Errorf("%s is a choice with no choices", s.Key)
		case s.Applies != "" && s.Applies != Live && s.Applies != NextDeploy:
			return fmt.Errorf("%s has unknown applies %q", s.Key, s.Applies)
		}
		seen[s.Key] = true
		r.settings = append(r.settings, s)
	}
	return nil
}

// Keys lists the declared keys, for coverage tests.
func (r *Registry) Keys() []string {
	out := make([]string, 0, len(r.settings))
	for _, s := range r.settings {
		out = append(out, s.Key)
	}
	sort.Strings(out)
	return out
}

// Report reads every setting now.
func (r *Registry) Report() Report {
	out := Report{Service: r.service, GeneratedAt: r.now().UTC(), Settings: make([]Value, 0, len(r.settings))}
	for _, s := range r.settings {
		raw, ok := r.lookupEnv(s.Key)
		isSet := ok && strings.TrimSpace(raw) != ""
		v := Value{
			Key: s.Key, Label: s.Label, Description: s.Description, Group: s.Group, Kind: s.Kind,
			Default: s.Default, Choices: s.Choices, Applies: s.Applies, Critical: s.Critical,
			ConnectsTo: s.ConnectsTo, Needs: s.Needs, IsSet: isSet, Source: "default",
		}
		if v.Applies == "" {
			v.Applies = NextDeploy
		}
		if isSet {
			v.Source = "deployment"
		}
		if s.Kind == Secret {
			v.Default = ""
		} else {
			v.Value = reported(s.Kind, s.Current())
		}
		out.Settings = append(out.Settings, v)
	}
	return out
}

// reported makes a value safe and plain to show: durations as text,
// addresses without credentials, lists as string slices.
func reported(kind Kind, v any) any {
	switch x := v.(type) {
	case time.Duration:
		return x.String()
	case fmt.Stringer:
		v = x.String()
	}
	if kind == Address {
		switch x := v.(type) {
		case string:
			return SafeAddress(x)
		case []string:
			out := make([]string, len(x))
			for i, a := range x {
				out[i] = SafeAddress(a)
			}
			return out
		}
	}
	return v
}

// SafeAddress drops user:password and the query string from a URL, so a
// connection string pasted into an address variable cannot leak a password.
// Anything that does not parse as a URL with a host is returned as is
// (a bare host:port carries no credentials).
func SafeAddress(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || !strings.Contains(s, "://") {
		if at := strings.LastIndex(s, "@"); at >= 0 {
			return s[at+1:]
		}
		return s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "(not a valid address)"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// Handler answers GET with the Report as JSON. Mount it behind the service's
// own admin permission check.
func (r *Registry) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, `{"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(r.Report())
	}
}

package repo

import (
	"context"
	"strings"
	"unicode/utf8"
)

// Client events are failures the frontend saw that never reached this service
// as a request of their own: a save the browser could not deliver, a write a
// platform-only deployment has nowhere to put. They are recorded in
// audit_entries so the Audit log shows them instead of the user's screen.

// ClientEventActions are the only actions a client may record. Anything else
// is refused, so a client cannot forge entries that look like approvals.
//
// client.error is any other failure the frontend hit (a refused action, a
// service or network error, a crashed page). client.notice is a message that
// told the user what to fix (a required field, a missing permission). The
// frontend no longer shows either as a popup; the Audit log is where they are read.
var ClientEventActions = map[string]bool{
	"client.save_failed":     true,
	"client.load_failed":     true,
	"client.legacy_disabled": true,
	"client.error":           true,
	"client.notice":          true,
}

const (
	clientEventTargetMax = 200
	clientEventDetailMax = 1000
	// Repeats of the same event by the same user inside this window are merged.
	clientEventWindow = "10 minutes"
)

// ClientEvent is one failure reported by the frontend.
type ClientEvent struct {
	Action string
	Target string
	Detail string
}

func clip(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// RecordClientEvent writes the event under actor, unless the same actor
// recorded the same event within the window. It reports whether a row was
// written. An unknown action or a missing target is ErrInvalidArgument.
func (p *Procurement) RecordClientEvent(ctx context.Context, actor string, e ClientEvent) (bool, error) {
	action := strings.TrimSpace(e.Action)
	if !ClientEventActions[action] {
		return false, ErrInvalidArgument
	}
	target := clip(e.Target, clientEventTargetMax)
	if target == "" {
		return false, ErrInvalidArgument
	}
	detail := clip(e.Detail, clientEventDetailMax)
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "unknown"
	}
	tag, err := p.pool.Exec(ctx, `
		INSERT INTO audit_entries (username, action, target, detail)
		SELECT $1, $2, $3, $4
		WHERE NOT EXISTS (
			SELECT 1 FROM audit_entries
			WHERE username = $1 AND action = $2 AND target = $3 AND detail = $4
			  AND ts > NOW() - INTERVAL '`+clientEventWindow+`'
		)`, actor, action, target, detail)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

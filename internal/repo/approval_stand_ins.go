package repo

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/jackc/pgx/v5"
)

// Stand-ins (plan 4.4, decision E8).
//
// A stand-in is named by the approver who is away (or by an administrator) for
// set dates. It lends no permission: whoever signs must hold the approval
// permission on their own token, which every approve path already checks. What
// the record adds is:
//   - the signature reads "X for Y", so the document shows who really signed;
//   - both people are held to the segregation rules: neither may be the
//     requester or creator, and neither may sign a second level of the same
//     document, whether as themselves or for someone else;
//   - the stand-in may only sign for Y between the dates, and Y can end it.
//
// The caller says "I am signing for Y" with ?onBehalfOf=Y (or the header
// X-On-Behalf-Of) on the approve call. Without it nothing changes.

type actingCtxKey struct{}

type acting struct{ signer, forUser string }

// WithActingFor records that the signed-in person (signer) signs for forUser.
func WithActingFor(ctx context.Context, signer, forUser string) context.Context {
	forUser = strings.TrimSpace(forUser)
	if forUser == "" {
		return ctx
	}
	return context.WithValue(ctx, actingCtxKey{}, acting{strings.TrimSpace(signer), forUser})
}

func actingFrom(ctx context.Context) (signer, forUser string) {
	a, _ := ctx.Value(actingCtxKey{}).(acting)
	return a.signer, a.forUser
}

// ActingForFrom is the person the caller says they sign for, "" when none.
func ActingForFrom(ctx context.Context) string {
	_, f := actingFrom(ctx)
	return f
}

const standInJoin = " for "

// signerPeople lists the people behind a signature: "x for y" is x and y.
func signerPeople(sig string) []string {
	var out []string
	for _, part := range strings.Split(strings.ToLower(sig), standInJoin) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// actorsOverlap reports whether two signatures involve a common person. Blank
// and "unknown" never match, as in sameActor.
func actorsOverlap(a, b string) bool {
	for _, x := range signerPeople(a) {
		for _, y := range signerPeople(b) {
			if sameActor(x, y) {
				return true
			}
		}
	}
	return false
}

// standInActor turns the actor into "X for Y" when the caller signs on
// someone's behalf, after checking the record. With nothing to act for it
// returns the actor unchanged.
func (p *Procurement) standInActor(ctx context.Context, q pgRunner, actor string) (string, error) {
	signer, forUser := actingFrom(ctx)
	if forUser == "" {
		return actor, nil
	}
	if strings.TrimSpace(actor) == "" {
		actor = signer
	}
	if sameActor(actor, forUser) {
		return "", fmt.Errorf("%w: you cannot stand in for yourself", ErrInvalidArgument)
	}
	var ok bool
	err := q.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM approval_stand_ins
		 WHERE lower(btrim(stand_in)) = lower(btrim($1)) AND lower(btrim(for_user)) = lower(btrim($2))
		   AND revoked_at IS NULL AND $3::date BETWEEN from_day AND to_day)`, actor, forUser, today()).Scan(&ok)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("%w: you are not named as a stand-in for %s today", ErrForbidden, forUser)
	}
	return strings.TrimSpace(actor) + standInJoin + strings.TrimSpace(forUser), nil
}

// StandIn is a record as people see it.
type StandIn struct {
	ID        string     `json:"id"`
	StandIn   string     `json:"standIn"`
	ForUser   string     `json:"forUser"`
	From      string     `json:"from"`
	To        string     `json:"to"`
	Note      string     `json:"note"`
	CreatedBy string     `json:"createdBy"`
	RevokedAt *time.Time `json:"revokedAt,omitempty"`
	Active    bool       `json:"active"`
}

const standInCols = `id::text, stand_in, for_user, to_char(from_day,'YYYY-MM-DD'), to_char(to_day,'YYYY-MM-DD'), note, created_by, revoked_at,
	(revoked_at IS NULL AND current_date BETWEEN from_day AND to_day)`

func scanStandIn(r pgx.Row) (StandIn, error) {
	var s StandIn
	err := r.Scan(&s.ID, &s.StandIn, &s.ForUser, &s.From, &s.To, &s.Note, &s.CreatedBy, &s.RevokedAt, &s.Active)
	return s, err
}

// CreateStandIn names who covers forUser from..to (YYYY-MM-DD, inclusive).
func (p *Procurement) CreateStandIn(ctx context.Context, standIn, forUser, from, to, note, by string) (*StandIn, error) {
	standIn, forUser = strings.TrimSpace(standIn), strings.TrimSpace(forUser)
	if standIn == "" || forUser == "" || !strings.Contains(standIn, "@") || !strings.Contains(forUser, "@") {
		return nil, fmt.Errorf("%w: give the email of the stand-in and of the person they cover", ErrInvalidArgument)
	}
	if sameActor(standIn, forUser) {
		return nil, fmt.Errorf("%w: a person cannot stand in for themselves", ErrInvalidArgument)
	}
	f, err := parseDay("from", &from)
	if err != nil || f == nil {
		return nil, fmt.Errorf("%w: from must be a date like 2027-01-04", ErrInvalidArgument)
	}
	t, err := parseDay("to", &to)
	if err != nil || t == nil {
		return nil, fmt.Errorf("%w: to must be a date like 2027-01-15", ErrInvalidArgument)
	}
	if t.Before(*f) {
		return nil, fmt.Errorf("%w: the end date is before the start date", ErrInvalidArgument)
	}
	if t.Before(today()) {
		return nil, fmt.Errorf("%w: the end date has already passed", ErrInvalidArgument)
	}
	s, err := scanStandIn(p.pool.QueryRow(ctx, `
		INSERT INTO approval_stand_ins (stand_in, for_user, from_day, to_day, note, created_by) VALUES ($1,$2,$3,$4,$5,$6)
		RETURNING `+standInCols, standIn, forUser, f, t, strings.TrimSpace(note), auditName(by)))
	if err != nil {
		return nil, err
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,'create',$2,$3)`,
		auditName(by), s.ID, fmt.Sprintf("%s stands in for %s from %s to %s", standIn, forUser, from, to))
	return &s, err
}

// ListStandIns returns records, newest first. activeOnly keeps those in force today.
func (p *Procurement) ListStandIns(ctx context.Context, activeOnly bool) ([]StandIn, error) {
	q := `SELECT ` + standInCols + ` FROM approval_stand_ins`
	if activeOnly {
		q += ` WHERE revoked_at IS NULL AND current_date BETWEEN from_day AND to_day`
	}
	rows, err := p.pool.Query(ctx, q+` ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []StandIn{}
	for rows.Next() {
		s, err := scanStandIn(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// StandInOwner returns the person a record covers, so a handler can check the
// caller is that person or an administrator before ending it.
func (p *Procurement) StandInOwner(ctx context.Context, id string) (string, error) {
	var f string
	err := p.pool.QueryRow(ctx, `SELECT for_user FROM approval_stand_ins WHERE id::text = $1`, strings.TrimSpace(id)).Scan(&f)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return f, err
}

// RevokeStandIn ends a record today.
func (p *Procurement) RevokeStandIn(ctx context.Context, id, by string) (*StandIn, error) {
	s, err := scanStandIn(p.pool.QueryRow(ctx, `
		UPDATE approval_stand_ins SET revoked_at = now(), revoked_by = $2 WHERE id::text = $1 AND revoked_at IS NULL
		RETURNING `+standInCols, strings.TrimSpace(id), auditName(by)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	_, err = p.pool.Exec(ctx, `INSERT INTO audit_entries (username, action, target, detail) VALUES ($1,'delete',$2,'stand-in ended')`, auditName(by), s.ID)
	return &s, err
}

// guardDeskSignatures applies the stand-in rules to a desk transition, which
// the approvalchain engine cannot see: it knows "x for y" only as a different
// string from "x" and from "y". When the caller signs for someone, the record
// must exist and neither person may be the requester; and where the chain bars
// repeat approvers, no person may clear two desks of one requisition, whichever
// of the two names a signature carries.
func (p *Procurement) guardDeskSignatures(ctx context.Context, tx pgx.Tx, eng interface {
	Registry() *approvalchain.Registry
}, before, after approvalchain.State) error {
	if signer, forUser := actingFrom(ctx); forUser != "" {
		sig, err := p.standInActor(ctx, tx, signer)
		if err != nil {
			return err
		}
		if actorsOverlap(sig, before.Requester) {
			return fmt.Errorf("%w: the requester cannot approve their own requisition, or have someone approve it for them", ErrForbidden)
		}
	}
	chain, ok := eng.Registry().Get(after.ChainKey)
	if !ok || !chain.NoRepeatApprover {
		return nil
	}
	for i := len(before.History); i < len(after.History); i++ {
		now := after.History[i]
		if now.Action != approvalchain.ActionAdvance {
			continue
		}
		for _, was := range after.History[:i] {
			if was.Action == approvalchain.ActionAdvance && actorsOverlap(now.Actor, was.Actor) {
				return fmt.Errorf("%w: %s has already signed a level on this requisition; a different approver is required", ErrForbidden, now.Actor)
			}
		}
	}
	return nil
}

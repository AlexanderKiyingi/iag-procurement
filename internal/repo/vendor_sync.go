package repo

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"iag-procurement/backend/internal/events"
)

// enqueueVendorUpsertedTx writes party.vendor.upserted into the outbox in the
// same tx as the vendor mutation, so the master change and its cross-service
// notification commit atomically (or not at all). No-op unless the outbox is
// configured (i.e. the event bus is up).
func (p *Procurement) enqueueVendorUpsertedTx(ctx context.Context, tx pgx.Tx, v events.VendorUpsert) error {
	if p.outbox == nil {
		return nil
	}
	if strings.TrimSpace(v.PartyID) == "" {
		return nil
	}
	// Every vendor event carries the tax fields, so an edit of the phone number
	// cannot make a receiver think the tax number was removed.
	if v.Tax == nil {
		var t events.VendorTax
		err := tx.QueryRow(ctx, `SELECT tin, legal_name, vat_registered, withholding_exempt FROM vendors WHERE party_id = $1::uuid`,
			strings.TrimSpace(v.PartyID)).Scan(&t.TIN, &t.LegalName, &t.VATRegistered, &t.WithholdingExempt)
		if err == nil {
			v.Tax = &t
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	key, payload, err := events.BuildVendorUpserted(v)
	if err != nil {
		return err
	}
	return p.outbox.EnqueueTx(ctx, tx, events.TypeVendorUpserted, key, payload)
}

// UpsertVendorByParty applies an inbound party.vendor.upserted (from finance or
// SCM) to the local vendor master, keyed on the shared party_id. It matches an
// existing row by party_id first, then by scm_business_id/id, updating in place;
// otherwise it inserts a new synced vendor. It NEVER enqueues an outgoing event
// — that is the mesh's loop-prevention rule (emit only on local API mutations).
func (p *Procurement) UpsertVendorByParty(ctx context.Context, partyID, code, name, category, email, phone, country, status string) error {
	partyID = strings.TrimSpace(partyID)
	if partyID == "" {
		return nil
	}
	name = strings.TrimSpace(name)
	if status == "" {
		status = "Active"
	}
	if category == "" {
		category = "Vendor Sync"
	}

	// Try to update an existing row identified by party_id or by the natural key
	// (scm_business_id / procurement id) carried in code.
	tag, err := p.pool.Exec(ctx, `
		UPDATE vendors SET
			party_id = $1::uuid,
			name = CASE WHEN $3 <> '' THEN $3 ELSE name END,
			email = CASE WHEN $4 <> '' THEN $4 ELSE email END,
			phone = CASE WHEN $5 <> '' THEN $5 ELSE phone END,
			country = CASE WHEN $6 <> '' THEN $6 ELSE country END,
			status = CASE WHEN $7 <> '' THEN $7 ELSE status END
		WHERE party_id = $1::uuid OR scm_business_id = $2 OR id::text = $2`,
		partyID, strings.TrimSpace(code), name, strings.TrimSpace(email),
		strings.TrimSpace(phone), strings.TrimSpace(country), strings.TrimSpace(status))
	if err != nil {
		return err
	}
	if tag.RowsAffected() > 0 {
		return nil
	}

	// No local row yet — insert a synced vendor. The key is the column's own
	// gen_random_uuid(); scm_business_id records the source natural key when
	// present.
	//
	// The old ON CONFLICT (id) clause was already dead: it guarded against a
	// collision on an id this function had just minted at random, which cannot
	// happen. The real idempotency is the UPDATE above, which returns early when
	// it matches a row.
	scmBiz := strings.TrimSpace(code)
	_, err = p.pool.Exec(ctx, `
		INSERT INTO vendors (
			name, logo, category, contact, email, phone, country, terms,
			rating, status, total_spend, open_pos, party_id, scm_business_id
		) VALUES (
			$1, '', $2, '', $3, $4, $5, '',
			0, $6, 0, 0, $7::uuid, NULLIF($8,'')
		)`,
		name, category, strings.TrimSpace(email), strings.TrimSpace(phone),
		strings.TrimSpace(country), strings.TrimSpace(status), partyID, scmBiz)
	return err
}

// RepublishVendors re-sends party.vendor.upserted for every vendor that has a
// party id, so a service that joined the mesh later (contract-management's
// supplier mirror) can fill its copy of the supplier master. Consumers upsert
// on party_id, so a re-send changes nothing for those already in step. It
// returns how many were queued; 0 when the event bus is off.
func (p *Procurement) RepublishVendors(ctx context.Context) (int, error) {
	if p.outbox == nil {
		return 0, nil
	}
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, `
		SELECT id::text, name, category, email, phone, country, status, party_id::text
		FROM vendors WHERE party_id IS NOT NULL ORDER BY id`)
	if err != nil {
		return 0, err
	}
	var batch []events.VendorUpsert
	for rows.Next() {
		var v events.VendorUpsert
		if err := rows.Scan(&v.Code, &v.Name, &v.Category, &v.Email, &v.Phone, &v.Country, &v.Status, &v.PartyID); err != nil {
			rows.Close()
			return 0, err
		}
		batch = append(batch, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, v := range batch {
		if err := p.enqueueVendorUpsertedTx(ctx, tx, v); err != nil {
			return 0, err
		}
	}
	return len(batch), tx.Commit(ctx)
}

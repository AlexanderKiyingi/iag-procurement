# iag-procurement

Vendor master data, purchase orders, requisitions, and RFQs for the IAG platform — with supplier portal and SCM party sync.

| Field | Value |
|-------|-------|
| **Port** | `4009` |
| **Gateway prefix** | `/api/v1/procurement` |
| **Audience** | `iag.procurement` |
| **Remote** | [iag-procurement](https://github.com/AlexanderKiyingi/iag-procurement) |

## Role

Canonical **vendor procurement** service: vendors, POs, invoices, contracts, and PM requisition import. Links vendors to platform **`party_id`** via Kafka (`scm.party.*`) for cross-service supplier identity. Exposes **vendor portal** routes scoped to the authenticated user's linked vendor profile.

## Quick start

```bash
cd services/operations/procurement
cp .env.example .env
# DATABASE_URL, AUTH_MODE=jwt, JWKS_URL, AUDIENCE=iag.procurement

go run ./cmd/server
curl http://localhost:4009/health
```

From the meta-repo: `docker compose -f deploy/docker-compose.yml up procurement`

## Portal API (vendor JWT)

| Method | Path | Description |
|--------|------|-------------|
| GET | `/portal/me` | Linked vendor profile + `party_id` |
| GET | `/portal/purchase-orders` | Own POs, paged (`limit` ≤ 200, `offset`, `hasMore`), with lines, in-transit qty, amount invoiced and acknowledgement |
| GET | `/portal/invoices` | Own invoices, paged, with `paymentStatus`, `balance`, `submittedVia` and the buyer's `reviewNote` |
| POST | `/portal/purchase-orders/:id/acknowledge` | `{accept, note}`: accept, or decline with a reason (`acknowledge_own_po`) |
| POST | `/portal/invoices` | Submit an invoice against an own order (`submit_own_invoice`) |
| POST | `/portal/purchase-orders/:id/delivery-notes` | Record a shipment (`submit_own_delivery_note`) |
| GET | `/portal/delivery-notes` | Own delivery notes (`?poId`), paged |
| POST | `/portal/delivery-notes/:id/withdraw` | Withdraw a note not yet received |
| POST/GET | `/portal/attachments`, `/portal/attachments/:id/url` | Files on own invoices, delivery notes and quotes (`ownerRef` = record id) |
| PUT | `/portal/rfqs/:id/quote` | Own quote; a line may be `noBid: true` |

Requires `platform_user_id` on the vendor row (set during supplier invite/onboarding).

## Procurement controls

- **PO approval workflow.** POs are created `Pending Approval` (or `Approved` when the total is below `PROCUREMENT_APPROVAL_THRESHOLD`). Approve/reject via `PATCH /purchase-orders/:id` with a `status`. Goods can only be received against a PO that has cleared approval.
- **Contract prices and limits.** `GET/POST /contracts/:id/lines`, `PATCH/DELETE /contracts/:id/lines/:lineId` hold a contract's agreed prices (item, unit price, optional maximum quantity and dates). An order on a contract (create, edit, link, award with `contractId`) has price-0 lines filled from them, and is checked against price, quantity and the contract's value (live orders only, in base currency, under a lock on the contract). Refusals are off until `PROCUREMENT_ENFORCE_CONTRACT_LIMITS=true`; until then the findings come back as `warnings` on the order. Going past a limit takes `procurement.override_contract_limit` and a `contractOverrideReason`. In-app reminders for contracts ending at `PROCUREMENT_CONTRACT_REMIND_DAYS` (default `60,30`) days.
- **Tenders.** `POST /rfqs/:id/award-split` (a winner per RFQ line; one order per supplier in one transaction, requisition reserve released once). Minimum quotes (3 from UGX 5,000,000, `PROCUREMENT_MIN_QUOTES`, `PROCUREMENT_MIN_QUOTES_FROM`; the award justification is the reason for fewer) and the 10% ceiling on the orders of a requisition (`PROCUREMENT_REQUISITION_OVERAGE_PCT`) are warnings until `PROCUREMENT_ENFORCE_MIN_QUOTES` / `PROCUREMENT_ENFORCE_REQUISITION_OVERAGE` are `true`. Optional weighted scoring: `GET/PUT /rfqs/:id/scoring`, `PUT /rfqs/:id/scores`. Changing a closing date notifies in-app and is refused once quotes are open.
- **Segregation of duties.** The user who created a requisition/PO cannot approve it (HTTP 403). Neither can the user who entered an invoice, nor the buyer who accepted a supplier's portal invoice (`enteredBy`).
- **Budget lifecycle (three-stage accrual).** `remaining = allocated − pre_committed − committed − spent`. Approving a requisition **pre-encumbers** its total (rejected if it would exceed the budget); raising a PO converts that estimate into a firm **encumbrance** (`committed`, also released on PO reject/cancel/delete); posting a GRN recognizes actual **spend** proportionally to the received line value (`committed → spent`), reversible on un-post/delete. See [Period close](#period-close) for open-encumbrance handling.
- **Reservations need an open envelope.** Approving a requisition or raising a PO with no budget linked, a budget id that no longer exists, or a **closed** envelope is refused (HTTP 400). `PROCUREMENT_REQUIRE_BUDGET=false` restores the old skip for the first two (never for closed envelopes).
- **Currency.** Envelopes are in base currency (`PROCUREMENT_BASE_CURRENCY`, default UGX). A blank requisition/PO currency means base. A non-base amount converts at the latest `fx_rates` row on or before today; with no rate the approval/PO is refused — add one with `POST /api/v1/fx-rates` `{currency, rate, baseCurrency?, asOfDate?}` (perm `procurement.change_budget`; list with `GET /api/v1/fx-rates`). The rate is frozen on the row at reservation, so releases reverse exactly what was reserved.
- **Exact money on the budget ledger.** Envelope balances, reservations, releases, FX conversion, PO total changes, GRN spend recognition, period carry/lapse and the finance mirror use exact decimals (`shopspring/decimal`), not floats: the overspend gate is `amount > allocated − pre − committed − spent` with no tolerance, so three 0.1 reservations fill a 0.3 envelope and 0.001 over is refused. API JSON keeps numbers as before.
- **Budget alerts are emailed.** When an envelope crosses a `BUDGET_ALERT_THRESHOLDS` level (default 80,90 % consumed), or a finance plan update leaves it allocated below what is already reserved (`procurement.budget.overcommitted`), the ledger transaction writes the in-app notification and a pending row in `budget_alert_emails`. A background dispatcher (every 30 s) sends pending rows through iag-notifications after commit to `BUDGET_ALERT_EMAILS` (every department) plus `BUDGET_ALERT_EMAILS_<DEPT>`, where `<DEPT>` is the canonical cost-centre code upper-cased with non-alphanumerics as `_` (`BUDGET_ALERT_EMAILS_PROD`, `BUDGET_ALERT_EMAILS_MAINT`). Lists are comma-separated and read at send time. Rows end `sent`, `skipped` (nobody configured; the in-app alert stands) or `failed` (8 dispatch attempts, backing off from 1 minute to 1 hour). With `NOTIFICATIONS_URL` unset the logging no-op dispatcher counts as sent.
- **Envelope picking for imported requests** (fleet, PM, operations, contracts): open envelopes for the dept only, never a future month; this month's finance (`FIN:…`) envelope on the requested account (or `PROCUREMENT_DEFAULT_BUDGET_ACCOUNT`), then an earlier one on that account, then this month's on any account, then legacy envelopes; ties go to the most headroom. Then `PROCUREMENT_DEFAULT_BUDGET_ID` if it names an open envelope.
- **Receipts are checked against the order.** Posting a goods receipt refuses items that are not on the order, another supplier, and quantities over what is still open plus `OVER_RECEIPT_TOLERANCE_PCT` (default 0). An item can carry its own percentage: `PUT /items/:id/over-receipt` `{"pct": 5}`, or `null` for the company setting. Unit prices come from the order. When the order has an item on more than one open line, the received line must name one (`poLineId`). A receipt posted with no lines receives everything still open.
- **Three-way match.** New invoices get a `matchStatus` of `No PO` / `Pending GRN` / `Matched` / `Amount variance` from the linked PO and goods receipt.

### Services

An order line with no `itemId` is a service: it needs a `description`, and may carry `uom` and `workOrderNum`. Order a lump sum as quantity 1 (receive 0.4 for 40%), or one line per stage. A receipt with service lines (named by `poLineId`) is posted only after `POST /grns/:id/accept` `{"from","to"}`. The requester, the head of the requesting department or a holder of `procurement.accept_service` signs; never the person who raised or is buying the order. Changing the lines clears the sign-off. Service value goes to finance as expense, and the lines are sent to nobody as stock.

### Reports

- `GET /reports/spend?from=YYYY-MM-DD&to=YYYY-MM-DD` (default: this year to date): spend by category, supplier, department and month; orders off contract and without a requisition; tender savings; cycle and approval waiting times. Spend is order value, so an invoice is not counted on top of its order.
- `GET /reports/supplier-scores`: the last twelve months per supplier from delivery, quality, invoices and quote response. Under three deliveries gives no score. A low score is a warning only.

### Removing a file from a record (migration 076)

Files hang off records through the shared `public.attachments` table (not altered). Removal is soft and matches Finance: `POST /attachments/:id/remove` with `{"reason"}` (required, 400 without). `DELETE /attachments/:id` does the same and takes the reason from the JSON body or `?reason=`; it never deletes the row or the stored object. Who, when and why go in `attachment_removals` and an `attachment-removed` row in `audit_entries` (target = the record's reference), written in one transaction.

- Who may: the uploader (`uploaded_by`, recorded on create) while the record is not settled; a holder of the record kind's delete permission (`delete_invoice`, `delete_grn`, `delete_purchase_order`, `delete_requisition`, `delete_rfq`, `delete_vendor`, `delete_contract`) at any time. Settled = invoice approved/paid/part paid; GRN posted/received; delivery note received; PO approved onward; requisition approved onward; RFQ awarded. Files recorded with no uploader can be removed by managers only.
- `GET /attachments?ownerRef=` hides removed files; `&includeRemoved=true` shows them with `removed`, `removedBy`, `removedAt`, `removeReason`. Every row has `uploadedBy` and `canRemove`.
- `GET /attachments/:id/url` is 404 for a removed file unless `?includeRemoved=true`. The supplier portal never sees removed files.

### Supplier compliance (migration 063)

Each supplier has `legalName`, `tin`, `vatRegistered`, `withholdingExempt` (`PUT /vendors/:id/compliance`; they travel on every `party.vendor.upserted`). `withholdingExempt` is read-only: Finance keeps whether withholding tax applies (`/v1/ap/suppliers/:id/withholding`), and a different value is refused with 409. `GET /vendors/duplicates?tin=&name=` finds a supplier already on file; a tax number can belong to one supplier only. Documents (`/vendors/:id/documents`) carry type, number, dates, a `fileRef` (the attachment id) and who checked them. `PUT /admin/supplier-document-requirements` says which types each supplier category must keep (blank category = all). One check (`assertSupplierUsable`) serves new orders, moving an order to another supplier, awards and tender invitations. Quality suspension always refuses. A missing or expired required document is written to the audit log (`compliance-warning`) while `compliance_mode` is `warn` (the default) and refuses new work when it is `block`; "expiring in `compliance_warn_days`" (30) only warns. An inactive supplier is refused for invitations always, and for orders and awards only in block mode. Rules live in `supplier_settings`: `GET`/`PUT /admin/supplier-settings` (perm `procurement.manage_supplier_settings`).

### Supplier emails (migration 064)

Ten message types (`tender_invited`, `tender_deadline_changed`, `tender_closing_soon`, `tender_decided`, `order_approved`, `order_changed`, `order_cancelled`, `invoice_accepted`, `invoice_returned`, `invoice_paid`), each **off** until its setting `message.<type>` is `on` (`PUT /admin/supplier-settings`). A switched-on type writes a `supplier_messages` row in the transaction that causes it; a timer (30 s) sends pending rows after commit through iag-notifications (template `procurement.alert`), retrying with back-off like budget alerts and surviving restarts. The address is the supplier's `email` read at send time. While `message_test_address` is set, every message goes there instead and says who it was for. A tender decision (won / not selected, no prices, no other supplier's name) is held until the tender is awarded. `GET /purchase-orders/:id/supplier-messages` (also `/rfqs/:id/…`, `/invoices/:id/…`) shows `lastSentAt` and each message; `POST /supplier-messages/:id/resend` queues one again. "Closes in 2 days" is queued by the same timer for open tenders. Links use `SUPPLIER_PORTAL_URL` (`/rfqs/:id`, `/purchase-orders/:id`, `/invoices/:id`); unset, messages name the record with no link. Sending needs `NOTIFICATIONS_URL`, `NOTIFICATIONS_CLIENT_ID`, `NOTIFICATIONS_CLIENT_SECRET` (and `NOTIFICATIONS_AUDIENCE`, default `iag.notifications`; the token comes from `AUTH_TOKEN_URL`, or `JWT_ISSUER` + `/oauth/token`); with `NOTIFICATIONS_URL` unset nothing is sent and each message ends `skipped`.

### Purchase order document (LPO)

`GET /purchase-orders/:id/lpo.pdf` (id or number) is the document. An approved order prints from `purchase_order_issues`, a copy written in the approval transaction; the copy never changes, and each new approval, or an edit that changes the printed wording without needing approval (title, required date, terms or an address filled in), adds a revision. Anything not approved prints from the live record, marked as a draft, rejected or cancelled, and saves nothing. Orders approved before migration 069 get their first copy when first asked for, from what is on file that day.

The letterhead, VAT sentence, conditions and usual delivery address are the `lpo.*` supplier settings, blank as shipped. An order takes the usual address when it names none. `lpo.require_delivery` (`off`) refuses approval without one. Replacing an address that was agreed sends the order back for approval. Approvers are printed by the name in their sign-in token, never by email address.

`GET /portal/purchase-orders/:id/lpo.pdf` gives a supplier its own issued copy: 404 for anyone else's or a never-issued order, 409 while a change is being approved. `order_approved` and `order_changed` emails carry the file and wait, with retries, if it cannot be made. They carry the revision in force when they go, and are skipped if by then the order was cancelled, is being changed or belongs to another supplier. Sending an order back for approval clears the supplier's answer, so they answer the new version. Once goods have arrived, agreed terms and the delivery address cannot be replaced (409). `POST /purchase-orders/:id/lpo/email` sends it by hand (type `order_lpo`, the one type that is `on` as shipped); `GET /purchase-orders/:id/lpo` says where it would go, or why it cannot.

### Approval matrices are data

Nothing about who approves is hardcoded; all of it lives in tables an administrator edits at runtime (perm `procurement.manage_approval_chains`):

| What | Table | Read | Edit |
|------|-------|------|------|
| Desk chains (desks, order, role patterns, amount thresholds, required perm, project scoping, skippable) | `requisition_approval_desks` | `GET /admin/approval-chains`, `GET /approval-chains/:chain` | `PUT`/`DELETE /admin/approval-chains/:chain`, `POST /admin/approval-chains/reload` |
| Requisition amount tiers | `requisition_approval_tiers` | `GET /requisitions/approval-tiers` | `PUT /admin/approval-tiers/requisition` |
| Purchase-order amount tiers | `purchase_order_approval_tiers` | `GET /purchase-orders/approval-tiers` | `PUT /admin/approval-tiers/purchase-order` |
| Approval limits per person or role (department, procurement) | `approval_limits` | `GET /approval-limits` | `PUT /approval-limits`, `DELETE /approval-limits/:id` |

Tier bodies are `{tiers: [{label, minAmount, requiredPerm}]}`; tiers are renumbered by lower bound, the first must start at 0, and each ceiling is derived from the next floor. The PO approve/reject route accepts any permission named in the PO tier table. One rule is fixed on purpose: a desk that engages from an amount threshold (`min_amount > 0`) can never be skipped, whatever it is called. A permission named in a tier must also exist in, and be granted through, the auth service.

### Period close

Open encumbrances are resolved at period end via `POST /api/v1/admin/budgets/close-period` (perm `procurement.manage_budget_period`) with `{policy: "lapse"|"carry", period?, budgetId?}` — `lapse` releases `pre_committed`+`committed` back to `remaining`; `carry` keeps them on the closed envelope and **adds** its unreserved headroom to the next period's envelope as `carried_in` (finance plan updates then set `allocated = plan + carried_in`, so neither overwrites the other). Both emit `procurement.budget.commitment_changed` for every envelope touched. Closed envelopes accept no new reservations. The same runs automatically as a daily job when `PROCUREMENT_PERIOD_CLOSE_ENABLED=true` (closing budgets past `period_end`).

### Requisition lines

A requisition may list what it asks for: `lines: [{itemId?, description, qty, uom, estUnitPrice}]` on create and PATCH (`[]` clears, omitted leaves them). A catalogue item fills a blank description and unit. When any line carries an estimated price, the requisition's `total` is Σ qty × estUnitPrice, so the budget check and pre-commit see the lines' sum. After approval the lines are frozen like the total (`409`); sending them back unchanged is not an edit. Reads return `lines` (with `estTotal`). An RFQ raised from the requisition without lines of its own copies them.

### Supplier self-service (migration 047)

- **Acknowledgement.** A supplier accepts an approved order or declines it with a
  reason. The answer is final (re-sending it is a no-op) and shows on the order
  as `ackStatus` / `ackNote` / `ackAt`. A declined order can't be shipped or
  invoiced through the portal.
- **Supplier invoices.** Submitted against the supplier's own order in the
  order's currency, with a new invoice number, and never past the order total
  less open invoices. They wait as `Submitted by Supplier`: approve and PATCH
  refuse them until a buyer calls `POST /invoices/:id/accept` (→ Pending
  Approval, the normal three-way match and approval) or
  `POST /invoices/:id/reject-submission` with a `reason` the supplier sees.
  Finance still hears of an invoice only on approval.
- **Delivery notes.** Lines must be items on the order, and per item no more
  than ordered − received − already in transit. Storekeepers list them at
  `GET /delivery-notes?poId=` and receive one with `POST /grns` +
  `deliveryNoteId`. With no lines, the receipt takes the note's lines at the
  order's prices. The note becomes Received; deleting the receipt reopens it.
- **No-bid lines.** A quote line with `noBid: true` has no price and is left
  out of the amount, evaluation and award. At least one line must be priced.

### Budget planning (advisory)

Each budget allocation carries a plan in three parts: **objectives** with **weekly activities** (annual work plan), **budget work lines** with twelve monthly quantities × unit cost (budget work plan), and **procurement plan items** per quarter (procurement plan). Optional advisory quarterly caps may total at most the allocation. Planning never reserves or moves budget money; the accrual rules above are unchanged.

| Method | Path | Description |
|--------|------|-------------|
| GET | `/plans/budgets` | Open allocations the caller may see, each with `canEdit` |
| GET | `/budgets/:id/plan` | `{plan: {budget, objectives, activities, workLines, items, quarters}, canEdit}` |
| POST | `/budgets/:id/plan/{objectives\|activities\|work-lines\|items}` | Add an entry → `201 {id}` |
| PUT | `/budgets/:id/plan/{kind}/:entryId` | Replace an entry (whole form) |
| DELETE | `/budgets/:id/plan/{kind}/:entryId` | Remove an entry; `409` while others depend on it |
| PUT | `/budgets/:id/plan/quarter-caps` | `{caps: [q1, q2, q3, q4]}`; `{caps: null}` clears |

Rules: an activity's week starts on a Monday in the allocation's year; a `Delayed` activity needs a recovery date; a plan item sits in its activity's quarter, and an activity cannot change quarter while plan items sit in it. A closed allocation's plan is read-only (`409`). Every change is written to the audit trail against the allocation.

Access: reads need `procurement.view_plans` or `procurement.view_seed`, writes `procurement.change_plans` or `procurement.change_budget`. Then by department: procurement staff (`procurement-*` groups, `change_budget`, superuser) edit every department; Finance (`finance-*` groups, `finance.approve_budgets`) reads every department; department heads (`hr-manager`, `production-manager`, `maintenance-supervisor`, `qc-lab-manager`) read and edit their own department only. Another department's allocation answers `404`.

A requisition links to a plan item with `planItemId` on create/PATCH (`""` unlinks); the item must be on the requisition's own budget. Linking is optional; `GET /reports/summary` counts `kpis.plannedRequisitions` and `kpis.unplannedRequisitions`.

### RFQ → quote → award

| Method | Path | Description |
|--------|------|-------------|
| GET | `/rfqs/:id/quotes` | List buyer-recorded vendor quotes |
| POST | `/rfqs/:id/quotes` | Record a vendor quote `{vendorId, amount, currency, notes}` |
| POST | `/rfqs/:id/award` | Award `{quoteId\|vendorId, budgetId?, expectedDate?}` → marks the RFQ `Awarded` and creates a draft PO from the winning quote |

### List pagination (opt-in, backward compatible)

`/vendors`, `/items`, `/requisitions`, `/purchase-orders`, and `/invoices` return the full array by default; pass any of `?limit` (≤500), `?offset`, or `?q` to page/filter from the DB instead.

## Event bus

| Direction | Topic | Purpose |
|-----------|-------|---------|
| Consume | `iag.commercial` | Requisition import: PM (`pm.requisition.submitted`) and governance (`contracts.requisition.approved`) |
| Consume | `iag.commercial` | `contracts.requisition.converted`: the imported governance request records its contract (`contractId`, `contractNumber`, `convertedToContractAt`) and can no longer be ordered here (RFQ, PO or award → 409). Governance imports also keep `pmProjectId` (migration 048). |
| Consume | `iag.operations` | Inbound procurement requests (`procurement.requested`); warehouse low-stock signal (`warehouse.stock.below_minimum`, audit-logged) |
| Consume | `iag.supply-chain` | Party sync (`scm.party.created`, `scm.party.updated`, `scm.party.portal_linked`) |

Party sync updates `vendors.party_id` and `vendors.scm_business_id` for vendor/cooperative parties registered in SCM.

### Inbound procurement requests

Any service (stores/warehouse, fleet, etc.) can ask procurement to source something by emitting a `procurement.requested` event on `iag.operations`; it becomes a `Pending Approval` requisition that flows through the normal approval → PO → receipt lifecycle. The import is idempotent on `(origin_system, origin_ref)`.

```json
{ "type": "procurement.requested", "source": "iag-fleet",
  "data": { "sourceService": "iag-fleet", "requestId": "FLEET-REQ-123",
            "title": "Replace tyres for truck UAX-123", "department": "Fleet",
            "requestedBy": "driver@iag", "amount": "1500.00", "currency": "UGX",
            "urgency": "High", "justification": "Worn beyond limit" } }
```

`department` is mapped to a budget envelope (`ResolveBudgetForDept`); a buyer can reassign it before approval.

## Integration

- **Auth:** `iag-authentication` (JWT, RBAC groups)
- **Notifications:** `iag-notifications` (optional dispatch)
- **PM:** `iag-project-management` requisition events
- **SCM / finance:** shared `party_id` for supplier portal across services

- [Frontend integration (Next.js)](docs/FRONTEND_INTEGRATION.md) — [docs/frontend.env.example](docs/frontend.env.example)
- [Platform integration](docs/PLATFORM_INTEGRATION.md)

Registry: [`subrepos.json`](../../../subrepos.json)

## Stand-ins and approval reminders (migration 065)

- `POST /approvals/stand-ins {standIn, forUser?, from, to, note?}` names who covers whom between two dates (naming someone other than yourself needs `procurement.manage_approval_chains`). `GET /approvals/stand-ins?active=1`, `POST /approvals/stand-ins/:id/revoke` (the covered person or an approvals administrator).
- To sign for someone, call the usual approve endpoint with `?onBehalfOf=<their email>` (or header `X-On-Behalf-Of`). The signature reads `x@… for y@…`. No permission is lent: the stand-in must already hold the approval permission. Self-approval and signing two levels of one document stay blocked for both people.
- `GET /approvals/waiting?mine=1` lists what is waiting, with `waitingSince` and `waitingWorkingDays` (Mon–Fri; public holidays are not known). The desk queue rows carry the same two fields.
- Reminders are off until `reminders_enabled` is `on`. After `reminder_after_days` (2) working days the holders of the step's permission get an in-app reminder; after `reminder_escalate_days` (5) the holders of the next level do. Each is written once per document, step and start of wait, by one runner at a time (advisory lock). A reminder never approves anything. `GET /approvals/reminders`.

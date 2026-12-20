-- 067: services on requests and tenders.
--
-- A requisition or RFQ line with no item meant "goods nobody has linked to the
-- catalogue yet", and an award refused it. Orders can buy services since 066,
-- so a line now says when it is a service: the award then raises a service line.
--
-- Safe to run twice.
ALTER TABLE requisition_lines ADD COLUMN IF NOT EXISTS service BOOLEAN NOT NULL DEFAULT FALSE;

ALTER TABLE rfq_lines ADD COLUMN IF NOT EXISTS service BOOLEAN NOT NULL DEFAULT FALSE;

-- Readable vendor codes (V-0001).
--
-- Vendor ids became UUIDs in 027, and vendors had nothing else unique: names
-- repeat ("Kampala Hardware" twice is real). The maintenance app names and
-- links vendors by code instead of by id.
--
-- Existing vendors are numbered in id order (ids carry no time); new vendors
-- number themselves from the column default. Codes are never reused, and the
-- counter only moves up, so a re-run cannot issue one twice. Padded to four
-- digits and grows past 9999 without truncating.

CREATE SEQUENCE IF NOT EXISTS vendor_code_seq;

ALTER TABLE vendors ADD COLUMN IF NOT EXISTS code TEXT;

WITH numbered AS (
    SELECT id, row_number() OVER (ORDER BY id) AS n
    FROM vendors
    WHERE code IS NULL OR code = ''
)
UPDATE vendors v
SET code = 'V-' || lpad(n.n::text, greatest(4, length(n.n::text)), '0')
FROM numbered n
WHERE v.id = n.id;

SELECT setval('vendor_code_seq', m)
FROM (SELECT MAX(substring(code FROM 3)::bigint) AS m FROM vendors WHERE code ~ '^V-[0-9]+$') x
WHERE m IS NOT NULL
  AND m > (SELECT CASE WHEN is_called THEN last_value ELSE 0 END FROM vendor_code_seq);

CREATE OR REPLACE FUNCTION next_vendor_code() RETURNS TEXT
LANGUAGE sql VOLATILE AS $$
    SELECT 'V-' || lpad(n::text, greatest(4, length(n::text)), '0')
    FROM (SELECT nextval('vendor_code_seq') AS n) s
$$;

ALTER TABLE vendors
    ALTER COLUMN code SET DEFAULT next_vendor_code(),
    ALTER COLUMN code SET NOT NULL;

CREATE UNIQUE INDEX IF NOT EXISTS vendors_code_uq ON vendors (code);

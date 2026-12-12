-- Apply after upgrade.sql, including on installations already at 1f39419.
-- A receipt keeps its origin even after a later treasury rotation.
CREATE FUNCTION loom.origin(a text) RETURNS text LANGUAGE sql STABLE AS $$
 SELECT CASE
 WHEN EXISTS(SELECT FROM addrloom.slots WHERE address=a) THEN 'inventory'
 WHEN EXISTS(SELECT FROM loom.chain WHERE a IN (split_part(identity,'/',4),split_part(identity,'/',5))) THEN 'treasury'
 WHEN EXISTS(SELECT FROM loom.treasury_changes WHERE a IN (split_part(old_identity,'/',4),split_part(old_identity,'/',5))) THEN 'former_treasury'
 ELSE 'external' END
$$;
ALTER TABLE loom.operations ADD COLUMN origin text;
ALTER TABLE loom.oversize ADD COLUMN origin text;
UPDATE loom.operations SET origin=loom.origin(source) WHERE kind='deposit';
ALTER TABLE loom.oversize DISABLE TRIGGER immutable;
UPDATE loom.oversize SET origin=loom.origin(source);
ALTER TABLE loom.oversize ENABLE TRIGGER immutable;
CREATE FUNCTION loom.receipt_origin() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 NEW.origin:=loom.origin(NEW.source);
 RETURN NEW;
END $$;
CREATE TRIGGER classify BEFORE INSERT ON loom.operations FOR EACH ROW WHEN(NEW.kind='deposit') EXECUTE FUNCTION loom.receipt_origin();
CREATE TRIGGER classify BEFORE INSERT ON loom.oversize FOR EACH ROW EXECUTE FUNCTION loom.receipt_origin();
ALTER TABLE loom.operations ADD CHECK ((kind='deposit')=(origin IS NOT NULL));
ALTER TABLE loom.oversize ALTER COLUMN origin SET NOT NULL;

-- Revision fences reads in progress. Risk invalidates already published coverage
-- on new receipts, loss of custody or outbound chain movement. Reserve/release
-- only redistribute liabilities and converting a gross receipt to net credit
-- cannot increase them.
CREATE TABLE loom.fence (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 revision bigint NOT NULL DEFAULT 0, risk bigint NOT NULL DEFAULT 0,
 ticket bigint NOT NULL DEFAULT 0, started timestamptz
);
INSERT INTO loom.fence DEFAULT VALUES;
CREATE FUNCTION loom.invalidate() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE loom.fence SET revision=revision+1,risk=risk+TG_ARGV[0]::integer;
 RETURN NULL;
END $$;
CREATE TRIGGER movement AFTER INSERT ON loom.moves FOR EACH ROW
 WHEN(NEW.leg IN ('credit','fee','reserve','release','payment')) EXECUTE FUNCTION loom.invalidate('0');
CREATE TRIGGER adjustment AFTER INSERT ON loom.moves FOR EACH ROW
 WHEN(NEW.leg NOT IN ('credit','fee','reserve','release','payment')) EXECUTE FUNCTION loom.invalidate('1');
CREATE TRIGGER receipt AFTER INSERT ON loom.operations FOR EACH ROW WHEN(NEW.kind='deposit') EXECUTE FUNCTION loom.invalidate('1');
CREATE TRIGGER oversized AFTER INSERT ON loom.oversize FOR EACH ROW EXECUTE FUNCTION loom.invalidate('1');
CREATE TRIGGER custody AFTER INSERT ON loom.quarantine FOR EACH ROW EXECUTE FUNCTION loom.invalidate('1');
CREATE TRIGGER returned AFTER INSERT ON loom.returns FOR EACH ROW EXECUTE FUNCTION loom.invalidate('1');
CREATE TRIGGER rotated AFTER INSERT ON loom.treasury_changes FOR EACH ROW EXECUTE FUNCTION loom.invalidate('1');
CREATE TRIGGER outflow AFTER INSERT ON loom.outflows FOR EACH ROW EXECUTE FUNCTION loom.invalidate('1');
CREATE TRIGGER settlement AFTER UPDATE ON loom.operations FOR EACH ROW
 WHEN(NEW.state='confirmed' AND OLD.state<>NEW.state) EXECUTE FUNCTION loom.invalidate('1');

CREATE VIEW loom.coverage AS
 SELECT CASE
 WHEN h.failure IS NOT NULL OR h.success IS NULL OR (h.report->>'Ticket')::bigint IS DISTINCT FROM f.ticket
 OR (h.report->>'Risk')::bigint IS DISTINCT FROM f.risk THEN 'unknown'
 WHEN f.started<=now()-interval '6 minutes' THEN 'stale'
 WHEN h.report->>'Deficit'='true' THEN 'deficit'
 WHEN h.report->>'Deficit'='false' THEN 'healthy'
 ELSE 'unknown' END AS state
 FROM loom.fence f LEFT JOIN loom.health h ON h.stage='reconcile';

CREATE TABLE loom.work_results (
 operation uuid PRIMARY KEY REFERENCES loom.operations, error_code text, attempted timestamptz NOT NULL
);

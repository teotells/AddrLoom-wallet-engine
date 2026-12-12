-- Apply once to databases created at 3f662bb, before deploying the new binary.
ALTER TABLE loom.operations ADD COLUMN last_send timestamptz;
CREATE TABLE loom.deposit_blocks (
 operation uuid PRIMARY KEY REFERENCES loom.operations, height bigint NOT NULL REFERENCES loom.blocks
);
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.deposit_blocks FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE TABLE loom.oversize (
 txid text NOT NULL, log_index integer NOT NULL, height bigint NOT NULL REFERENCES loom.blocks,
 source text NOT NULL, destination text NOT NULL, amount numeric(78,0) NOT NULL CHECK(amount>9223372036854775807),
 PRIMARY KEY(txid,log_index)
);
CREATE TABLE loom.quarantine (
 address text PRIMARY KEY, reason text NOT NULL, detected timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE loom.attempts (
 txid text PRIMARY KEY, operation uuid NOT NULL REFERENCES loom.operations,
 plan jsonb NOT NULL, signature text, outcome text NOT NULL CHECK(outcome IN ('expired','failed','confirmed')),
 recorded timestamptz NOT NULL DEFAULT clock_timestamp()
);
INSERT INTO loom.attempts(txid,operation,plan,signature,outcome)
 SELECT txid,id,plan,signature,state FROM loom.operations WHERE state IN ('failed','confirmed') AND plan IS NOT NULL;
CREATE FUNCTION loom.archive_attempt() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF OLD.state IN ('signing','submitted') AND NEW.state IN ('failed','confirmed','ready') AND OLD.plan IS NOT NULL THEN
 INSERT INTO loom.attempts(txid,operation,plan,signature,outcome) VALUES
 (OLD.txid,OLD.id,OLD.plan,OLD.signature,CASE WHEN NEW.state='ready' THEN 'expired' ELSE NEW.state END);
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER archive_attempt AFTER UPDATE ON loom.operations FOR EACH ROW EXECUTE FUNCTION loom.archive_attempt();
CREATE TABLE loom.retries (
 txid text PRIMARY KEY REFERENCES loom.attempts, evidence text NOT NULL, at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE loom.broadcasts (
 claim text PRIMARY KEY, operation uuid NOT NULL REFERENCES loom.operations, txid text NOT NULL,
 started timestamptz NOT NULL DEFAULT clock_timestamp(), outcome text CHECK(outcome IN ('accepted','unknown','deferred'))
);
CREATE TABLE loom.health (
 stage text PRIMARY KEY, success timestamptz, failure timestamptz, error_code text, report jsonb
);
CREATE TABLE loom.treasury_changes (
 old_identity text NOT NULL, new_identity text NOT NULL, evidence text PRIMARY KEY, at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.treasury_changes FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.retries FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.attempts FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.oversize FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.quarantine FOR EACH ROW EXECUTE FUNCTION loom.immutable();

-- Transfers from inventory executed outside the daemon, including manual returns.
CREATE TABLE loom.outflows (
 txid text NOT NULL, log_index integer NOT NULL, height bigint NOT NULL REFERENCES loom.blocks,
 source text NOT NULL, destination text NOT NULL, amount numeric(78,0) NOT NULL,
 PRIMARY KEY(txid,log_index)
);
CREATE TABLE loom.returns (
 reference text PRIMARY KEY, txid text UNIQUE NOT NULL, log_index integer NOT NULL,
 evidence text NOT NULL, recorded timestamptz NOT NULL DEFAULT clock_timestamp(),
 FOREIGN KEY(txid,log_index) REFERENCES loom.outflows
);
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.outflows FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.returns FOR EACH ROW EXECUTE FUNCTION loom.immutable();

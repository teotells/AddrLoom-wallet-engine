CREATE SCHEMA loom;
-- A database belongs to exactly one network, asset and pool.
CREATE TABLE loom.chain (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 pool text NOT NULL REFERENCES addrloom.pools(name),
 identity text NOT NULL, height bigint NOT NULL, hash text NOT NULL
);
CREATE TABLE loom.blocks (
 height bigint PRIMARY KEY, hash text UNIQUE NOT NULL, stamp timestamptz NOT NULL
);
CREATE TABLE loom.operations (
 id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
 kind text NOT NULL CHECK(kind IN ('deposit','withdraw','sweep','cold','refill')),
 reference text NOT NULL, owner_id text NOT NULL,
 source text NOT NULL, destination text NOT NULL,
 amount bigint NOT NULL CHECK(amount>0), fee bigint NOT NULL CHECK(fee>=0),
 state text NOT NULL CHECK(state IN ('held','review','rejected','credited','ready','resources','signing','submitted','confirmed','failed')),
 decision text NOT NULL DEFAULT '', evidence text NOT NULL DEFAULT '',
 txid text, plan jsonb, signature text, created timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated timestamptz NOT NULL DEFAULT clock_timestamp(),
 UNIQUE(kind,reference)
);
CREATE UNIQUE INDEX one_send ON loom.operations(txid) WHERE kind<>'deposit';
CREATE INDEX process ON loom.operations(state,updated);
CREATE INDEX history ON loom.operations(owner_id,created DESC);
-- Each row transfers the same positive integer between two accounts.
CREATE TABLE loom.moves (
 operation uuid NOT NULL REFERENCES loom.operations(id),
 leg text NOT NULL, src text NOT NULL, dst text NOT NULL,
 units bigint NOT NULL CHECK(units>0), CHECK(src<>dst),
 PRIMARY KEY(operation, leg)
);
CREATE INDEX by_src ON loom.moves(src);
CREATE INDEX by_dst ON loom.moves(dst);
CREATE VIEW loom.balances AS
 SELECT account,sum(delta) units FROM (
 SELECT src account,-units delta FROM loom.moves
 UNION ALL SELECT dst,units FROM loom.moves
 ) t GROUP BY account;
CREATE TABLE loom.events (
 seq bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 operation uuid NOT NULL REFERENCES loom.operations(id), state text NOT NULL,
 at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE FUNCTION loom.record_event() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' OR OLD.state<>NEW.state THEN
 INSERT INTO loom.events(operation,state) VALUES(NEW.id,NEW.state);
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER record_event AFTER INSERT OR UPDATE ON loom.operations
 FOR EACH ROW EXECUTE FUNCTION loom.record_event();
CREATE FUNCTION loom.immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN RAISE EXCEPTION 'append-only record'; END $$;
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.moves FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.events FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.blocks FOR EACH ROW EXECUTE FUNCTION loom.immutable();
CREATE UNIQUE INDEX one_inflight ON loom.operations(source) WHERE state IN ('signing','submitted');
CREATE TABLE loom.expired (
 txid text PRIMARY KEY, operation uuid NOT NULL REFERENCES loom.operations(id),
 height bigint NOT NULL REFERENCES loom.blocks(height), evidence text NOT NULL
);
CREATE TRIGGER immutable BEFORE UPDATE OR DELETE ON loom.expired FOR EACH ROW EXECUTE FUNCTION loom.immutable();

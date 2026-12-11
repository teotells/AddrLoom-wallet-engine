CREATE SCHEMA addrloom;

CREATE TABLE addrloom.pools (
    name text COLLATE "C" PRIMARY KEY,
    paused boolean NOT NULL DEFAULT true,
    height bigint NOT NULL DEFAULT 0,
    hash text NOT NULL DEFAULT ''
);

CREATE TABLE addrloom.slots (
    address text COLLATE "C" PRIMARY KEY CHECK (length(address) = 34),
    pool text COLLATE "C" NOT NULL REFERENCES addrloom.pools(name),
    position bigint GENERATED ALWAYS AS IDENTITY,
    proof bytea NOT NULL CHECK (octet_length(proof) = 65),
    state text NOT NULL DEFAULT 'free' CHECK (state IN ('free','held','current','former')),
    owner_id text COLLATE "C",
    request_id text COLLATE "C",
    actor text, reason text,
    previous text REFERENCES addrloom.slots(address),
    targeted boolean,
    height bigint, hash text, issued_at timestamptz,
    UNIQUE (pool, request_id),
    UNIQUE (previous),
    CHECK (CASE WHEN state IN ('free','held') THEN
        num_nonnulls(owner_id,request_id,actor,reason,previous,targeted,height,hash,issued_at) = 0
    ELSE
        num_nonnulls(owner_id,request_id,actor,reason,targeted,height,hash,issued_at) = 8
        AND height > 0 AND length(hash) = 64
    END)
);
CREATE UNIQUE INDEX one_current ON addrloom.slots(pool,owner_id) WHERE state='current';
CREATE UNIQUE INDEX one_origin ON addrloom.slots(pool,owner_id) WHERE previous IS NULL AND owner_id IS NOT NULL;
CREATE INDEX available ON addrloom.slots(pool,position) WHERE state='free';
CREATE INDEX owner_history ON addrloom.slots(pool,owner_id,issued_at);

-- A released or restored address must never enter the queue a second time.
CREATE FUNCTION addrloom.protect() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP='UPDATE' AND (NEW.address,NEW.pool,NEW.position,NEW.proof)
        IS NOT DISTINCT FROM (OLD.address,OLD.pool,OLD.position,OLD.proof) THEN
        IF OLD.state='free' AND NEW.state IN ('current','held') THEN
            IF NEW.previous IS NOT NULL AND NOT EXISTS (
                SELECT FROM addrloom.slots WHERE address=NEW.previous
                AND pool=NEW.pool AND owner_id=NEW.owner_id AND state='former'
            ) THEN RAISE EXCEPTION 'invalid predecessor';
            END IF;
            RETURN NEW;
        END IF;
        IF OLD.state='current' AND NEW.state='former' THEN
            OLD.state := 'former';
            IF NEW IS NOT DISTINCT FROM OLD THEN RETURN NEW; END IF;
        END IF;
    END IF;
    RAISE EXCEPTION 'forbidden address transition';
END $$;
CREATE TRIGGER protect BEFORE UPDATE OR DELETE ON addrloom.slots
    FOR EACH ROW EXECUTE FUNCTION addrloom.protect();

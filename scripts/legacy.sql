-- Applied before upgrade.sql. Save every original column, including pending plans.
INSERT INTO loom.blocks VALUES(500,repeat('e',64),now());
INSERT INTO loom.operations(kind,reference,owner_id,source,destination,amount,fee,state,txid,plan,signature)
SELECT kind,ref,'legacy',ref,'target',100,0,state,
 CASE WHEN state<>'ready' THEN repeat(ch,64) END,
 CASE WHEN kind<>'deposit' AND state<>'ready' THEN jsonb_build_object('ID',ref,'Timestamp',1000) END,
 CASE WHEN state IN ('submitted','confirmed','failed') THEN repeat(ch,130) END
FROM (VALUES ('deposit','dep','credited','a'),('sweep','ok','confirmed','b'),
 ('sweep','bad','failed','c'),('withdraw','pending','signing','d'),
 ('withdraw','signed','submitted','e'),('sweep','expired','ready','f')) x(kind,ref,state,ch);
INSERT INTO loom.moves SELECT id,'credit','chain','available/legacy',amount FROM loom.operations WHERE kind='deposit';
INSERT INTO loom.expired SELECT repeat('f',64),id,500,'case' FROM loom.operations WHERE reference='expired';
CREATE TABLE public.before_upgrade AS SELECT
 (SELECT jsonb_agg(o ORDER BY id) FROM loom.operations o) ops,
 (SELECT jsonb_agg(m ORDER BY operation,leg) FROM loom.moves m) moves,
 (SELECT jsonb_agg(b ORDER BY account) FROM loom.balances b) balances,
 (SELECT jsonb_agg(e ORDER BY seq) FROM loom.events e) events,
 (SELECT jsonb_agg(x ORDER BY txid) FROM loom.expired x) expired;

GRANT USAGE ON SCHEMA loom TO loom_app;
GRANT SELECT ON ALL TABLES IN SCHEMA loom TO loom_app;
GRANT INSERT ON loom.moves, loom.operations, loom.blocks, loom.chain, loom.events TO loom_app;
GRANT UPDATE (state, decision, evidence, txid, plan, signature, updated) ON loom.operations TO loom_app;
GRANT UPDATE (height, hash) ON loom.chain TO loom_app;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA loom TO loom_app;
GRANT INSERT ON loom.expired TO loom_app;

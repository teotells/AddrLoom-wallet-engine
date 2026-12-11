GRANT USAGE ON SCHEMA addrloom TO loom_app;
GRANT SELECT ON addrloom.pools, addrloom.slots TO loom_app;
GRANT UPDATE (height, hash) ON addrloom.pools TO loom_app;
GRANT UPDATE (state, owner_id, request_id, actor, reason, previous, targeted,
              height, hash, issued_at) ON addrloom.slots TO loom_app;

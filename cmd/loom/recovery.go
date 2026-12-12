package main

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teotells/AddrLoom-wallet-engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

// Maintenance commands require an operator login, a stopped service and a paused pool.
func maintenance(ctx context.Context, db *pgxpool.Pool, pool, evidence string, fn func(pgx.Tx) error) error {
	if !tron.ID.MatchString(evidence) {
		return addrloom.ErrInput
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var paused bool
		if e := tx.QueryRow(ctx, "SELECT paused FROM addrloom.pools JOIN loom.chain ON name=pool WHERE name=$1 FOR UPDATE", pool).Scan(&paused); e != nil {
			return e
		}
		if !paused {
			return addrloom.ErrConflict
		}
		if e := fn(tx); e != nil {
			return e
		}
		_, e := tx.Exec(ctx, "DELETE FROM loom.health WHERE stage='reconcile'")
		return e
	})
}

func changeTreasury(ctx context.Context, db *pgxpool.Pool, pool, oldHot, oldCold, hot, cold, evidence string) error {
	for _, a := range []string{hot, cold, oldHot, oldCold} {
		if _, ok := tron.Payload(a); !ok {
			return addrloom.ErrInput
		}
	}
	return maintenance(ctx, db, pool, evidence, func(tx pgx.Tx) error {
		var old string
		var busy bool
		e := tx.QueryRow(ctx, `SELECT identity,
 EXISTS(SELECT FROM loom.operations WHERE kind<>'deposit' AND
 (state NOT IN ('confirmed','failed','rejected') OR (kind='sweep' AND state='failed')))
 OR EXISTS(SELECT FROM addrloom.slots WHERE address IN ($1,$2))
 OR EXISTS(SELECT FROM loom.quarantine WHERE address IN ($1,$2))
 FROM loom.chain`, hot, cold).Scan(&old, &busy)
		if e != nil {
			return e
		}
		parts := strings.Split(old, "/")
		if busy || len(parts) != 7 || parts[3] != oldHot || parts[4] != oldCold || hot == cold || hot == parts[2] || cold == parts[2] || hot == oldHot && cold == oldCold {
			return addrloom.ErrConflict
		}
		parts[3], parts[4] = hot, cold
		next := strings.Join(parts, "/")
		if _, e = tx.Exec(ctx, "INSERT INTO loom.treasury_changes(old_identity,new_identity,evidence) VALUES($1,$2,$3)", old, next, evidence); e != nil {
			return e
		}
		_, e = tx.Exec(ctx, "UPDATE loom.chain SET identity=$1", next)
		return e
	})
}

// Record one already finalized external return. Do not construct or broadcast payments.
// The exact reverse transfer must have been observed by both providers.
func recordReturn(ctx context.Context, db *pgxpool.Pool, pool, reference, txid, evidence string) error {
	return maintenance(ctx, db, pool, evidence, func(tx pgx.Tx) error {
		tag, e := tx.Exec(ctx, `WITH deposits AS (
 SELECT reference,source,destination,amount,height FROM loom.operations JOIN loom.deposit_blocks ON id=operation WHERE kind='deposit' AND origin='external' AND state IN ('held','rejected')
 UNION ALL SELECT txid||'.'||log_index,source,destination,amount,height FROM loom.oversize WHERE origin='external')
 INSERT INTO loom.returns(reference,txid,log_index,evidence)
 SELECT d.reference,o.txid,o.log_index,$3 FROM deposits d JOIN loom.outflows o
 ON d.source=o.destination AND d.destination=o.source AND d.amount=o.amount
 WHERE d.reference=$1 AND o.txid=$2 AND o.height>d.height AND o.txid<>split_part(d.reference,'.',1)
 AND NOT EXISTS(SELECT FROM addrloom.slots WHERE address=d.source)`, reference, txid, evidence)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return addrloom.ErrConflict
		}
		return nil
	})
}

// Package engine accounts for a single TRC-20 asset in base units.
package engine

import (
	"context"
	_ "embed"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teotells/AddrLoom-wallet-engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

//go:embed schema.sql
var baseSchema string

//go:embed upgrade.sql
var upgrade string

//go:embed coverage.sql
var coverageSchema string

var Schema = baseSchema + upgrade + coverageSchema

type Config struct {
	// Enable native snapshots only on verified monotonic, non-load-balanced backends.
	MonotonicFinalized bool
	// Optional batch adapter on each provider. Native reads require a stable finalized tip.
	SnapshotPath                                      string
	Mode, AppKey, OpsKey                              string
	Network                                           addrloom.Network
	Hot, Cold                                         string
	DepositFee, WithdrawalFee, Minimum, MaxWithdrawal int64
	Anchor                                            addrloom.Checkpoint
	Energy, Bandwidth, FeeLimit                       int64
	ResourceURL, ResourceKey                          string
	RiskURL, RiskKey                                  string
}
type Service struct {
	DB *pgxpool.Pool
	Config
}

var (
	invalid      = errors.New("invalid_input")
	conflict     = errors.New("state_conflict")
	insufficient = errors.New("insufficient_balance")
	unsafe       = errors.New("chain_unavailable")
)

type Operation struct {
	ID, Kind, Reference, Owner, Source, Destination string
	Amount                                          int64 `json:",string"`
	Fee                                             int64 `json:",string"`
	State, Decision, Evidence, TxID                 string
	Created, Updated                                time.Time
}

const columns = `id::text,kind,reference,owner_id,source,destination,amount,fee,state,decision,evidence,coalesce(txid,''),created,updated`

func read(row pgx.Row) (Operation, error) {
	var o Operation
	err := row.Scan(&o.ID, &o.Kind, &o.Reference, &o.Owner, &o.Source, &o.Destination, &o.Amount, &o.Fee, &o.State, &o.Decision, &o.Evidence, &o.TxID, &o.Created, &o.Updated)
	return o, err
}

func (s *Service) write(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var paused bool
		if err := tx.QueryRow(ctx, "SELECT paused FROM addrloom.pools WHERE name=$1 FOR UPDATE", s.Network.Pool).Scan(&paused); err != nil {
			return err
		}
		if paused {
			return addrloom.ErrPaused
		}
		return fn(tx)
	})
}

func move(ctx context.Context, tx pgx.Tx, id, leg, from, to string, amount int64) error {
	if amount == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, "INSERT INTO loom.moves VALUES($1,$2,$3,$4,$5)", id, leg, from, to, amount)
	return err
}

func create(ctx context.Context, tx pgx.Tx, o Operation) (Operation, error) {
	return read(tx.QueryRow(ctx, `INSERT INTO loom.operations(kind,reference,owner_id,source,destination,amount,fee,state,txid)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,nullif($9,'')) RETURNING `+columns, o.Kind, o.Reference, o.Owner, o.Source, o.Destination, o.Amount, o.Fee, o.State, o.TxID))
}

func (s *Service) send(ctx context.Context, kind, owner, key, dest string, n int64) (o Operation, err error) {
	if !tron.ID.MatchString(key) || !tron.ID.MatchString(owner) || n < 1 {
		return o, invalid
	}
	from, fee, state := s.Hot, int64(0), "ready"
	switch kind {
	case "withdraw":
		if _, ok := tron.Payload(dest); !ok || dest == s.Hot || dest == s.Cold || dest == s.Network.Token {
			return o, invalid
		}
		fee, state = s.WithdrawalFee, "review"
	case "cold":
		dest = s.Cold
	case "refill":
		from, dest = s.Cold, s.Hot
	default:
		return o, invalid
	}
	err = s.write(ctx, func(tx pgx.Tx) error {
		prior, e := read(tx.QueryRow(ctx, "SELECT "+columns+" FROM loom.operations WHERE kind=$1 AND reference=$2", kind, key))
		if e == nil {
			if prior.Amount != n || prior.Destination != dest || prior.Owner != owner {
				return conflict
			}
			o = prior
			return nil
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		if kind == "withdraw" {
			if n > s.MaxWithdrawal || n > math.MaxInt64-fee {
				return invalid
			}
			var allowed, covered bool
			e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM addrloom.slots WHERE pool=$1 AND owner_id=$2 AND state='current')
     AND NOT EXISTS(SELECT FROM addrloom.slots WHERE address=$3),
     EXISTS(SELECT FROM loom.balances WHERE account=$4 AND units>=$5::bigint)`, s.Network.Pool, owner, dest, "available/"+owner, n+fee).Scan(&allowed, &covered)
			if e != nil {
				return e
			}
			if !allowed {
				return invalid
			}
			if !covered {
				return insufficient
			}
		}
		o, e = create(ctx, tx, Operation{Kind: kind, Owner: owner, Reference: key, Source: from, Destination: dest, Amount: n, Fee: fee, State: state})
		if e == nil && kind == "withdraw" {
			e = move(ctx, tx, o.ID, "reserve", "available/"+owner, "reserved/"+owner, n+fee)
		}
		return e
	})
	return
}

func (s *Service) decide(ctx context.Context, id, decision, evidence string, provider bool) (o Operation, err error) {
	if !tron.ID.MatchString(evidence) || (decision != "approve" && decision != "reject") || provider != (s.RiskURL != "") {
		return o, invalid
	}
	if decision == "approve" && s.Mode != "demo" {
		prior, e := read(s.DB.QueryRow(ctx, "SELECT "+columns+" FROM loom.operations WHERE id=$1", id))
		if e != nil {
			return o, e
		}
		if prior.Kind == "deposit" && prior.State == "review" {
			if e = s.custody(context.WithValue(ctx, operationKey, id), prior.Destination); e != nil {
				return o, e
			}
		}
	}
	err = s.write(ctx, func(tx pgx.Tx) error {
		var e error
		o, e = read(tx.QueryRow(ctx, "SELECT "+columns+" FROM loom.operations WHERE id=$1", id))
		if e != nil {
			return e
		}
		if o.State != "review" {
			if o.Decision == decision && o.Evidence == evidence {
				return nil
			}
			return conflict
		}
		next := "rejected"
		switch o.Kind {
		case "deposit":
			if decision == "approve" {
				if e = s.canPay(ctx, tx, o.Destination); e != nil {
					return e
				}
				next = "credited"
				if e = move(ctx, tx, id, "credit", "chain", "available/"+o.Owner, o.Amount-o.Fee); e != nil {
					return e
				}
				if e = move(ctx, tx, id, "fee", "chain", "fees", o.Fee); e != nil {
					return e
				}
				_, e = create(ctx, tx, Operation{Kind: "sweep", Reference: id, Owner: o.Owner, Source: o.Destination, Destination: s.Hot, Amount: o.Amount, State: "ready"})
				if e != nil {
					return e
				}
			}
		case "withdraw":
			if decision == "approve" {
				next = "ready"
			} else if e = release(ctx, tx, o); e != nil {
				return e
			}
		default:
			return conflict
		}
		o, e = read(tx.QueryRow(ctx, `UPDATE loom.operations SET decision=$2,evidence=$3,state=$4,updated=clock_timestamp() WHERE id=$1 RETURNING `+columns, id, decision, evidence, next))
		return e
	})
	return
}

func release(ctx context.Context, tx pgx.Tx, o Operation) error {
	return move(ctx, tx, o.ID, "release", "reserved/"+o.Owner, "available/"+o.Owner, o.Amount+o.Fee)
}

func finish(ctx context.Context, tx pgx.Tx, o Operation, success bool) error {
	if o.State != "submitted" && o.State != "signing" {
		return conflict
	}
	state := "failed"
	if success {
		state = "confirmed"
	}
	if o.Kind == "withdraw" {
		if success {
			if err := move(ctx, tx, o.ID, "payment", "reserved/"+o.Owner, "chain", o.Amount); err != nil {
				return err
			}
			if err := move(ctx, tx, o.ID, "fee", "reserved/"+o.Owner, "fees", o.Fee); err != nil {
				return err
			}
		} else if err := release(ctx, tx, o); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, "UPDATE loom.operations SET state=$2,updated=clock_timestamp() WHERE id=$1", o.ID, state)
	return err
}

type Transfer struct {
	TxID     string
	Index    int
	From, To string
	Amount   int64
}

func (s *Service) receive(ctx context.Context, tx pgx.Tx, tip addrloom.Checkpoint, t Transfer) (Operation, error) {
	var owner string
	var valid bool
	err := tx.QueryRow(ctx, `SELECT coalesce(owner_id,''),coalesce(b.hash=a.hash AND a.height<$3 AND a.issued_at<$4,false)
 FROM addrloom.slots a LEFT JOIN loom.blocks b ON b.height=a.height
 WHERE a.pool=$1 AND a.address=$2`, s.Network.Pool, t.To, tip.Height, tip.Time).Scan(&owner, &valid)
	if err != nil {
		return Operation{}, err
	}
	state := "held"
	if valid && owner != "" && t.Amount >= s.Minimum && t.Amount > s.DepositFee && t.From != s.Hot && t.From != s.Cold {
		var internal bool
		if err = tx.QueryRow(ctx, "SELECT loom.origin($1)<>'external'", t.From).Scan(&internal); err != nil {
			return Operation{}, err
		}
		if !internal {
			state = "review"
		}
	}
	ref := t.TxID + "." + strconv.Itoa(t.Index)
	return create(ctx, tx, Operation{Kind: "deposit", Reference: ref, Owner: owner, Source: t.From, Destination: t.To, Amount: t.Amount, Fee: s.DepositFee, TxID: t.TxID, State: state})
}

// Package addrloom assigns single-owner TRON deposit addresses from signed inventories.
package addrloom

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"regexp"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

// Schema is the initial migration. Apply it once with a schema owner.
//
//go:embed schema.sql
var Schema string

var (
	ErrInput    = errors.New("invalid request")
	ErrProof    = errors.New("invalid inventory or proof")
	ErrPaused   = errors.New("issuance paused")
	ErrConflict = errors.New("request ID reused with different arguments")
	ErrStale    = errors.New("current address differs from expected address")
	ErrEmpty    = errors.New("no available address")
	ErrUnknown  = errors.New("unknown pool, address or owner")
	ErrUnsafe   = errors.New("custody, balance or chain check failed")
	ErrBoundary = errors.New("receipt outside proven assignment")
)

func validAddress(s string) bool {
	_, ok := tron.Payload(s)
	return ok
}

var hashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func validProof(pool, addr string, proof []byte) bool {
	if len(proof) != 65 || proof[0] < 31 || proof[0] > 34 {
		return false
	}
	digest := tron.Challenge(pool, addr)
	pk, _, err := ecdsa.RecoverCompact(proof, digest[:])
	return err == nil && tron.Address(pk) == addr
}

// Register atomically appends an offline batch. Pin the digest via a separate trusted channel.
// Reimporting an address in its original pool does not change its state.
func Register(ctx context.Context, db *pgxpool.Pool, pool string, list []byte, pin string) error {
	if !tron.ID.MatchString(pool) || len(list) == 0 || len(list) > 166*10000 || list[len(list)-1] != '\n' {
		return ErrProof
	}
	d := sha256.Sum256(list)
	if hex.EncodeToString(d[:]) != pin {
		return ErrProof
	}
	seen := map[string]bool{}
	var addresses []string
	var proofs [][]byte
	for line := range bytes.SplitSeq(list[:len(list)-1], []byte{'\n'}) {
		if len(line) != 165 || line[34] != ' ' {
			return ErrProof
		}
		addr := string(line[:34])
		proof, err := hex.DecodeString(string(line[35:]))
		if err != nil || seen[addr] || !validProof(pool, addr, proof) {
			return ErrProof
		}
		seen[addr] = true
		addresses = append(addresses, addr)
		proofs = append(proofs, proof)
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO addrloom.pools(name) VALUES($1) ON CONFLICT DO NOTHING", pool); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT FROM addrloom.pools WHERE name=$1 FOR UPDATE", pool); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO addrloom.slots(pool,address,proof)
    SELECT $1,a,p FROM unnest($2::text[],$3::bytea[]) WITH ORDINALITY AS batch(a,p,i)
    ORDER BY i ON CONFLICT(address) DO NOTHING`, pool, addresses, proofs)
		if err != nil {
			return err
		}
		var count int
		if err = tx.QueryRow(ctx, "SELECT count(*) FROM addrloom.slots WHERE pool=$1 AND address=ANY($2)", pool, addresses).Scan(&count); err != nil {
			return err
		}
		if count != len(addresses) {
			return ErrProof
		}
		return nil
	})
}

// Pause controls new issues and reads of current payment instructions. History remains accessible.
func Pause(ctx context.Context, db *pgxpool.Pool, pool string, paused bool) error {
	tag, err := db.Exec(ctx, "UPDATE addrloom.pools SET paused=$2 WHERE name=$1", pool, paused)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrUnknown
	}
	return err
}

// Hold permanently quarantines a free address. An empty address pauses the pool and holds all free slots.
func Hold(ctx context.Context, db *pgxpool.Pool, pool, address string) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, "UPDATE addrloom.pools SET paused=paused OR $2='' WHERE name=$1", pool, address)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrUnknown
		}
		tag, err = tx.Exec(ctx, "UPDATE addrloom.slots SET state='held' WHERE pool=$1 AND state='free' AND ($2='' OR address=$2)", pool, address)
		if err == nil && address != "" && tag.RowsAffected() == 0 {
			return ErrEmpty
		}
		return err
	})
}

// Inspector must check the selected address against trusted chain sources before issuance.
type Inspector func(ctx context.Context, pool, address string) (Checkpoint, error)
type Checkpoint struct {
	Height int64
	Hash   string
	Time   time.Time
}

type Request struct {
	Pool, Owner, ID string
	Actor, Reason   string
	Expected        string // Empty for first assignment. Supply the current address to rotate.
	Target          string // Empty selects the next free address.
}

type Assignment struct {
	Address, Previous, Owner, RequestID string
	Height                              int64
	Hash                                string
	IssuedAt                            time.Time
	Current                             bool
}

const columns = `address,coalesce(previous,''),owner_id,request_id,height,hash,issued_at,state='current'`

func (a *Assignment) fields() []any {
	return []any{&a.Address, &a.Previous, &a.Owner, &a.RequestID, &a.Height, &a.Hash, &a.IssuedAt, &a.Current}
}

// Issue persists one assignment or replays the original result. A replay may now be historical.
func Issue(ctx context.Context, db *pgxpool.Pool, r Request, inspect Inspector) (Assignment, error) {
	for _, s := range []string{r.Pool, r.Owner, r.ID, r.Actor, r.Reason} {
		if !tron.ID.MatchString(s) {
			return Assignment{}, ErrInput
		}
	}
	if inspect == nil || r.Target != "" && (!validAddress(r.Target) || r.Target == r.Expected) || r.Expected != "" && !validAddress(r.Expected) {
		return Assignment{}, ErrInput
	}
	// Inspect with no open transaction. Repeat every check under the pool lock
	// before publishing, including candidate, replay, pause and checkpoint.
	var inspected string
	var tip Checkpoint
	for {
		var candidate string
		var a Assignment
		err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
			// Serialize changes per pool, including pause and recovery. Separate pools can issue concurrently.
			var paused bool
			var height int64
			var hash string
			err := tx.QueryRow(ctx, "SELECT paused,height,hash FROM addrloom.pools WHERE name=$1 FOR UPDATE", r.Pool).Scan(&paused, &height, &hash)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrUnknown
			}
			if err != nil {
				return err
			}
			if paused {
				return ErrPaused
			}
			var actor, reason string
			var targeted bool
			err = tx.QueryRow(ctx, "SELECT "+columns+",actor,reason,targeted FROM addrloom.slots WHERE pool=$1 AND request_id=$2", r.Pool, r.ID).Scan(append(a.fields(), &actor, &reason, &targeted)...)
			if err == nil {
				if a.Owner != r.Owner || a.Previous != r.Expected || targeted != (r.Target != "") || targeted && r.Target != a.Address || r.Actor != actor || r.Reason != reason {
					return ErrConflict
				}
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			var old string
			err = tx.QueryRow(ctx, "SELECT address FROM addrloom.slots WHERE pool=$1 AND owner_id=$2 AND state='current'", r.Pool, r.Owner).Scan(&old)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if old != r.Expected {
				return ErrStale
			}
			var next string
			var proof []byte
			err = tx.QueryRow(ctx, `SELECT address,proof FROM addrloom.slots WHERE pool=$1 AND state='free'
     AND ($2='' OR address=$2) ORDER BY position LIMIT 1 FOR UPDATE`, r.Pool, r.Target).Scan(&next, &proof)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrEmpty
			}
			if err != nil {
				return err
			}
			if !validProof(r.Pool, next, proof) {
				return ErrProof
			}
			if inspected != next {
				candidate = next
				return nil
			}
			if tip.Height < 1 || tip.Height < height || !hashPattern.MatchString(tip.Hash) || tip.Height == height && tip.Hash != hash {
				return ErrUnsafe
			}
			var now time.Time
			if err = tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
				return err
			}
			if age := now.Sub(tip.Time); age > 2*time.Minute || age < -15*time.Second {
				return ErrUnsafe
			}
			if old != "" {
				tag, err := tx.Exec(ctx, "UPDATE addrloom.slots SET state='former' WHERE address=$1 AND state='current'", old)
				if err != nil {
					return err
				}
				if tag.RowsAffected() != 1 {
					return ErrStale
				}
			}
			_, err = tx.Exec(ctx, "UPDATE addrloom.pools SET height=$2,hash=$3 WHERE name=$1", r.Pool, tip.Height, tip.Hash)
			if err != nil {
				return err
			}
			return tx.QueryRow(ctx, `UPDATE addrloom.slots SET state='current',owner_id=$2,request_id=$3,actor=$4,
   reason=$5,previous=nullif($6,''),targeted=$7,height=$8,hash=$9,issued_at=$10 WHERE address=$1 AND state='free' RETURNING `+columns,
				next, r.Owner, r.ID, r.Actor, r.Reason, old, r.Target != "", tip.Height, tip.Hash, now).Scan(a.fields()...)
		})
		if err != nil {
			return Assignment{}, err
		}
		if candidate == "" {
			return a, nil
		}
		inspected = candidate
		tip, err = inspect(ctx, r.Pool, candidate)
		if err != nil {
			return Assignment{}, ErrUnsafe
		}
	}
}

// GetOrCreate is the customer-facing operation. It returns the latest address even
// after an operator rotation or a concurrent assignment. IDs starting with open-
// are reserved for this helper.
func GetOrCreate(ctx context.Context, db *pgxpool.Pool, pool, owner string, inspect Inspector) (Assignment, error) {
	if !tron.ID.MatchString(pool) || !tron.ID.MatchString(owner) || inspect == nil {
		return Assignment{}, ErrInput
	}
	current, err := Current(ctx, db, pool, owner)
	if !errors.Is(err, ErrUnknown) {
		return current, err
	}
	id := sha256.Sum256([]byte(owner))
	r := Request{Pool: pool, Owner: owner, ID: "open-" + hex.EncodeToString(id[:]), Actor: "service", Reason: "initial"}
	a, err := Issue(ctx, db, r, inspect)
	if errors.Is(err, ErrStale) || (err == nil && !a.Current) {
		return Current(ctx, db, pool, owner)
	}
	return a, err
}

// Current returns the latest instruction. Recheck custody in the host before displaying it.
func Current(ctx context.Context, db *pgxpool.Pool, pool, owner string) (Assignment, error) {
	var a Assignment
	var paused bool
	err := db.QueryRow(ctx, `SELECT `+columns+`,(SELECT paused FROM addrloom.pools WHERE name=$1)
  FROM addrloom.slots WHERE pool=$1 AND owner_id=$2 AND state='current'`, pool, owner).Scan(append(a.fields(), &paused)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Assignment{}, ErrUnknown
	}
	if err != nil {
		return Assignment{}, err
	}
	if paused {
		return Assignment{}, ErrPaused
	}
	return a, nil
}

// Resolve identifies the historical owner of a confirmed receipt. canonical must return the
// block ID at the assignment height from the same finalized branch as the receipt.
func Resolve(ctx context.Context, db *pgxpool.Pool, pool, address string, height int64, at time.Time, canonical func(context.Context, int64) (string, error)) (Assignment, error) {
	var a Assignment
	err := db.QueryRow(ctx, "SELECT "+columns+" FROM addrloom.slots WHERE pool=$1 AND address=$2 AND owner_id IS NOT NULL", pool, address).Scan(a.fields()...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Assignment{}, ErrUnknown
	}
	if err != nil {
		return Assignment{}, err
	}
	if canonical == nil || height <= a.Height || !at.After(a.IssuedAt) {
		return Assignment{}, ErrBoundary
	}
	hash, err := canonical(ctx, a.Height)
	if err != nil || hash != a.Hash {
		return Assignment{}, ErrBoundary
	}
	return a, nil
}

package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/jackc/pgx/v5"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
	"google.golang.org/protobuf/encoding/protowire"
)

// Plan contains all fields the signer needs to reconstruct a TRC-20 transfer locally.
type Plan struct {
	ID, Genesis, Token, Source, Destination, Block string
	Amount                                         int64 `json:",string"`
	Timestamp, FeeLimit                            int64
}

func field(b []byte, n protowire.Number, x []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, n, protowire.BytesType), x)
}

func number(b []byte, n protowire.Number, x int64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(b, n, protowire.VarintType), uint64(x))
}

func (p Plan) raw() ([]byte, error) {
	a, sa := tron.Payload(p.Source)
	b, sb := tron.Payload(p.Destination)
	c, sc := tron.Payload(p.Token)
	if !sa || !sb || !sc || p.Source == p.Destination || p.Amount <= 0 || p.FeeLimit <= 0 || !hashOK(p.Genesis) || !hashOK(p.Block) || !tron.ID.MatchString(p.ID) || p.Timestamp <= 0 {
		return nil, invalid
	}
	block, _ := hex.DecodeString(p.Block)
	data, _ := hex.DecodeString(fmt.Sprintf("%s%064x%064x", topic("transfer(address,uint256)")[:8], b, p.Amount))
	trigger := field(nil, 1, append([]byte{0x41}, a...))
	trigger = field(trigger, 2, append([]byte{0x41}, c...))
	trigger = field(trigger, 4, data)
	anyMsg := field(nil, 1, []byte("type.googleapis.com/protocol.TriggerSmartContract"))
	anyMsg = field(anyMsg, 2, trigger)
	contract := field(number(nil, 1, 31), 2, anyMsg)
	raw := field(nil, 1, block[6:8])
	raw = field(raw, 4, block[8:16])
	raw = number(raw, 8, p.Timestamp+600000)
	// Unique transaction data avoids identical IDs for simultaneous equal payments.
	raw = field(raw, 10, []byte(p.ID))
	raw = field(raw, 11, contract)
	raw = number(raw, 14, p.Timestamp)
	return number(raw, 18, p.FeeLimit), nil
}

func (p Plan) Digest() ([32]byte, error) {
	raw, e := p.raw()
	return sha256.Sum256(raw), e
}

func (p Plan) signed(signature string) (string, error) {
	sig, e := hex.DecodeString(signature)
	if e != nil || len(sig) != 65 || sig[64] > 1 {
		return "", invalid
	}
	raw, e := p.raw()
	if e != nil {
		return "", e
	}
	digest := sha256.Sum256(raw)
	pub, _, e := ecdsa.RecoverCompact(append([]byte{sig[64] + 27}, sig[:64]...), digest[:])
	if e != nil || tron.Address(pub) != p.Source {
		return "", invalid
	}
	return hex.EncodeToString(field(field(nil, 1, raw), 2, sig)), nil
}

func (s *Service) prepare(ctx context.Context, o Operation) error {
	if s.Mode != "demo" {
		var busy bool
		if err := s.DB.QueryRow(ctx, "SELECT EXISTS(SELECT FROM loom.operations WHERE source=$1 AND state IN ('signing','submitted'))", o.Source).Scan(&busy); err != nil {
			return err
		}
		if busy {
			return nil
		}
	}
	ok := s.Mode == "demo" || s.available(ctx, o, true)
	return s.write(ctx, func(tx pgx.Tx) error {
		var current string
		if e := tx.QueryRow(ctx, "SELECT state FROM loom.operations WHERE id=$1", o.ID).Scan(&current); e != nil {
			return e
		}
		if current != "ready" && current != "resources" {
			return conflict
		}
		if s.Mode != "demo" && ok {
			var busy bool
			if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM loom.operations WHERE source=$1 AND state IN ('signing','submitted'))", o.Source).Scan(&busy); err != nil {
				return err
			}
			if busy {
				ok = false
			}
		}
		if !ok {
			_, err := tx.Exec(ctx, "UPDATE loom.operations SET state='resources',updated=clock_timestamp() WHERE id=$1", o.ID)
			return err
		}
		if s.Mode == "demo" {
			_, err := tx.Exec(ctx, "UPDATE loom.operations SET state='submitted',txid=$2,updated=clock_timestamp() WHERE id=$1", o.ID, topic(o.ID))
			if err != nil {
				return err
			}
			o.State = "submitted"
			return finish(ctx, tx, o, true)
		}
		if err := s.canPay(ctx, tx, o.Source); err != nil {
			return err
		}
		var block string
		var stamp time.Time
		if err := tx.QueryRow(ctx, "SELECT hash,stamp FROM loom.blocks ORDER BY height DESC LIMIT 1").Scan(&block, &stamp); err != nil {
			return err
		}
		if time.Since(stamp) > 2*time.Minute || time.Since(stamp) < -15*time.Second {
			return unsafe
		}
		p := Plan{o.ID, s.Network.Genesis, s.Network.Token, o.Source, o.Destination, block, o.Amount, time.Now().UnixMilli(), s.FeeLimit}
		d, e := p.Digest()
		if e != nil {
			return e
		}
		tag, e := tx.Exec(ctx, `UPDATE loom.operations SET state='signing',plan=$2,txid=$3,updated=clock_timestamp()
 WHERE id=$1 AND NOT EXISTS(SELECT FROM loom.attempts WHERE txid=$3)
 AND NOT EXISTS(SELECT FROM loom.expired WHERE txid=$3)`, o.ID, p, hex.EncodeToString(d[:]))
		if e == nil && tag.RowsAffected() != 1 {
			return conflict
		}
		return e
	})
}

func (s *Service) submit(ctx context.Context, id, signature string) error {
	if s.Mode != "live" {
		return conflict
	}
	return s.write(ctx, func(tx pgx.Tx) error {
		var p Plan
		var state, sig string
		if err := tx.QueryRow(ctx, "SELECT plan,state,coalesce(signature,'') FROM loom.operations WHERE id=$1 AND plan IS NOT NULL", id).Scan(&p, &state, &sig); err != nil {
			return err
		}
		if sig != "" && sig == signature {
			return nil
		}
		if state != "signing" || time.Now().UnixMilli() >= p.Timestamp+600000 {
			return conflict
		}
		if _, err := p.signed(signature); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE loom.operations SET state='submitted',signature=$2,updated=clock_timestamp() WHERE id=$1", id, signature)
		return err
	})
}

// Broadcast only the exact persisted transaction. A timeout never releases a reservation.
func (s *Service) broadcast(ctx context.Context, id string) error {
	ctx = context.WithValue(ctx, operationKey, id)
	var p Plan
	var signature, txid string
	claim := random()
	err := s.write(ctx, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `UPDATE loom.operations SET last_send=clock_timestamp()
 WHERE id=$1 AND state='submitted' RETURNING plan,signature,txid`, id).Scan(&p, &signature, &txid); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO loom.broadcasts(claim,operation,txid) VALUES($1,$2,$3)", claim, id, txid)
		return err
	})
	if err != nil {
		return err
	}
	outcome := "deferred"
	defer func() {
		// A crash leaves a NULL result. Both NULL and unknown require receipt reconciliation.
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if _, e := s.DB.Exec(save, `UPDATE loom.broadcasts SET outcome=$3 WHERE claim=$1 AND txid=$2 AND outcome IS NULL`, claim, txid, outcome); e != nil {
			LogFailure(save, "save_broadcast", id, e)
		}
	}()
	if time.Now().UnixMilli() >= p.Timestamp+600000 {
		return conflict
	}
	wire, e := p.signed(signature)
	if e != nil {
		return e
	}
	hash, _ := p.Digest()
	if hex.EncodeToString(hash[:]) != txid || p.ID != id || p.Token != s.Network.Token || p.Genesis != s.Network.Genesis {
		return unsafe
	}
	if e = s.custody(ctx, p.Source); e != nil {
		return e
	}
	if !s.available(ctx, Operation{Source: p.Source, Amount: p.Amount}, false) {
		return unsafe
	}
	// Revalidate after slow preflight. A pause cannot recall a send already authorized.
	if e = s.write(ctx, func(tx pgx.Tx) error {
		var valid bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM loom.operations WHERE id=$1 AND state='submitted' AND txid=$2 AND signature=$3 AND plan=$4 AND source=$5 AND destination=$6 AND amount=$7)`, id, txid, signature, p, p.Source, p.Destination, p.Amount).Scan(&valid); e != nil {
			return e
		}
		if !valid || time.Now().UnixMilli() >= p.Timestamp+600000 {
			return conflict
		}
		return s.canPay(ctx, tx, p.Source)
	}); e != nil {
		return e
	}
	var reply struct {
		Result bool
		TxID   string
	}
	outcome = "unknown"
	if e = s.post(ctx, s.Network.Nodes[0], "/wallet/broadcasthex", map[string]string{"transaction": wire}, &reply); e != nil || !reply.Result || reply.TxID != txid {
		return unsafe
	}
	outcome = "accepted"
	return nil
}

func (s *Service) screen(ctx context.Context, o Operation) error {
	var reply struct{ ID, Decision, Evidence string }
	node := s.Network.Nodes[0]
	node.URL = s.RiskURL
	node.Headers = map[string][]string{"Authorization": {"Bearer " + s.RiskKey}, "Idempotency-Key": {o.ID}}
	if s.post(ctx, node, "", o, &reply) != nil || reply.ID != o.ID {
		return unsafe
	}
	if reply.Decision == "review" {
		return nil
	}
	_, err := s.decide(ctx, o.ID, reply.Decision, reply.Evidence, true)
	return err
}

// Pick a bounded batch. Touch each attempt so a blocked source cannot starve the queue.
func (s *Service) Work(ctx context.Context) error {
	states := []string{"ready", "resources"}
	if s.RiskURL != "" {
		states = append(states, "review")
	}
	if s.Mode == "live" {
		states = append(states, "submitted")
	}
	if s.Mode == "observe" {
		return nil
	}
	rows, err := s.DB.Query(ctx, "SELECT "+columns+` FROM loom.operations o WHERE state=ANY($1)
 AND (state='ready' OR (state='submitted' AND last_send IS NULL) OR updated<now()-interval '30 seconds')
 AND (state NOT IN ('ready','resources') OR NOT EXISTS(SELECT FROM loom.operations i WHERE i.source=o.source AND i.state IN ('signing','submitted')))
 ORDER BY updated LIMIT 8`, states)
	if err != nil {
		return err
	}
	ops, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Operation])
	if err != nil {
		return err
	}
	var problem error
	for _, o := range ops {
		ctx := context.WithValue(ctx, operationKey, o.ID)
		tag, e := s.DB.Exec(ctx, `UPDATE loom.operations SET updated=clock_timestamp()
 WHERE id=$1 AND state=$2 AND updated=$3 AND EXISTS(SELECT FROM addrloom.pools WHERE name=$4 AND NOT paused)`, o.ID, o.State, o.Updated, s.Network.Pool)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			continue
		}
		switch o.State {
		case "submitted":
			e = s.broadcast(ctx, o.ID)
		case "review":
			e = s.screen(ctx, o)
		default:
			e = s.prepare(ctx, o)
		}
		var failure *string
		if e != nil {
			c := code(e)
			failure = &c
		}
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		_, storeErr := s.DB.Exec(save, `INSERT INTO loom.work_results VALUES($1,$2,clock_timestamp()) ON CONFLICT(operation) DO UPDATE SET error_code=excluded.error_code,attempted=excluded.attempted`, o.ID, failure)
		cancel()
		if storeErr != nil {
			return storeErr
		}
		if e != nil {
			LogFailure(ctx, "work", o.ID, e)
			problem = e
		}
	}
	return problem
}

// Reissue only after scanning past expiry and receiving an independent reconciliation reference.
func (s *Service) renew(ctx context.Context, id, expected, evidence string) error {
	if !hashOK(expected) || !tron.ID.MatchString(evidence) {
		return invalid
	}
	return s.write(ctx, func(tx pgx.Tx) error {
		var done bool
		if e := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM loom.expired WHERE txid=$1 AND operation=$2 AND evidence=$3)", expected, id, evidence).Scan(&done); e != nil || done {
			return e
		}
		tag, e := tx.Exec(ctx, `INSERT INTO loom.expired(txid,operation,height,evidence)
  SELECT txid,id,c.height,$3 FROM loom.operations,loom.chain c JOIN loom.blocks b USING(height)
  WHERE id=$1 AND txid=$2 AND state IN ('signing','submitted')
  AND least(b.stamp,clock_timestamp()) > to_timestamp((plan->>'Timestamp')::bigint/1000.0)+interval '12 minutes'`, id, expected, evidence)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return conflict
		}
		_, e = tx.Exec(ctx, "UPDATE loom.operations SET state='ready',txid=NULL,plan=NULL,signature=NULL,last_send=NULL,updated=clock_timestamp() WHERE id=$1", id)
		return e
	})
}

// retrySweep requires a finalized failure. An ambiguous send can only be rebroadcast or renewed.
func (s *Service) retrySweep(ctx context.Context, id, expected, evidence string) error {
	if !hashOK(expected) || !tron.ID.MatchString(evidence) {
		return invalid
	}
	return s.write(ctx, func(tx pgx.Tx) error {
		var replay bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM loom.retries JOIN loom.attempts USING(txid)
 WHERE txid=$1 AND operation=$2 AND evidence=$3)`, expected, id, evidence).Scan(&replay); e != nil || replay {
			return e
		}
		tag, e := tx.Exec(ctx, `UPDATE loom.operations SET state='ready',plan=NULL,signature=NULL,txid=NULL,last_send=NULL,updated=clock_timestamp()
 WHERE id=$1 AND kind='sweep' AND state='failed' AND txid=$2
 AND EXISTS(SELECT FROM loom.attempts WHERE txid=$2 AND operation=$1 AND outcome='failed')`, id, expected)
		if e != nil {
			return e
		}
		if tag.RowsAffected() != 1 {
			return conflict
		}
		_, e = tx.Exec(ctx, "INSERT INTO loom.retries(txid,evidence) VALUES($1,$2)", expected, evidence)
		return e
	})
}

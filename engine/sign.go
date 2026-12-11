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
		_, e = tx.Exec(ctx, "UPDATE loom.operations SET state='signing',plan=$2,txid=$3,updated=clock_timestamp() WHERE id=$1", o.ID, p, hex.EncodeToString(d[:]))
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
	return s.write(ctx, func(tx pgx.Tx) error {
		var p Plan
		var signature, txid string
		if err := tx.QueryRow(ctx, "SELECT plan,signature,txid FROM loom.operations WHERE state='submitted' AND id=$1", id).Scan(&p, &signature, &txid); err != nil {
			return err
		}
		if time.Now().UnixMilli() >= p.Timestamp+600000 {
			return conflict
		}
		wire, e := p.signed(signature)
		if e != nil {
			return e
		}
		hash, _ := p.Digest()
		if hex.EncodeToString(hash[:]) != txid {
			return unsafe
		}
		if !s.available(ctx, Operation{Source: p.Source, Amount: p.Amount}, false) {
			return unsafe
		}
		var reply struct {
			Result bool
			TxID   string
		}
		if e = s.post(ctx, s.Network.Nodes[0], "/wallet/broadcasthex", map[string]string{"transaction": wire}, &reply); e != nil || !reply.Result || reply.TxID != txid {
			return unsafe
		}
		return nil
	})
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
	rows, err := s.DB.Query(ctx, "SELECT "+columns+" FROM loom.operations WHERE state=ANY($1) AND (state='ready' OR updated<now()-interval '30 seconds') ORDER BY updated LIMIT 8", states)
	if err != nil {
		return err
	}
	ops, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Operation])
	if err != nil {
		return err
	}
	var problem error
	for _, o := range ops {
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
		if e != nil {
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
		_, e = tx.Exec(ctx, "UPDATE loom.operations SET state='ready',txid=NULL,plan=NULL,signature=NULL,updated=clock_timestamp() WHERE id=$1", id)
		return e
	})
}

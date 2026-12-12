package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/teotells/AddrLoom-wallet-engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

func code(e error) string {
	var pg *pgconn.PgError
	switch {
	case errors.As(e, &pg):
		return "sql_" + pg.Code
	case errors.Is(e, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(e, context.Canceled):
		return "cancelled"
	case errors.Is(e, addrloom.ErrPaused):
		return "paused"
	case errors.Is(e, conflict), errors.Is(e, unsafe), errors.Is(e, invalid):
		return e.Error()
	default:
		return fmt.Sprintf("%T", e)
	}
}

type logKey string

const operationKey logKey = "operation"
const heightKey logKey = "height"

func LogFailure(ctx context.Context, stage, id string, e error) {
	slog.ErrorContext(ctx, "wallet stage failed", "stage", stage, "operation_id", id, "block_height", ctx.Value(heightKey), "error_code", code(e))
}

func (s *Service) Record(ctx context.Context, stage string, report any, err error) {
	var failure *string
	if err != nil {
		c := code(err)
		failure = &c
		LogFailure(ctx, stage, "", err)
	}
	save, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, e := s.DB.Exec(save, `INSERT INTO loom.health(stage,success,failure,error_code,report)
 VALUES($1,CASE WHEN $2::text IS NULL THEN now() END,CASE WHEN $2 IS NOT NULL THEN now() END,$2,$3)
 ON CONFLICT(stage) DO UPDATE SET success=coalesce(excluded.success,loom.health.success),
 failure=excluded.failure,error_code=excluded.error_code,report=coalesce(excluded.report,loom.health.report)`, stage, failure, report)
	if e != nil {
		LogFailure(ctx, "heartbeat", "", e)
	}
}

type permission struct {
	Threshold int
	Keys      []struct {
		Address string
		Weight  int
	}
}
type accountInfo struct {
	Address string
	Owner   *permission  `json:"owner_permission"`
	Active  []permission `json:"active_permission"`
}

// Default, unactivated accounts return an empty object. Never interpret
// malformed responses or RPC errors as an unactivated account.
func (s *Service) permissions(ctx context.Context, node addrloom.Node, address string) (bool, error) {
	var raw map[string]json.RawMessage
	if s.post(ctx, node, "/walletsolidity/getaccount", map[string]any{"visible": true, "address": address}, &raw) != nil {
		return false, unsafe
	}
	if len(raw) == 0 {
		return false, nil
	}
	var a accountInfo
	data, e := json.Marshal(raw)
	if e != nil || json.Unmarshal(data, &a) != nil || a.Address != address {
		return false, unsafe
	}
	if _, present := raw["owner_permission"]; present && a.Owner == nil {
		return false, unsafe
	}
	if _, present := raw["active_permission"]; present && len(a.Active) == 0 {
		return false, unsafe
	}
	if a.Owner != nil {
		a.Active = append(a.Active, *a.Owner)
	}
	for _, p := range a.Active {
		if p.Threshold != 1 || len(p.Keys) != 1 || p.Keys[0].Weight != 1 || p.Keys[0].Address != address {
			e = s.write(ctx, func(tx pgx.Tx) error {
				_, e := tx.Exec(ctx, `INSERT INTO loom.quarantine(address,reason) VALUES($1,'permissions') ON CONFLICT DO NOTHING`, address)
				return e
			})
			if e != nil {
				return false, e
			}
			return false, conflict
		}
	}
	return true, nil
}

func (s *Service) custody(ctx context.Context, address string) error {
	if s.Mode == "demo" {
		return nil
	}
	var activated bool
	var previous header
	for i, node := range s.Network.Nodes {
		var genesis, head header
		if s.post(ctx, node, "/wallet/getblockbynum", map[string]int{"num": 0}, &genesis) != nil || genesis.ID != s.Network.Genesis {
			return unsafe
		}
		if s.post(ctx, node, "/walletsolidity/getnowblock", struct{}{}, &head) != nil || !hashOK(head.ID) || head.Header.Data.Number < 1 {
			return unsafe
		}
		age := time.Since(time.UnixMilli(head.Header.Data.Timestamp))
		if age > 2*time.Minute || age < -15*time.Second {
			return unsafe
		}
		if i > 0 {
			a, b := previous, head
			if a.Header.Data.Number > b.Header.Data.Number {
				a, b = b, a
			}
			if a.Header.Data.Number == b.Header.Data.Number {
				if a.ID != b.ID {
					return unsafe
				}
			} else if a.Header.Data.Number+1 != b.Header.Data.Number || a.ID != b.Header.Data.ParentHash {
				return unsafe
			}
		}
		previous = head
		active, e := s.permissions(ctx, node, address)
		if e != nil {
			return e
		}
		if i > 0 && active != activated {
			return unsafe
		}
		activated = active
	}
	return controlled(ctx, s.DB, address)
}

type querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func controlled(ctx context.Context, q querier, address string) error {
	var blocked bool
	if err := q.QueryRow(ctx, "SELECT EXISTS(SELECT FROM loom.quarantine WHERE address=$1)", address).Scan(&blocked); err != nil {
		return err
	}
	if blocked {
		return conflict
	}
	return nil
}

func (s *Service) canPay(ctx context.Context, tx pgx.Tx, source string) error {
	if s.Mode == "demo" {
		return nil
	}
	if e := controlled(ctx, tx, source); e != nil {
		return e
	}
	var healthy bool
	if e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM loom.health WHERE stage='reconcile' AND report->>'Deficit'='false'
 AND success>clock_timestamp()-interval '6 minutes')
 AND NOT EXISTS(SELECT FROM loom.quarantine WHERE address IN ($1,$2))`, s.Hot, s.Cold).Scan(&healthy); e != nil {
		return e
	}
	if !healthy {
		return conflict
	}
	return nil
}

func (s *Service) tokenBalance(ctx context.Context, node addrloom.Node, address string) (*big.Int, error) {
	raw, ok := tron.Payload(address)
	if !ok {
		return nil, invalid
	}
	var balance struct {
		Result struct{ Result bool }
		Values []string `json:"constant_result"`
	}
	in := map[string]any{"visible": true, "owner_address": s.Network.Caller, "contract_address": s.Network.Token, "function_selector": "balanceOf(address)", "parameter": fmt.Sprintf("%064x", raw)}
	if s.post(ctx, node, "/walletsolidity/triggerconstantcontract", in, &balance) != nil || !balance.Result.Result || len(balance.Values) != 1 || !hashOK(balance.Values[0]) {
		return nil, unsafe
	}
	v, _ := new(big.Int).SetString(balance.Values[0], 16)
	return v, nil
}

type Report struct {
	Assets, Hot, Cold, Available, Reserved, Fees, Uncredited, InFlight, Surplus string
	Deficit                                                                     bool
	Height                                                                      int64
}

// Reconcile samples both providers and compares controlled balances with
// a single ledger snapshot. The report is conservative while receipts lag.
func (s *Service) Reconcile(ctx context.Context) (any, error) {
	var r Report
	var addresses []string
	e := s.DB.QueryRow(ctx, `SELECT height,
 ARRAY(SELECT address FROM addrloom.slots WHERE pool=$1 AND (owner_id IS NOT NULL OR address IN (SELECT destination FROM loom.oversize UNION SELECT destination FROM loom.operations WHERE kind='deposit'))),
 coalesce(sum(units) FILTER(WHERE account LIKE 'available/%'),0)::text,
 coalesce(sum(units) FILTER(WHERE account LIKE 'reserved/%'),0)::text,
 coalesce(sum(units) FILTER(WHERE account='fees'),0)::text,
 ((SELECT coalesce(sum(amount),0) FROM loom.operations WHERE kind='deposit' AND state IN ('review','held','rejected') AND reference NOT IN (SELECT reference FROM loom.returns))+
 (SELECT coalesce(sum(amount),0) FROM loom.oversize WHERE txid||'.'||log_index NOT IN (SELECT reference FROM loom.returns)))::text,
 (SELECT coalesce(sum(amount),0)::text FROM loom.operations WHERE state IN ('signing','submitted'))
 FROM loom.chain LEFT JOIN loom.balances ON true GROUP BY height`, s.Network.Pool).Scan(&r.Height, &addresses, &r.Available, &r.Reserved, &r.Fees, &r.Uncredited, &r.InFlight)
	if e != nil {
		return nil, e
	}
	total := new(big.Int)
	for _, address := range append([]string{s.Hot, s.Cold}, addresses...) {
		e = s.custody(ctx, address)
		if errors.Is(e, conflict) {
			continue
		}
		if e != nil {
			return nil, e
		}
		a, e := s.tokenBalance(ctx, s.Network.Nodes[0], address)
		if e != nil {
			return nil, e
		}
		b, e := s.tokenBalance(ctx, s.Network.Nodes[1], address)
		if e != nil || a.Cmp(b) != 0 {
			return nil, unsafe
		}
		total.Add(total, a)
		if address == s.Hot {
			r.Hot = a.String()
		}
		if address == s.Cold {
			r.Cold = a.String()
		}
	}
	r.Assets = total.String()
	for _, amount := range []string{r.Available, r.Reserved, r.Uncredited} {
		n, ok := new(big.Int).SetString(amount, 10)
		if !ok || n.Sign() < 0 {
			return nil, unsafe
		}
		total.Sub(total, n)
	}
	r.Surplus = total.String()
	r.Deficit = total.Sign() < 0 || r.Hot == "" || r.Cold == ""
	if r.Deficit {
		slog.Error("asset reconciliation failed", "block_height", r.Height, "error_code", "deficit_or_custody")
	}
	return r, nil
}

func (s *Service) checkWallet(ctx context.Context, owner, address string) error {
	if err := s.custody(ctx, address); err != nil {
		return err
	}
	current, err := addrloom.Current(ctx, s.DB, s.Network.Pool, owner)
	if err != nil {
		return err
	}
	if current.Address != address {
		return conflict
	}
	return nil
}

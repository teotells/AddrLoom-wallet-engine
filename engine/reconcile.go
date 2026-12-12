package engine

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"time"

	"github.com/teotells/AddrLoom-wallet-engine"
	"golang.org/x/sync/errgroup"
)

type Report struct {
	Assets, Hot, Cold, Available, Reserved, Fees, Uncredited, InFlight, Surplus string
	Deficit                                                                     bool
	Height, Revision, Risk, Ticket, DurationMS                                  int64
	Hash                                                                        string
	Addresses                                                                   int
	FormerTreasury                                                              map[string]string
}

// Check both after the network pass and at publication under the writer lock.
func (r Report) check(ctx context.Context, q querier) error {
	var same bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT FROM loom.blocks WHERE height=$1 AND hash=$2)
 AND (revision,risk,ticket)=($3,$4,$5) FROM loom.fence`, r.Height, r.Hash, r.Revision, r.Risk, r.Ticket).Scan(&same); err != nil {
		return err
	}
	if !same {
		return unsafe
	}
	return nil
}

// Start by revoking the old permit. A crash, timeout or failed publication
// leaves it revoked. Read the cursor, inventory and liabilities in ONE MVCC
// statement. No connection or pool lock is held during the network pass.
func (s *Service) Reconcile(ctx context.Context) (any, error) {
	start := time.Now()
	var r Report
	var addresses, blocked, former []string
	e := s.DB.QueryRow(ctx, `UPDATE loom.fence SET ticket=ticket+1,started=clock_timestamp() RETURNING ticket`).Scan(&r.Ticket)
	if e != nil {
		return nil, e
	}
	e = s.DB.QueryRow(ctx, `SELECT height,hash,revision,risk,
 ARRAY(SELECT address FROM addrloom.slots WHERE pool=$1 AND (owner_id IS NOT NULL OR address IN (SELECT destination FROM loom.oversize UNION SELECT destination FROM loom.operations WHERE kind='deposit'))),
 ARRAY(SELECT address FROM loom.quarantine),
 ARRAY(SELECT split_part(old_identity,'/',4) FROM loom.treasury_changes UNION SELECT split_part(old_identity,'/',5) FROM loom.treasury_changes),
 coalesce(sum(units) FILTER(WHERE account LIKE 'available/%'),0)::text,
 coalesce(sum(units) FILTER(WHERE account LIKE 'reserved/%'),0)::text,
 coalesce(sum(units) FILTER(WHERE account='fees'),0)::text,
 ((SELECT coalesce(sum(amount),0) FROM loom.operations WHERE kind='deposit' AND origin='external' AND state IN ('review','held','rejected') AND reference NOT IN (SELECT reference FROM loom.returns))+
 (SELECT coalesce(sum(amount),0) FROM loom.oversize WHERE origin='external' AND txid||'.'||log_index NOT IN (SELECT reference FROM loom.returns)))::text,
 (SELECT coalesce(sum(amount),0)::text FROM loom.operations WHERE state IN ('signing','submitted'))
 FROM loom.chain CROSS JOIN loom.fence LEFT JOIN loom.balances ON true
 WHERE ticket=$2 GROUP BY height,hash,revision,risk`, s.Network.Pool, r.Ticket).Scan(&r.Height, &r.Hash, &r.Revision, &r.Risk, &addresses, &blocked, &former, &r.Available, &r.Reserved, &r.Fees, &r.Uncredited, &r.InFlight)
	if e != nil {
		return nil, e
	}
	addresses = append([]string{s.Hot, s.Cold}, addresses...)
	retired := map[string]bool{}
	for _, a := range former {
		if !slices.Contains(addresses, a) {
			retired[a] = true
			addresses = append(addresses, a)
		}
	}
	r.Addresses = len(addresses)
	balances, err := s.readAssets(ctx, r, addresses)
	if err != nil {
		return nil, err
	}
	if err = r.check(ctx, s.DB); err != nil {
		return nil, err
	}
	total := new(big.Int)
	r.FormerTreasury = map[string]string{}
	for i, address := range addresses {
		v := balances[i]
		if retired[address] {
			r.FormerTreasury[address] = v.String()
			continue
		}
		if slices.Contains(blocked, address) {
			continue
		}
		total.Add(total, v)
		if address == s.Hot {
			r.Hot = v.String()
		}
		if address == s.Cold {
			r.Cold = v.String()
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
	r.DurationMS = time.Since(start).Milliseconds()
	return r, nil
}

// Native solidity calls have no block parameter. Only use them on a
// single monotonic backend per provider. Bracket ALL reads, not each address.
func (s *Service) checkpoint(ctx context.Context, r Report, first bool) error {
	for _, node := range s.Network.Nodes {
		var g, h header
		if first && (s.post(ctx, node, "/wallet/getblockbynum", map[string]int{"num": 0}, &g) != nil || g.ID != s.Network.Genesis) {
			return unsafe
		}
		path := "/walletsolidity/getnowblock"
		if s.SnapshotPath != "" {
			path = "/walletsolidity/getblockbynum"
		}
		if s.post(ctx, node, path, map[string]int64{"num": r.Height}, &h) != nil || h.ID != r.Hash || h.Header.Data.Number != r.Height {
			return unsafe
		}
		age := time.Since(time.UnixMilli(h.Header.Data.Timestamp))
		if age > 2*time.Minute || age < -15*time.Second {
			return unsafe
		}
	}
	return nil
}

func (s *Service) readAssets(ctx context.Context, r Report, addresses []string) ([]*big.Int, error) {
	if s.SnapshotPath == "" && !s.MonotonicFinalized {
		return nil, unsafe
	}
	if e := s.checkpoint(ctx, r, true); e != nil {
		return nil, e
	}
	amounts := make([]*big.Int, len(addresses))
	group, run := errgroup.WithContext(ctx)
	group.SetLimit(8)
	batch := 1
	if s.SnapshotPath != "" {
		batch = 64
	}
	for offset := 0; offset < len(addresses); offset += batch {
		if run.Err() != nil {
			break
		}
		end := min(len(addresses), offset+batch)
		group.Go(func() error {
			var first []sample
			for i, node := range s.Network.Nodes {
				values, e := s.sample(run, node, r, addresses[offset:end])
				if e != nil {
					return e
				}
				if i == 0 {
					first = values
					continue
				}
				for j, v := range values {
					if first[j].active != v.active || first[j].amount.Cmp(v.amount) != 0 {
						return unsafe
					}
					amounts[offset+j] = v.amount
				}
			}
			return nil
		})
	}
	if e := group.Wait(); e != nil {
		return nil, e
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if s.SnapshotPath == "" {
		if e := s.checkpoint(ctx, r, false); e != nil {
			return nil, e
		}
	}
	return amounts, nil
}

type sample struct {
	amount *big.Int
	active bool
}

func (s *Service) sample(ctx context.Context, node addrloom.Node, r Report, addresses []string) ([]sample, error) {
	if s.SnapshotPath == "" {
		active, e := s.permissions(ctx, node, addresses[0])
		if e != nil && !errors.Is(e, conflict) {
			return nil, e
		}
		n, e := s.tokenBalance(ctx, node, addresses[0])
		if e != nil {
			return nil, e
		}
		return []sample{{n, active}}, nil
	}
	request := struct {
		Genesis, Token, Hash string
		Height               int64
		Addresses            []string
	}{s.Network.Genesis, s.Network.Token, r.Hash, r.Height, addresses}
	var reply struct {
		Genesis, Token, Hash string
		Height               int64
		Accounts             []struct {
			Address, Balance string
			Account          map[string]json.RawMessage
		}
	}
	if s.post(ctx, node, s.SnapshotPath, request, &reply) != nil || reply.Genesis != request.Genesis || reply.Token != request.Token || reply.Hash != r.Hash || reply.Height != r.Height || len(reply.Accounts) != len(addresses) {
		return nil, unsafe
	}
	values := make([]sample, len(addresses))
	for j, a := range reply.Accounts {
		if a.Address != addresses[j] || !hashOK(a.Balance) {
			return nil, unsafe
		}
		active, e := s.checkPermissions(ctx, a.Address, a.Account)
		if e != nil && !errors.Is(e, conflict) {
			return nil, e
		}
		n, _ := new(big.Int).SetString(a.Balance, 16)
		values[j] = sample{n, active}
	}
	return values, nil
}

package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/jackc/pgx/v5"
	"github.com/teotells/AddrLoom-wallet-engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

func random() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func demoAddress() string {
	b, _ := hex.DecodeString(random())
	return tron.Encode(b[:20])
}

func DemoConfig() Config {
	genesis := random()
	return Config{Mode: "demo", AppKey: random(), OpsKey: random(), Hot: demoAddress(), Cold: demoAddress(),
		Network: addrloom.Network{Pool: "demo", Genesis: genesis, Token: demoAddress(), Caller: demoAddress()},
		Anchor:  addrloom.Checkpoint{Height: 1, Hash: random(), Time: time.Now().UTC()}, Minimum: 10, DepositFee: 2, WithdrawalFee: 3, MaxWithdrawal: 1000000000}
}

func (s *Service) validate() error {
	c := s.Config
	if c.SnapshotPath != "" && (c.MonotonicFinalized || c.SnapshotPath != "/addrloom/v1/snapshot") {
		return invalid
	}
	if !hashOK(c.AppKey) || !hashOK(c.OpsKey) || c.AppKey == c.OpsKey || !tron.ID.MatchString(c.Network.Pool) || !hashOK(c.Network.Genesis) || !hashOK(c.Anchor.Hash) || c.Anchor.Height < 1 || c.Anchor.Time.IsZero() || c.Anchor.Time.After(time.Now().Add(15*time.Second)) {
		return invalid
	}
	if c.Minimum <= c.DepositFee || c.DepositFee < 0 || c.WithdrawalFee < 0 || c.MaxWithdrawal <= 0 {
		return invalid
	}
	if c.Hot == c.Cold || c.Hot == c.Network.Token || c.Cold == c.Network.Token {
		return invalid
	}
	for _, a := range []string{c.Hot, c.Cold, c.Network.Token, c.Network.Caller} {
		if _, ok := tron.Payload(a); !ok {
			return invalid
		}
	}
	if c.Mode == "demo" {
		if c.ResourceURL != "" || c.RiskURL != "" || c.Network.Pool != "demo" || c.Network.Nodes[0].URL != "" || c.Network.Nodes[1].URL != "" {
			return invalid
		}
		return nil
	}
	if c.Mode != "observe" && c.Mode != "live" {
		return invalid
	}
	if c.Mode == "live" && (c.Energy <= 0 || c.Bandwidth <= 0 || c.FeeLimit <= 0) {
		return invalid
	}
	if c.RiskURL != "" && (!secure(c.RiskURL) || len(c.RiskKey) < 16) {
		return invalid
	}
	if c.ResourceURL != "" && (!secure(c.ResourceURL) || len(c.ResourceKey) < 16) {
		return invalid
	}
	var first string
	for _, node := range c.Network.Nodes {
		if !secure(node.URL) {
			return invalid
		}
		u, _ := url.Parse(node.URL)
		h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
		if first == h {
			return invalid
		}
		first = h
	}
	return nil
}

func (s *Service) demoSetup(ctx context.Context) error {
	var exists bool
	if err := s.DB.QueryRow(ctx, "SELECT to_regclass('loom.chain') IS NOT NULL").Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, addrloom.Schema+Schema)
			return err
		}); err != nil {
			return err
		}
	}
	if err := s.DB.QueryRow(ctx, "SELECT EXISTS(SELECT FROM addrloom.pools)").Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	var list bytes.Buffer
	for range 64 {
		k, err := secp256k1.GeneratePrivateKey()
		if err != nil {
			return err
		}
		a := tron.Address(k.PubKey())
		h := tron.Challenge("demo", a)
		fmt.Fprintf(&list, "%s %x\n", a, ecdsa.SignCompact(k, h[:], true))
		k.Zero()
	}
	hash := sha256.Sum256(list.Bytes())
	if err := addrloom.Register(ctx, s.DB, "demo", list.Bytes(), hex.EncodeToString(hash[:])); err != nil {
		return err
	}
	return addrloom.Pause(ctx, s.DB, "demo", false)
}

func (s *Service) Start(ctx context.Context) error {
	if err := s.validate(); err != nil {
		return err
	}
	if s.Mode == "demo" {
		if err := s.demoSetup(ctx); err != nil {
			return err
		}
	}
	identity := strings.Join([]string{s.Mode, s.Network.Genesis, s.Network.Token, s.Hot, s.Cold, s.Anchor.Hash, fmt.Sprint(s.Anchor.Height)}, "/")
	return pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		// Fail startup on an unmigrated schema before serving any request.
		if _, e := tx.Exec(ctx, "SELECT last_send,origin FROM loom.operations,loom.coverage LIMIT 0"); e != nil {
			return e
		}
		var matches bool
		if _, err := tx.Exec(ctx, `INSERT INTO loom.chain(pool,identity,height,hash) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, s.Network.Pool, identity, s.Anchor.Height, s.Anchor.Hash); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT pool=$1 AND identity=$2 AND NOT EXISTS(SELECT FROM addrloom.slots WHERE address IN ($3,$4,$5)) FROM loom.chain`, s.Network.Pool, identity, s.Hot, s.Cold, s.Network.Token).Scan(&matches); err != nil {
			return err
		}
		if !matches {
			return conflict
		}
		// A process restart can change provider topology. Require a new
		// snapshot before the worker can act on previously submitted plans.
		if s.Mode != "demo" {
			if _, err := tx.Exec(ctx, "UPDATE loom.fence SET ticket=ticket+1"); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "INSERT INTO loom.blocks VALUES($1,$2,$3) ON CONFLICT(height) DO NOTHING", s.Anchor.Height, s.Anchor.Hash, s.Anchor.Time)
		return err
	})
}

func (s *Service) inspect(ctx context.Context, pool, address string) (addrloom.Checkpoint, error) {
	if address == s.Hot || address == s.Cold || address == s.Network.Token {
		return addrloom.Checkpoint{}, invalid
	}
	if s.Mode != "demo" {
		return s.Network.Inspect(ctx, pool, address)
	}
	p := s.Anchor
	p.Time = time.Now()
	return p, nil
}

func (s *Service) simulate(ctx context.Context, owner, key string, n int64) (o Operation, err error) {
	if s.Mode != "demo" || !tron.ID.MatchString(key) || !tron.ID.MatchString(owner) || n <= 0 {
		return o, invalid
	}
	id := topic("demo/" + key)
	err = s.write(ctx, func(tx pgx.Tx) error {
		old, e := read(tx.QueryRow(ctx, "SELECT "+columns+" FROM loom.operations WHERE kind='deposit' AND reference=$1", id+".0"))
		if e == nil {
			if old.Owner != owner || old.Amount != n {
				return conflict
			}
			o = old
			return nil
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return e
		}
		var dest string
		if e = tx.QueryRow(ctx, "SELECT address FROM addrloom.slots WHERE pool=$1 AND owner_id=$2 AND state='current'", s.Network.Pool, owner).Scan(&dest); e != nil {
			return e
		}
		tip := addrloom.Checkpoint{Height: 2, Hash: topic(id), Time: time.Now().Add(time.Second)}
		o, e = s.receive(ctx, tx, tip, Transfer{id, 0, demoAddress(), dest, n})
		return e
	})
	return
}

package engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/teotells/AddrLoom-wallet-engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
	"golang.org/x/crypto/sha3"
)

func secure(endpoint string) bool {
	u, e := url.Parse(endpoint)
	return e == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

func (s *Service) post(ctx context.Context, node addrloom.Node, path string, in, out any) (err error) {
	reason := "invalid_request"
	defer func() {
		if err != nil {
			provider := "adapter"
			for i, n := range s.Network.Nodes {
				if n.URL == node.URL {
					provider = []string{"primary", "secondary"}[i]
				}
			}
			if s.DB != nil && ctx.Err() != context.Canceled {
				save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
				defer cancel()
				// Coalesce bursts of provider failures. Keep RPC details out of customer responses.
				_, _ = s.DB.Exec(save, `INSERT INTO loom.health(stage,failure,error_code) VALUES('rpc',now(),$1)
 ON CONFLICT(stage) DO UPDATE SET failure=excluded.failure,error_code=excluded.error_code
 WHERE loom.health.failure<now()-interval '1 second'`, reason)
			}
			slog.ErrorContext(ctx, "RPC failed", "provider", provider, "stage", path, "operation_id", ctx.Value(operationKey), "block_height", ctx.Value(heightKey), "error_code", reason)
		}
	}()
	if !secure(node.URL) {
		return unsafe
	}
	data, e := json.Marshal(in)
	if e != nil {
		return unsafe
	}
	r, e := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(node.URL, "/")+path, bytes.NewReader(data))
	if e != nil {
		return unsafe
	}
	if node.Headers != nil {
		r.Header = node.Headers.Clone()
	}
	r.Header.Set("Content-Type", "application/json")
	c := http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if s.Network.Client != nil {
		c.Transport = s.Network.Client.Transport
	}
	reason = "transport"
	resp, e := c.Do(r)
	if e != nil {
		return unsafe
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		reason = "http_" + strconv.Itoa(resp.StatusCode)
		return unsafe
	}
	reason = "invalid_body"
	const limit = 32 << 20
	b, e := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if e != nil || len(b) > limit || len(b) == 0 || bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return unsafe
	}
	reason = "rpc_error"
	var failure struct{ Error, Code json.RawMessage }
	if json.Unmarshal(b, &failure) == nil && (failure.Error != nil || failure.Code != nil) {
		return unsafe
	}
	reason = "invalid_json"
	if json.Unmarshal(b, out) != nil {
		return unsafe
	}
	return nil
}

func hashOK(h string) bool {
	if len(h) != 64 || strings.ToLower(h) != h {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

type header struct {
	ID     string `json:"blockID"`
	Header struct {
		Data struct {
			Number, Timestamp int64
			ParentHash        string
		} `json:"raw_data"`
	} `json:"block_header"`
	Transactions []struct{ TxID string }
}
type eventLog struct {
	Address, Data string
	Topics        []string
}
type receipt struct {
	ID, Result  string
	BlockNumber int64
	Receipt     struct{ Result string }
	Log         []eventLog
}
type batch struct {
	Tip          addrloom.Checkpoint
	Parent       string
	Transactions []receipt
}

func (s *Service) block(ctx context.Context, node addrloom.Node, height int64) (batch, error) {
	var zero, head, h header
	var b batch
	if s.post(ctx, node, "/wallet/getblockbynum", map[string]int{"num": 0}, &zero) != nil || zero.ID != s.Network.Genesis {
		return b, unsafe
	}
	if s.post(ctx, node, "/walletsolidity/getnowblock", struct{}{}, &head) != nil || !hashOK(head.ID) {
		return b, unsafe
	}
	if head.Header.Data.Number < height {
		return b, nil
	}
	q := map[string]int64{"num": height}
	if s.post(ctx, node, "/walletsolidity/getblockbynum", q, &h) != nil {
		return b, unsafe
	}
	d := h.Header.Data
	if d.Number != height || !hashOK(h.ID) || !hashOK(d.ParentHash) || d.Timestamp <= 0 || d.Timestamp > time.Now().Add(15*time.Second).UnixMilli() {
		return b, unsafe
	}
	b.Tip = addrloom.Checkpoint{Height: height, Hash: h.ID, Time: time.UnixMilli(d.Timestamp)}
	b.Parent = d.ParentHash
	if len(h.Transactions) == 0 {
		return b, nil
	}
	if s.post(ctx, node, "/wallet/gettransactioninfobyblocknum", q, &b.Transactions) != nil || len(b.Transactions) != len(h.Transactions) {
		return b, unsafe
	}
	seen := map[string]bool{}
	for i, r := range b.Transactions {
		if !hashOK(r.ID) || r.ID != h.Transactions[i].TxID || seen[r.ID] || r.BlockNumber != height {
			return b, unsafe
		}
		seen[r.ID] = true
	}
	return b, nil
}

func topic(data string) string {
	h := sha3.NewLegacyKeccak256()
	h.Write([]byte(data))
	return hex.EncodeToString(h.Sum(nil))
}

var transferTopic = topic("Transfer(address,address,uint256)")

func account(word string) string {
	if len(word) != 64 || !strings.HasPrefix(word, strings.Repeat("0", 24)) {
		return ""
	}
	b, _ := hex.DecodeString(word[24:])
	return tron.Encode(b)
}

type chainTransfer struct {
	TxID     string
	Index    int
	From, To string
	Amount   *big.Int
}

func transfers(r receipt, token string) ([]chainTransfer, error) {
	var items []chainTransfer
	if r.Result == "FAILED" && (len(r.Log) > 0 || r.Receipt.Result == "SUCCESS") {
		return nil, unsafe
	}
	if r.Result == "FAILED" || len(r.Log) == 0 {
		return nil, nil
	}
	for i, l := range r.Log {
		if !strings.EqualFold(l.Address, token) || len(l.Topics) == 0 || !strings.EqualFold(l.Topics[0], transferTopic) {
			continue
		}
		if r.Receipt.Result != "SUCCESS" || (r.Result != "" && r.Result != "SUCCESS" && r.Result != "SUCESS") || len(l.Topics) != 3 || len(l.Data) != 64 {
			return nil, unsafe
		}
		raw, e := hex.DecodeString(l.Data)
		n := new(big.Int).SetBytes(raw)
		a, b := account(l.Topics[1]), account(l.Topics[2])
		if e != nil || a == "" || b == "" {
			return nil, unsafe
		}
		if n.Sign() > 0 {
			items = append(items, chainTransfer{r.ID, i, a, b, n})
		}
	}
	return items, nil
}

func (s *Service) apply(ctx context.Context, tx pgx.Tx, b batch) error {
	var height int64
	var parent string
	if err := tx.QueryRow(ctx, "SELECT height,hash FROM loom.chain FOR UPDATE").Scan(&height, &parent); err != nil {
		return err
	}
	if b.Tip.Height != height+1 || b.Parent != parent {
		return unsafe
	}
	if _, err := tx.Exec(ctx, "INSERT INTO loom.blocks VALUES($1,$2,$3)", b.Tip.Height, b.Tip.Hash, b.Tip.Time); err != nil {
		return err
	}
	raw, _ := tron.Payload(s.Network.Token)
	token := hex.EncodeToString(raw)
	var ids, targets []string
	var all []chainTransfer
	byID := map[string][]chainTransfer{}
	failed := map[string]bool{}
	for _, r := range b.Transactions {
		ts, err := transfers(r, token)
		if err != nil {
			return err
		}
		ids = append(ids, r.ID)
		byID[r.ID] = ts
		failed[r.ID] = r.Result == "FAILED"
		for _, t := range ts {
			all = append(all, t)
			targets = append(targets, t.To, t.From)
		}
	}
	if len(ids) > 0 {
		var expired bool
		if e := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM loom.expired WHERE txid=ANY($1))", ids).Scan(&expired); e != nil {
			return e
		}
		if expired {
			return unsafe
		}
		rows, e := tx.Query(ctx, "SELECT "+columns+" FROM loom.operations WHERE state IN ('submitted','signing') AND txid=ANY($1)", ids)
		if e != nil {
			return e
		}
		ops, e := pgx.CollectRows(rows, pgx.RowToStructByPos[Operation])
		if e != nil {
			return e
		}
		for _, o := range ops {
			ts := byID[o.TxID]
			ok := len(ts) == 1 && ts[0].From == o.Source && ts[0].To == o.Destination && ts[0].Amount.Cmp(big.NewInt(o.Amount)) == 0
			if !ok && !failed[o.TxID] {
				LogFailure(ctx, "receipt_mismatch", o.ID, unsafe)
				return unsafe
			}
			if e = finish(ctx, tx, o, ok); e != nil {
				return e
			}
		}
	}
	if len(targets) > 0 {
		rows, e := tx.Query(ctx, "SELECT address FROM addrloom.slots WHERE pool=$1 AND address=ANY($2)", s.Network.Pool, targets)
		if e != nil {
			return e
		}
		addresses, e := pgx.CollectRows(rows, pgx.RowTo[string])
		if e != nil {
			return e
		}
		known := map[string]bool{}
		for _, address := range addresses {
			known[address] = true
		}
		for _, t := range all {
			if known[t.From] || t.From == s.Hot || t.From == s.Cold {
				_, e = tx.Exec(ctx, `INSERT INTO loom.outflows
 SELECT $1::text,$2::integer,$3::bigint,$4::text,$5::text,$6::text::numeric
 WHERE NOT EXISTS(SELECT FROM loom.operations WHERE kind<>'deposit' AND txid=$1)`, t.TxID, t.Index, b.Tip.Height, t.From, t.To, t.Amount.String())
				if e != nil {
					return e
				}
			}
			if known[t.To] {
				if !t.Amount.IsInt64() {
					if _, e = tx.Exec(ctx, "INSERT INTO loom.oversize(txid,log_index,height,source,destination,amount) VALUES($1,$2,$3,$4,$5,$6::text::numeric)", t.TxID, t.Index, b.Tip.Height, t.From, t.To, t.Amount.String()); e != nil {
						return e
					}
					continue
				}
				deposit, err := s.receive(ctx, tx, b.Tip, Transfer{t.TxID, t.Index, t.From, t.To, t.Amount.Int64()})
				if err != nil {
					return err
				}
				if _, e = tx.Exec(ctx, "INSERT INTO loom.deposit_blocks VALUES($1,$2)", deposit.ID, b.Tip.Height); e != nil {
					return e
				}
			}
		}
	}
	_, err := tx.Exec(ctx, "UPDATE loom.chain SET height=$1,hash=$2", b.Tip.Height, b.Tip.Hash)
	return err
}

// Scan advances one finalized block. A missing receipt or node disagreement leaves the cursor untouched.
func (s *Service) Scan(ctx context.Context) (bool, error) {
	var height int64
	if err := s.DB.QueryRow(ctx, "SELECT height FROM loom.chain").Scan(&height); err != nil {
		return false, err
	}
	ctx = context.WithValue(ctx, heightKey, height+1)
	a, e := s.block(ctx, s.Network.Nodes[0], height+1)
	if e != nil || a.Tip.Height == 0 {
		return false, e
	}
	b, e := s.block(ctx, s.Network.Nodes[1], height+1)
	if e != nil || !reflect.DeepEqual(a, b) {
		LogFailure(ctx, "provider_disagreement", "", unsafe)
		return false, unsafe
	}
	e = s.write(ctx, func(tx pgx.Tx) error { return s.apply(ctx, tx, a) })
	if e != nil {
		LogFailure(ctx, "apply", "", e)
	}
	return e == nil, e
}

func (s *Service) available(ctx context.Context, o Operation, request bool) bool {
	address, n := o.Source, o.Amount
	low := false

	for _, node := range s.Network.Nodes {
		var res struct{ EnergyLimit, EnergyUsed, NetLimit, NetUsed, FreeNetLimit, FreeNetUsed int64 }
		q := map[string]any{"address": address, "visible": true}
		if s.post(ctx, node, "/wallet/getaccountresource", q, &res) != nil {
			return false
		}
		if res.EnergyLimit-res.EnergyUsed < s.Energy || max(res.NetLimit-res.NetUsed, res.FreeNetLimit-res.FreeNetUsed) < s.Bandwidth {
			low = true
		}
		active, err := s.permissions(ctx, node, address)
		if err != nil || !active {
			return false
		}
		v, err := s.tokenBalance(ctx, node, address)
		if err != nil {
			return false
		}
		if v.Cmp(big.NewInt(n)) < 0 {
			return false
		}
	}
	if low && request && s.ResourceURL != "" {
		broker := addrloom.Node{URL: s.ResourceURL, Headers: http.Header{"Authorization": {"Bearer " + s.ResourceKey}, "Idempotency-Key": {o.ID}}}
		var ack struct{ ID string }
		// The broker must enforce a spending limit and deduplicate by operation ID.
		in := map[string]any{"ID": o.ID, "Source": address, "Energy": s.Energy, "Bandwidth": s.Bandwidth}
		if s.post(ctx, broker, "", in, &ack) != nil || ack.ID != o.ID {
			return false
		}
	}
	return !low
}

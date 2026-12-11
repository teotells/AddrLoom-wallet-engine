package engine

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teotells/AddrLoom-wallet-engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func expect(t *testing.T, ok bool) {
	t.Helper()
	if !ok {
		t.Fatal("unexpected state")
	}
}

type rpc struct {
	t                          *testing.T
	height                     int64
	stamp                      int64
	parent, hash, genesis, hot string
	r                          receipt
	split, low, badRisk        bool
	sent                       []string
	leases                     int
}

func (m *rpc) RoundTrip(req *http.Request) (*http.Response, error) {
	var response any
	switch req.URL.Path {
	case "/wallet/getblockbynum":
		response = map[string]any{"blockID": m.genesis}
	case "/walletsolidity/getnowblock", "/walletsolidity/getblockbynum":
		id := m.hash
		if m.split && req.URL.Host == "b.invalid" {
			id = random()
		}
		response = map[string]any{"blockID": id, "block_header": map[string]any{"raw_data": map[string]any{"number": m.height, "timestamp": m.stamp, "parentHash": m.parent}}, "transactions": []any{map[string]string{"txID": m.r.ID}}}
	case "/wallet/gettransactioninfobyblocknum":
		response = []receipt{m.r}
	case "/wallet/getaccountresource":
		energy := 500
		if m.low {
			energy = 0
		}
		response = map[string]int{"EnergyLimit": energy, "FreeNetLimit": 300}
	case "/walletsolidity/getaccount":
		response = map[string]string{"address": m.hot}
	case "/walletsolidity/triggerconstantcontract":
		response = map[string]any{"result": map[string]bool{"result": true}, "constant_result": []string{fmt.Sprintf("%064x", 5000)}}
	case "/wallet/broadcasthex":
		var x struct{ Transaction string }
		must(m.t, json.NewDecoder(req.Body).Decode(&x))
		m.sent = append(m.sent, x.Transaction)
		return nil, context.DeadlineExceeded
	case "/risk":
		id := req.Header.Get("Idempotency-Key")
		if m.badRisk {
			id = "mismatch"
		}
		response = map[string]string{"ID": id, "Decision": "approve", "Evidence": "case-7"}
	case "/resources":
		m.leases++
		response = map[string]string{"ID": req.Header.Get("Idempotency-Key")}
	default:
		m.t.Fatalf("unexpected route %s", req.URL.Path)
	}
	b, e := json.Marshal(response)
	must(m.t, e)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(b))}, nil
}

func event(token, from, to string, n int64) eventLog {
	payload := func(a string) []byte { raw, _ := tron.Payload(a); return raw }
	return eventLog{hex.EncodeToString(payload(token)), fmt.Sprintf("%064x", n), []string{transferTopic, fmt.Sprintf("%064x", payload(from)), fmt.Sprintf("%064x", payload(to))}}
}

func TestReceiptFilter(t *testing.T) {
	token := demoAddress()
	l := event(token, demoAddress(), demoAddress(), 100)
	r := receipt{ID: random(), Log: []eventLog{l}}
	_, e := transfers(r, l.Address)
	expect(t, e != nil)
	r.Receipt.Result = "SUCCESS"
	hits, e := transfers(r, "other")
	must(t, e)
	expect(t, len(hits) == 0)
	hits, e = transfers(r, l.Address)
	must(t, e)
	expect(t, len(hits) == 1 && hits[0].Amount == 100)
	r.Result = "FAILED"
	_, e = transfers(r, l.Address)
	expect(t, e != nil)
}

func TestRoles(t *testing.T) {
	c := DemoConfig()
	s := Service{Config: c}
	for _, tc := range []struct {
		path, key string
		code      int
	}{
		{"/v1/demo/deposits", c.AppKey, 401}, {"/v1/withdrawals", c.OpsKey, 401},
		{"/v1/withdrawals", c.AppKey, 400}, {"/v1/treasury", "", 401},
	} {
		r := httptest.NewRequest("POST", tc.path, strings.NewReader(`{"Owner":"a","Amount":"1","admin":true}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tc.key)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		expect(t, w.Code == tc.code)
	}
	s.Mode = "live"
	expect(t, s.validate() != nil)
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/v1/demo/deposits", nil))
	expect(t, w.Code == 404)
}

func TestFinalityAndRetry(t *testing.T) {
	d := os.Getenv("ADDRLOOM_TEST_DIR")
	if d == "" || os.Getenv("PGDATABASE") != "walletcheck" {
		t.Skip("run scripts/verify.sh")
	}
	expect(t, strings.HasPrefix(d, "/tmp/addrloom.") && os.Getenv("PGHOST") == d && os.Getenv("PGUSER") == "loom_app")
	ctx := t.Context()
	db, e := pgxpool.New(ctx, "")
	must(t, e)
	defer db.Close()
	c := DemoConfig()
	k, e := secp256k1.GeneratePrivateKey()
	must(t, e)
	defer k.Zero()
	c.Hot = tron.Address(k.PubKey())
	c.Mode = "live"
	c.Energy, c.Bandwidth, c.FeeLimit = 100, 100, 100
	c.Network.Nodes = [2]addrloom.Node{{URL: "https://a.invalid"}, {URL: "https://b.invalid"}}
	c.RiskURL, c.RiskKey = "https://check.invalid/risk", random()
	c.ResourceURL, c.ResourceKey = "https://quota.invalid/resources", random()
	m := &rpc{t: t, height: 2, stamp: time.Now().Add(time.Second).UnixMilli(), parent: c.Anchor.Hash, hash: random(), genesis: c.Network.Genesis, hot: c.Hot, split: true}
	c.Network.Client = &http.Client{Transport: m}
	s := &Service{DB: db, Config: c}
	must(t, s.Start(ctx))
	different := *s
	different.Cold = demoAddress()
	expect(t, errors.Is(different.Start(ctx), conflict))
	a, e := addrloom.GetOrCreate(ctx, db, "demo", "owner", func(context.Context, string, string) (addrloom.Checkpoint, error) { return c.Anchor, nil })
	must(t, e)
	m.r = receipt{ID: random(), BlockNumber: 2, Log: []eventLog{event(c.Network.Token, demoAddress(), a.Address, 1000)}}
	m.r.Receipt.Result = "SUCCESS"
	_, e = s.Scan(ctx)
	expect(t, e != nil)
	m.split = false
	ok, e := s.Scan(ctx)
	must(t, e)
	expect(t, ok)
	ok, e = s.Scan(ctx)
	must(t, e)
	expect(t, !ok)
	dep, e := read(db.QueryRow(ctx, "SELECT "+columns+" FROM loom.operations WHERE kind='deposit'"))
	must(t, e)
	expect(t, dep.State == "review")
	m.badRisk = true
	expect(t, s.screen(ctx, dep) != nil)
	_, e = s.decide(ctx, dep.ID, "approve", "manual", false)
	expect(t, e != nil)
	m.badRisk = false
	must(t, s.screen(ctx, dep))
	must(t, s.screen(ctx, dep))
	balance := func(account string) string {
		var units string
		must(t, db.QueryRow(ctx, "SELECT coalesce((SELECT units::text FROM loom.balances WHERE account=$1),'0')", account).Scan(&units))
		return units
	}
	expect(t, balance("available/owner") == "998")
	var sweep int
	must(t, db.QueryRow(ctx, "SELECT count(*) FROM loom.operations WHERE kind='sweep' AND amount=1000").Scan(&sweep))
	expect(t, sweep == 1)
	// Different request keys compete for the same funds.
	var wg sync.WaitGroup
	const count = 16
	dest := demoAddress()
	ops := make([]Operation, count)
	errs := make([]error, count)
	for i := range count {
		wg.Go(func() { ops[i], errs[i] = s.send(ctx, "withdraw", "owner", fmt.Sprint(i), dest, 600) })
	}
	wg.Wait()
	winners := 0
	var w Operation
	for i, e := range errs {
		if e == nil {
			winners++
			w = ops[i]
		} else {
			expect(t, errors.Is(e, insufficient))
		}
	}
	expect(t, winners == 1 && balance("available/owner") == "395" && balance("reserved/owner") == "603")
	again, e := s.send(ctx, "withdraw", "owner", w.Reference, dest, 600)
	must(t, e)
	expect(t, again.ID == w.ID)
	_, e = s.send(ctx, "withdraw", "owner", w.Reference, dest, 601)
	expect(t, errors.Is(e, conflict))
	must(t, s.screen(ctx, w))
	m.low = true
	must(t, s.prepare(ctx, w))
	expect(t, m.leases == 1)
	m.low = false
	must(t, s.prepare(ctx, w))
	var p Plan
	var id string
	must(t, db.QueryRow(ctx, "SELECT plan,txid FROM loom.operations WHERE id=$1", w.ID).Scan(&p, &id))
	raw, e := json.Marshal(p)
	must(t, e)
	path := filepath.Join(t.TempDir(), "plan")
	must(t, os.WriteFile(path, raw, 0600))
	sign := func(expected string) ([]byte, error) {
		cmd := exec.Command(filepath.Join(d, "loomsign"), path, expected)
		cmd.Stdin = strings.NewReader(hex.EncodeToString(k.Serialize()))
		return cmd.Output()
	}
	_, e = sign(random())
	expect(t, e != nil)
	out, e := sign(id)
	must(t, e)
	var signed struct{ Signature string }
	must(t, json.Unmarshal(out, &signed))
	altered := p
	altered.Amount++
	_, e = altered.signed(signed.Signature)
	expect(t, e != nil)
	must(t, s.submit(ctx, w.ID, signed.Signature))
	expect(t, errors.Is(s.renew(ctx, w.ID, id, "early"), conflict))
	expect(t, s.broadcast(ctx, w.ID) != nil)
	// Restart with the same database after an ambiguous send.
	restarted := Service{DB: db, Config: c}
	must(t, restarted.Start(ctx))
	expect(t, restarted.broadcast(ctx, w.ID) != nil)
	expect(t, len(m.sent) == 2 && m.sent[0] == m.sent[1] && balance("reserved/owner") == "603")
	m.height++
	m.parent, m.hash = m.hash, random()
	m.stamp += 3000
	m.r = receipt{ID: id, BlockNumber: 3, Log: []eventLog{event(c.Network.Token, c.Hot, dest, 601)}}
	m.r.Receipt.Result = "SUCCESS"
	_, e = s.Scan(ctx)
	expect(t, e != nil && balance("reserved/owner") == "603")
	m.r.Log[0] = event(c.Network.Token, c.Hot, dest, 600)
	ok, e = s.Scan(ctx)
	must(t, e)
	expect(t, ok)
	expect(t, balance("reserved/owner") == "0" && balance("available/owner") == "395" && balance("fees") == "5")
	var zero bool
	must(t, db.QueryRow(ctx, "SELECT sum(units)=0 FROM loom.balances").Scan(&zero))
	expect(t, zero)
	_, e = db.Exec(ctx, "DELETE FROM loom.moves")
	expect(t, e != nil)
	// A confirmed contract failure releases exactly the outstanding reservation.
	bad, e := s.send(ctx, "withdraw", "owner", "failed", dest, 50)
	must(t, e)
	must(t, s.screen(ctx, bad))
	must(t, s.prepare(ctx, bad))
	must(t, db.QueryRow(ctx, "SELECT txid FROM loom.operations WHERE id=$1", bad.ID).Scan(&id))
	m.height++
	m.parent, m.hash = m.hash, random()
	m.stamp += 3000
	m.r = receipt{ID: id, BlockNumber: 4, Result: "FAILED"}
	ok, e = s.Scan(ctx)
	must(t, e)
	expect(t, ok && balance("available/owner") == "395" && balance("reserved/owner") == "0")
}

func TestRenewal(t *testing.T) {
	// Exercise the expiry guard in TestFinalityAndRetry's disposable database.
	if os.Getenv("PGDATABASE") != "walletcheck" || os.Getenv("PGUSER") != "loom_app" || os.Getenv("ADDRLOOM_TEST_DIR") == "" || os.Getenv("ADDRLOOM_TEST_DIR") != os.Getenv("PGHOST") {
		t.Skip("requires temporary database")
	}
	ctx := t.Context()
	db, e := pgxpool.New(ctx, "")
	must(t, e)
	defer db.Close()
	c := DemoConfig()
	c.Mode = "live"
	s := Service{DB: db, Config: c}
	o, e := s.send(ctx, "refill", "treasury", "onetime", "", 10)
	must(t, e)
	expected := random()
	_, e = db.Exec(ctx, `UPDATE loom.operations SET state='signing',txid=$2,plan=jsonb_build_object('Timestamp',$3::bigint) WHERE id=$1`, o.ID, expected, time.Now().Add(-20*time.Minute).UnixMilli())
	must(t, e)
	must(t, s.renew(ctx, o.ID, expected, "checked"))
	must(t, s.renew(ctx, o.ID, expected, "checked"))
	expect(t, errors.Is(s.renew(ctx, o.ID, expected, "other"), conflict))
	o, e = read(db.QueryRow(ctx, "SELECT "+columns+" FROM loom.operations WHERE id=$1", o.ID))
	must(t, e)
	expect(t, o.State == "ready" && o.TxID == "")
}

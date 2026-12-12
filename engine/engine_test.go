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
	"slices"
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
	accept                     string
	blocked, unblock           chan struct{}
	compromised                string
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
		if m.blocked != nil {
			var q struct{ Address string }
			must(m.t, json.NewDecoder(req.Body).Decode(&q))
			if q.Address == m.hot {
				close(m.blocked)
				<-m.unblock
				m.blocked = nil
			}
		}
		energy := 500
		if m.low {
			energy = 0
		}
		response = map[string]int{"EnergyLimit": energy, "FreeNetLimit": 300}
	case "/walletsolidity/getaccount":
		var q struct{ Address string }
		must(m.t, json.NewDecoder(req.Body).Decode(&q))
		response = map[string]string{"address": q.Address}
		if q.Address == m.compromised {
			response = map[string]any{"address": q.Address, "owner_permission": permission{Threshold: 2}}
		}
	case "/walletsolidity/triggerconstantcontract":
		response = map[string]any{"result": map[string]bool{"result": true}, "constant_result": []string{fmt.Sprintf("%064x", 5000)}}
	case "/wallet/broadcasthex":
		var x struct{ Transaction string }
		must(m.t, json.NewDecoder(req.Body).Decode(&x))
		m.sent = append(m.sent, x.Transaction)
		if m.accept != "" {
			response = map[string]any{"result": true, "txid": m.accept}
			break
		}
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
	expect(t, len(hits) == 1 && hits[0].Amount.String() == "100")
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
	c.MonotonicFinalized = true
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
	expect(t, errors.Is(s.screen(ctx, dep), conflict)) // no successful reconciliation yet
	initial, e := s.Reconcile(ctx)
	must(t, e)
	s.Record(ctx, "reconcile", initial, nil)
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
	sign := func(expected, genesis string) ([]byte, error) {
		cmd := exec.Command(filepath.Join(d, "loomsign"), path, expected, genesis)
		cmd.Stdin = strings.NewReader(hex.EncodeToString(k.Serialize()))
		return cmd.Output()
	}
	_, e = sign(random(), c.Network.Genesis)
	expect(t, e != nil)
	_, e = sign(id, random())
	expect(t, e != nil)
	out, e := sign(id, c.Network.Genesis)
	must(t, e)
	var signed struct{ Signature string }
	must(t, json.Unmarshal(out, &signed))
	altered := p
	altered.Amount++
	_, e = altered.signed(signed.Signature)
	expect(t, e != nil)
	must(t, s.submit(ctx, w.ID, signed.Signature))
	expect(t, errors.Is(s.renew(ctx, w.ID, id, "early"), conflict))
	s.Record(ctx, "reconcile", nil, unsafe)
	expect(t, errors.Is(s.broadcast(ctx, w.ID), conflict) && len(m.sent) == 0)
	recovered, e := s.Reconcile(ctx)
	must(t, e)
	s.Record(ctx, "reconcile", recovered, nil)
	// Restore the retry clock after deliberately testing a denied manual attempt.
	_, e = db.Exec(ctx, "UPDATE loom.operations SET last_send=NULL WHERE id=$1", w.ID)
	must(t, e)
	// The first Work must send immediately. Stall its RPC while another
	// withdrawal reserves funds, then reject that independent request.
	entered := make(chan struct{})
	m.blocked, m.unblock = entered, make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- s.Work(ctx) }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first broadcast delayed")
	}
	short, cancel := context.WithTimeout(ctx, time.Second)
	independent, err := s.send(short, "withdraw", "owner", "independent", dest, 1)
	cancel()
	close(m.unblock)
	must(t, err)
	expect(t, <-done != nil)
	// An idle pass can clear the heartbeat failure but not this unresolved payout.
	must(t, s.Work(ctx))
	s.Record(ctx, "work", nil, nil)
	statusReq := httptest.NewRequest("GET", "/v1/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+c.OpsKey)
	status := httptest.NewRecorder()
	s.Handler().ServeHTTP(status, statusReq)
	expect(t, status.Code == 200)
	check := exec.CommandContext(ctx, "python3", "../scripts/alerts.py")
	check.Stdin = status.Body
	labels, err := check.CombinedOutput()
	expect(t, err != nil && bytes.Contains(labels, []byte("payments:unknown_broadcasts")) && bytes.Contains(labels, []byte("payments:work_errors")) && bytes.Contains(labels, []byte("platform:rpc")))
	_, e = s.decide(ctx, independent.ID, "reject", "test", true)
	must(t, e)
	// Restart with the same database after an ambiguous send.
	restarted := Service{DB: db, Config: c}
	must(t, restarted.Start(ctx))
	expect(t, errors.Is(restarted.broadcast(ctx, w.ID), conflict) && len(m.sent) == 1)
	resume, e := restarted.Reconcile(ctx)
	must(t, e)
	restarted.Record(ctx, "reconcile", resume, nil)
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
	refresh := func() {
		report, e := s.Reconcile(ctx)
		must(t, e)
		s.Record(ctx, "reconcile", report, nil)
	}
	refresh()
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
	sw, e := read(db.QueryRow(ctx, "SELECT "+columns+" FROM loom.operations WHERE kind='sweep'"))
	must(t, e)
	expect(t, sw.State == "signing")
	advance := func(r receipt) {
		m.height++
		m.parent, m.hash = m.hash, random()
		m.stamp += 1000
		r.BlockNumber = m.height
		m.r = r
		ok, e := s.Scan(ctx)
		must(t, e)
		expect(t, ok)
	}
	advance(receipt{ID: sw.TxID, Result: "FAILED"})
	must(t, s.retrySweep(ctx, sw.ID, sw.TxID, "case"))
	must(t, s.retrySweep(ctx, sw.ID, sw.TxID, "case"))
	expect(t, errors.Is(s.retrySweep(ctx, sw.ID, sw.TxID, "other"), conflict))
	must(t, s.Work(ctx))
	var next string
	must(t, db.QueryRow(ctx, "SELECT txid FROM loom.operations WHERE id=$1", sw.ID).Scan(&next))
	expect(t, next != "" && next != sw.TxID)
	r := receipt{ID: next, Log: []eventLog{event(c.Network.Token, sw.Source, c.Hot, 1000)}}
	r.Receipt.Result = "SUCCESS"
	advance(r)
	var countAttempts int
	must(t, db.QueryRow(ctx, "SELECT count(*) FROM loom.attempts WHERE operation=$1", sw.ID).Scan(&countAttempts))
	expect(t, countAttempts == 2 && balance("available/owner") == "395" && balance("fees") == "5")
	report, e := s.Reconcile(ctx)
	must(t, e)
	expect(t, report.(Report).Surplus == "14605")
	s.Record(ctx, "reconcile", report, nil)
	s.Record(ctx, "work", nil, unsafe)
	s.Record(ctx, "work", nil, nil)
	// An unrelated large transfer and a local one must both allow progress.
	large := event(c.Network.Token, demoAddress(), demoAddress(), 1)
	large.Data = strings.Repeat("f", 64)
	own := event(c.Network.Token, demoAddress(), a.Address, 1)
	own.Data = fmt.Sprintf("%064x", uint64(1)<<63)
	r.ID = random()
	r.Log = []eventLog{large, own, event(c.Network.Token, demoAddress(), a.Address, 25)}
	advance(r)
	var exact string
	must(t, db.QueryRow(ctx, "SELECT amount::text FROM loom.oversize").Scan(&exact))
	expect(t, exact == "9223372036854775808")
	m.compromised = a.Address
	request := func(path, key string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		return w.Code
	}
	s.Record(ctx, "scan", true, nil)
	expect(t, request("/ready", "") == 503) // new receipts revoke previous permit
	expect(t, request("/v1/wallets/owner", c.AppKey) == 409)
	m.compromised = ""
	expect(t, request("/v1/wallets/owner", c.AppKey) == 409)
	var pending string
	must(t, db.QueryRow(ctx, "SELECT id::text FROM loom.operations WHERE state='review'").Scan(&pending))
	_, e = s.decide(ctx, pending, "approve", "case", true)
	expect(t, errors.Is(e, conflict))
	report, e = s.Reconcile(ctx)
	must(t, e)
	expect(t, report.(Report).Deficit)
	s.Record(ctx, "reconcile", report, nil)
	expect(t, request("/v1/status", c.OpsKey) == 200)
	expect(t, request("/ready", "") == 503)
	must(t, db.QueryRow(ctx, "SELECT count(*) FROM loom.health WHERE success IS NOT NULL").Scan(&countAttempts))
	expect(t, countAttempts == 3)
	// Observe a manual return, without touching the customer ledger.
	r.ID = random()
	reverse := event(c.Network.Token, a.Address, account(own.Topics[1]), 1)
	reverse.Data = own.Data
	r.Log = []eventLog{reverse}
	advance(r)
}

func TestRenewal(t *testing.T) {
	// Exercise the expiry guard in an independent database.
	if os.Getenv("PGDATABASE") != "renewcheck" || os.Getenv("PGUSER") != "loom_app" || os.Getenv("ADDRLOOM_TEST_DIR") == "" || os.Getenv("ADDRLOOM_TEST_DIR") != os.Getenv("PGHOST") {
		t.Skip("requires temporary database")
	}
	ctx := t.Context()
	db, e := pgxpool.New(ctx, "")
	must(t, e)
	defer db.Close()
	c := DemoConfig()
	c.Mode = "live"
	c.MonotonicFinalized = true
	c.Hot, c.Cold, c.Network.Token = tron.Encode(bytes.Repeat([]byte{1}, 20)), tron.Encode(bytes.Repeat([]byte{2}, 20)), tron.Encode(bytes.Repeat([]byte{3}, 20))
	c.Network.Genesis, c.Anchor.Hash = topic("test"), topic("anchor")
	s := Service{DB: db, Config: c}
	c.Network.Nodes = [2]addrloom.Node{{URL: "https://a.invalid"}, {URL: "https://b.invalid"}}
	c.Energy, c.Bandwidth, c.FeeLimit = 1, 1, 1
	s.Config = c
	must(t, s.Start(ctx))
	o, e := s.send(ctx, "refill", "treasury", random(), "", 10)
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

func TestTronWebVectors(t *testing.T) {
	data, e := os.ReadFile("testdata/tronweb.json")
	must(t, e)
	var vectors []struct {
		Plan                  Plan
		TxID, Signature, Wire string
	}
	must(t, json.Unmarshal(data, &vectors))
	expect(t, len(vectors) == 3)
	for _, v := range vectors {
		d, e := v.Plan.Digest()
		must(t, e)
		expect(t, hex.EncodeToString(d[:]) == v.TxID)
		wire, e := v.Plan.signed(v.Signature)
		must(t, e)
		expect(t, wire == v.Wire)
	}
}

// A burst from one hot account. Use the actual signer, worker and scanner,
// but synthetic finality and no sleep between polling cycles.
func TestHotCycle(t *testing.T) {
	dir := os.Getenv("ADDRLOOM_TEST_DIR")
	if os.Getenv("PGDATABASE") != "hotcheck" || os.Getenv("PGUSER") != "loom_app" || !strings.HasPrefix(dir, "/tmp/addrloom.") || os.Getenv("PGHOST") != dir {
		t.Skip("run scripts/verify.sh")
	}
	ctx := t.Context()
	db, e := pgxpool.New(ctx, "")
	must(t, e)
	defer db.Close()
	c := DemoConfig()
	key, e := secp256k1.GeneratePrivateKey()
	must(t, e)
	defer key.Zero()
	c.Hot = tron.Address(key.PubKey())
	c.Mode = "live"
	c.MonotonicFinalized = true
	c.Energy, c.Bandwidth, c.FeeLimit = 1, 1, 1
	c.Network.Nodes = [2]addrloom.Node{{URL: "https://a.invalid"}, {URL: "https://b.invalid"}}
	m := &rpc{t: t, height: 1, stamp: c.Anchor.Time.UnixMilli(), hash: c.Anchor.Hash, genesis: c.Network.Genesis}
	c.Network.Client = &http.Client{Transport: m}
	s := &Service{DB: db, Config: c}
	must(t, s.Start(ctx))
	_, e = addrloom.GetOrCreate(ctx, db, "demo", "owner", func(context.Context, string, string) (addrloom.Checkpoint, error) { return c.Anchor, nil })
	must(t, e)
	_, e = db.Exec(ctx, `WITH d AS (INSERT INTO loom.operations(kind,reference,owner_id,source,destination,amount,fee,state)
 VALUES('deposit','seed','owner','ext','dest',1000,0,'credited') RETURNING id)
 INSERT INTO loom.moves SELECT id,'credit','chain','available/owner',1000 FROM d`)
	must(t, e)
	const count = 20
	recipient := demoAddress()
	for i := range count {
		o, e := s.send(ctx, "withdraw", "owner", fmt.Sprint(i), recipient, 10)
		must(t, e)
		_, e = s.decide(ctx, o.ID, "approve", "case", false)
		must(t, e)
	}
	path := filepath.Join(t.TempDir(), "plan")
	var cycles, signs []int64
	for i := range count {
		report, e := s.Reconcile(ctx)
		must(t, e)
		s.Record(ctx, "reconcile", report, nil)
		start := time.Now()
		must(t, s.Work(ctx))
		var p Plan
		var txid string
		must(t, db.QueryRow(ctx, "SELECT plan,txid FROM loom.operations WHERE state='signing'").Scan(&p, &txid))
		if i == 0 {
			for range 3 {
				must(t, s.Work(ctx))
			}
			var waiting int
			must(t, db.QueryRow(ctx, "SELECT count(*) FROM loom.operations WHERE state='ready'").Scan(&waiting))
			expect(t, waiting == count-1 && len(m.sent) == 0)
		}
		raw, e := json.Marshal(p)
		must(t, e)
		must(t, os.WriteFile(path, raw, 0600))
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "loomsign"), path, txid, c.Network.Genesis)
		cmd.Stdin = strings.NewReader(hex.EncodeToString(key.Serialize()))
		started := time.Now()
		data, e := cmd.Output()
		must(t, e)
		signs = append(signs, time.Since(started).Milliseconds())
		var signed struct{ Signature string }
		must(t, json.Unmarshal(data, &signed))
		must(t, s.submit(ctx, p.ID, signed.Signature))
		m.accept = txid
		must(t, s.Work(ctx))
		m.height++
		m.parent, m.hash = m.hash, random()
		m.stamp = time.Now().UnixMilli()
		m.r = receipt{ID: txid, BlockNumber: m.height, Log: []eventLog{event(c.Network.Token, c.Hot, recipient, 10)}}
		m.r.Receipt.Result = "SUCCESS"
		advanced, e := s.Scan(ctx)
		must(t, e)
		expect(t, advanced)
		cycles = append(cycles, time.Since(start).Milliseconds())
	}
	var n int
	must(t, db.QueryRow(ctx, "SELECT count(*) FROM loom.operations WHERE state='confirmed'").Scan(&n))
	expect(t, n == count && len(m.sent) == count)
	slices.Sort(cycles)
	slices.Sort(signs)
	t.Logf("synthetic 20-payment burst cycle p95=%dms p99=%dms signer p95=%dms p99=%dms", cycles[18], cycles[19], signs[18], signs[19])
}

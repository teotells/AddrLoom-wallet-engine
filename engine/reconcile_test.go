package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teotells/AddrLoom-wallet-engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

type snapshotRPC struct {
	*rpc
	calls                  atomic.Int64
	moved                  atomic.Bool
	from, to               string
	once                   sync.Once
	firstRead              func()
	lag                    time.Duration
	rateLimited, wrongHash bool
}

func (m *snapshotRPC) RoundTrip(req *http.Request) (*http.Response, error) {
	m.calls.Add(1)
	if m.lag > 0 {
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(m.lag):
		}
	}
	respond := func(code int, v any) (*http.Response, error) {
		b, e := json.Marshal(v)
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(b))}, e
	}
	switch req.URL.Path {
	case "/walletsolidity/getnowblock":
		if m.moved.Load() {
			return respond(200, map[string]any{"blockID": topic("next"), "block_header": map[string]any{"raw_data": map[string]any{"number": m.height + 1, "timestamp": m.stamp + 3000}}})
		}
	case "/walletsolidity/triggerconstantcontract":
		if m.firstRead != nil {
			m.once.Do(m.firstRead)
		}
		if m.from != "" {
			var in struct{ Parameter string }
			if e := json.NewDecoder(req.Body).Decode(&in); e != nil {
				return nil, e
			}
			// Provider returns both the old source and new destination balances,
			// as if a transfer straddled the reads.
			n := 0
			if a := account(in.Parameter); a == m.from || a == m.to {
				n = 100
			}
			m.moved.Store(true)
			return respond(200, map[string]any{"result": map[string]bool{"result": true}, "constant_result": []string{fmt.Sprintf("%064x", n)}})
		}
	case "/addrloom/v1/snapshot":
		if m.rateLimited {
			return respond(429, struct{}{})
		}
		var x struct {
			Genesis, Hash, Token string
			Height               int64
			Addresses            []string
			Accounts             []any
		}
		if e := json.NewDecoder(req.Body).Decode(&x); e != nil {
			return nil, e
		}
		if m.wrongHash {
			x.Hash = topic("other")
		}
		for _, a := range x.Addresses {
			x.Accounts = append(x.Accounts, map[string]any{"Address": a, "Balance": fmt.Sprintf("%064x", 100), "Account": map[string]string{"address": a}})
		}
		return respond(200, x)
	}
	return m.rpc.RoundTrip(req)
}

func TestCoverage(t *testing.T) {
	if os.Getenv("PGDATABASE") != "snapshotcheck" || os.Getenv("PGUSER") != "loom_app" || !strings.HasPrefix(os.Getenv("PGHOST"), "/tmp/addrloom.") {
		t.Skip("run scripts/verify.sh")
	}
	ctx := t.Context()
	db, e := pgxpool.New(ctx, "")
	must(t, e)
	defer db.Close()
	c := DemoConfig()
	c.Mode = "live"
	c.MonotonicFinalized = true
	c.Energy, c.Bandwidth, c.FeeLimit = 1, 1, 1
	c.Network.Nodes = [2]addrloom.Node{{URL: "https://a.invalid"}, {URL: "https://b.invalid"}}
	m := &snapshotRPC{rpc: &rpc{t: t, height: 1, stamp: c.Anchor.Time.UnixMilli(), hash: c.Anchor.Hash, genesis: c.Network.Genesis}}
	c.Network.Client = &http.Client{Transport: m}
	s := &Service{DB: db, Config: c}
	must(t, s.Start(ctx))
	issue := func(owner string) string {
		a, e := addrloom.GetOrCreate(ctx, db, "demo", owner, func(context.Context, string, string) (addrloom.Checkpoint, error) { return c.Anchor, nil })
		must(t, e)
		return a.Address
	}
	a, b := issue("a"), issue("b")
	var former string
	must(t, db.QueryRow(ctx, "SELECT split_part(old_identity,'/',4) FROM loom.treasury_changes").Scan(&former))
	origin := func(from string, n int64, state, category string) string {
		var id, got string
		must(t, db.QueryRow(ctx, `INSERT INTO loom.operations(kind,reference,source,destination,amount,state,owner_id,fee) VALUES('deposit',$1,$2,$3,$4,$5,'a',0) RETURNING id::text,origin`, random(), from, b, n, state).Scan(&id, &got))
		expect(t, got == category)
		return id
	}
	refresh := func() Report {
		report, e := s.Reconcile(ctx)
		must(t, e)
		s.Record(ctx, "reconcile", report, nil)
		return report.(Report)
	}
	gate := func(want string) {
		var got string
		must(t, db.QueryRow(ctx, "SELECT state FROM loom.coverage").Scan(&got))
		if got != want {
			t.Fatalf("coverage: %s want %s", got, want)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/ready", nil))
		expect(t, (w.Code == 200) == (want == "healthy"))
	}
	s.Record(ctx, "scan", true, nil)
	s.Record(ctx, "work", nil, nil)
	dep := origin(demoAddress(), 100, "review", "external")
	origin(demoAddress(), 30, "rejected", "external")
	origin(demoAddress(), 20, "held", "external")
	before := refresh()
	expect(t, before.Uncredited == "150")
	for source, category := range map[string]string{a: "inventory", c.Hot: "treasury", c.Cold: "treasury", former: "former_treasury"} {
		origin(source, 1000, "held", category)
	}
	after := refresh()
	expect(t, after.Uncredited == "150" && after.Surplus == before.Surplus)
	gate("healthy")
	o, e := s.send(ctx, "cold", "treasury", "test", "", 10)
	must(t, e)
	for _, pair := range [][2]string{{c.Hot, c.Cold}, {c.Cold, c.Hot}, {a, c.Hot}} {
		m.from, m.to = pair[0], pair[1]
		m.moved.Store(false)
		report, e := s.Reconcile(ctx)
		expect(t, e != nil && report == nil)
		s.Record(ctx, "reconcile", report, e)
		gate("unknown")
		m.from = ""
		m.moved.Store(false)
		refresh()
	}
	s.Record(ctx, "reconcile", nil, unsafe)
	gate("unknown")
	_, e = s.decide(ctx, dep, "approve", "case", false)
	expect(t, errors.Is(e, conflict) && errors.Is(s.prepare(ctx, o), conflict))
	refresh()
	gate("healthy")
	_, e = db.Exec(ctx, "UPDATE loom.fence SET started=now()-interval '7 minutes'")
	must(t, e)
	gate("stale")
	// A concurrent journal update must complete during RPC and revoke the result.
	var writeErr error
	m.firstRead = func() {
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		_, writeErr = db.Exec(short, "INSERT INTO loom.moves VALUES($1,'adjust','chain','available/b',30000)", dep)
	}
	_, e = s.Reconcile(ctx)
	must(t, writeErr)
	expect(t, e != nil)
	gate("unknown")
	expect(t, refresh().Deficit)
	gate("deficit")
	s.MonotonicFinalized = false
	_, e = s.Reconcile(ctx)
	expect(t, e != nil)
	gate("unknown")
	s.SnapshotPath = "/addrloom/v1/snapshot"
	m.wrongHash = true
	_, e = s.Reconcile(ctx)
	expect(t, e != nil)
	gate("unknown")
	m.wrongHash = false
	m.rateLimited = true
	_, e = s.Reconcile(ctx)
	expect(t, e != nil)
	gate("unknown")
	m.rateLimited = false
	expect(t, refresh().Deficit)
}

// Opt-in RPC phase timing, with a reproducible provider delay. No external traffic.
func TestSnapshotTiming(t *testing.T) {
	if os.Getenv("LOOM_TIMING") != "1" {
		t.Skip("set LOOM_TIMING=1")
	}
	for _, n := range []int{32, 512, 2048} {
		c := DemoConfig()
		m := &snapshotRPC{rpc: &rpc{t: t, height: 1, stamp: c.Anchor.Time.UnixMilli(), hash: c.Anchor.Hash, genesis: c.Network.Genesis}, lag: 100 * time.Millisecond}
		c.Network.Nodes = [2]addrloom.Node{{URL: "https://a.invalid"}, {URL: "https://b.invalid"}}
		c.Network.Client = &http.Client{Transport: m}
		c.SnapshotPath = "/addrloom/v1/snapshot"
		s := Service{Config: c}
		addresses := []string{c.Hot, c.Cold}
		for i := range n {
			addresses = append(addresses, tron.Encode([]byte(fmt.Sprintf("%020d", i))))
		}
		var times []int64
		for range 20 {
			start := time.Now()
			_, e := s.readAssets(t.Context(), Report{Height: 1, Hash: c.Anchor.Hash}, addresses)
			must(t, e)
			times = append(times, time.Since(start).Milliseconds())
		}
		slices.Sort(times)
		t.Logf("inventory=%d samples=20 calls/pass=%d p95_ms=%d p99_ms=%d", n, m.calls.Load()/20, times[18], times[19])
	}
}

func TestFullPassTiming(t *testing.T) {
	if os.Getenv("PGDATABASE") != "capacitycheck" || os.Getenv("PGUSER") != "loom_app" || !strings.HasPrefix(os.Getenv("PGHOST"), "/tmp/addrloom.") {
		t.Skip("LOOM_TIMING=1 bash scripts/verify.sh")
	}
	ctx := t.Context()
	db, e := pgxpool.New(ctx, "")
	must(t, e)
	defer db.Close()
	c := DemoConfig()
	c.Mode = "live"
	c.Energy, c.FeeLimit, c.Bandwidth = 1, 1, 1
	m := &snapshotRPC{rpc: &rpc{t: t, height: 1, stamp: c.Anchor.Time.UnixMilli(), hash: c.Anchor.Hash, genesis: c.Network.Genesis}, lag: 100 * time.Millisecond}
	c.Network.Nodes = [2]addrloom.Node{{URL: "https://a.invalid"}, {URL: "https://b.invalid"}}
	c.Network.Client = &http.Client{Transport: m}
	c.SnapshotPath = "/addrloom/v1/snapshot"
	s := Service{DB: db, Config: c}
	must(t, s.Start(ctx))
	var times []int64
	for range 20 {
		start := time.Now()
		pass, cancel := context.WithTimeout(ctx, 240*time.Second)
		report, e := s.Reconcile(pass)
		cancel()
		must(t, e)
		expect(t, report.(Report).Addresses == 2050)
		s.Record(ctx, "reconcile", report, nil)
		var state string
		must(t, db.QueryRow(ctx, "SELECT state FROM loom.coverage").Scan(&state))
		expect(t, state == "healthy")
		times = append(times, time.Since(start).Milliseconds())
	}
	slices.Sort(times)
	t.Logf("full pass current=1024 former=1024 samples=20 calls/pass=%d p95_ms=%d p99_ms=%d", m.calls.Load()/20, times[18], times[19])
}

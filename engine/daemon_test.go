package engine

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teotells/AddrLoom-wallet-engine"
)

func TestLegacyDaemon(t *testing.T) {
	dir := os.Getenv("ADDRLOOM_TEST_DIR")
	if os.Getenv("PGDATABASE") != "legacycheck" || os.Getenv("PGUSER") != "loom_app" || !strings.HasPrefix(dir, "/tmp/addrloom.") || os.Getenv("PGHOST") != dir {
		t.Skip("run scripts/verify.sh")
	}
	ctx := t.Context()
	db, e := pgxpool.New(ctx, "")
	must(t, e)
	defer db.Close()
	c := DemoConfig()
	c.Mode = "live"
	c.MonotonicFinalized = true
	c.Energy, c.FeeLimit, c.Bandwidth = 1, 1, 1
	entered := make(chan struct{}, 32)
	node := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/wallet/getblockbynum" {
			entered <- struct{}{}
		}
		select {
		case <-r.Context().Done():
		case <-time.After(8 * time.Second):
		}
	}))
	defer node.Close()
	c.Network.Nodes = [2]addrloom.Node{{URL: node.URL}, {URL: "https://localhost:1"}}
	cert := filepath.Join(dir, "rpc.crt")
	must(t, os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: node.Certificate().Raw}), 0600))
	path := filepath.Join(dir, "config.json")
	listen, e := net.Listen("tcp", "127.0.0.1:0")
	must(t, e)
	addr := listen.Addr().String()
	listen.Close()
	newCmd := func(extra ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, filepath.Join(dir, "loomd"))
		cmd.Env = append(os.Environ(), "SSL_CERT_FILE="+cert, "LOOM_LISTEN="+addr, "LOOM_CONFIG="+path, "NO_PROXY=127.0.0.1,localhost")
		cmd.Env = append(cmd.Env, extra...)
		cmd.WaitDelay = time.Second
		return cmd
	}
	fail := func(extra ...string) {
		cmd := newCmd(extra...)
		must(t, cmd.Start())
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			expect(t, err != nil)
		case <-time.After(4 * time.Second):
			cmd.Process.Kill()
			t.Fatal("invalid configuration started")
		}
	}
	must(t, os.WriteFile(path, []byte(`{"Unknown":true}`), 0600))
	fail()
	b, e := json.Marshal(c)
	must(t, e)
	must(t, os.WriteFile(path, b, 0600))
	fail("PGHOST=" + filepath.Join(dir, "missing"))
	fail("PGDATABASE=unmigrated")
	_, e = addrloom.GetOrCreate(ctx, db, "demo", "owner", func(context.Context, string, string) (addrloom.Checkpoint, error) { return c.Anchor, nil })
	must(t, e)
	// A retry under loom_app must be idempotent on a backfilled failure.
	s := Service{DB: db, Config: c}
	var id string
	must(t, db.QueryRow(ctx, "SELECT id::text FROM loom.operations WHERE reference='bad'").Scan(&id))
	for range 2 {
		must(t, s.retrySweep(ctx, id, strings.Repeat("c", 64), "checked"))
	}
	var n int
	must(t, db.QueryRow(ctx, "SELECT count(*) FROM loom.retries").Scan(&n))
	expect(t, n == 1)
	client := http.Client{Timeout: 5 * time.Second}
	for range 6 {
		cmd := newCmd()
		cmd.Stderr = os.Stderr
		must(t, cmd.Start())
		t.Cleanup(func() { cmd.Process.Kill() })
		base := "http://" + addr
		deadline := time.Now().Add(4 * time.Second)
		for {
			resp, e := client.Get(base + "/health")
			if e == nil {
				resp.Body.Close()
				if resp.StatusCode == 200 {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("daemon failed to start")
			}
			time.Sleep(25 * time.Millisecond)
		}
		speculative, e := net.DialTimeout("tcp", addr, time.Second)
		must(t, e)
		requestDone := make(chan struct{})
		go func() {
			defer close(requestDone)
			req, _ := http.NewRequest("GET", base+"/v1/wallets/owner", nil)
			req.Header.Set("Authorization", "Bearer "+c.AppKey)
			if resp, err := client.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
		// Scan, reconciliation and the wallet handler all have pending TLS requests.
		for range 3 {
			select {
			case <-entered:
			case <-time.After(4 * time.Second):
				t.Fatal("RPC not reached")
			}
		}
		must(t, cmd.Process.Signal(syscall.SIGTERM))
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case e := <-done:
			must(t, e)
		case <-time.After(3 * time.Second):
			cmd.Process.Kill()
			<-done
			t.Fatal("shutdown blocked by RPC")
		}
		speculative.Close()
		<-requestDone
		var intact bool
		must(t, db.QueryRow(ctx, `SELECT count(*)=6 AND count(*) FILTER(WHERE reference='pending' AND state='signing' AND txid=repeat('d',64) AND plan->>'ID'='pending')=1
 AND count(*) FILTER(WHERE reference='signed' AND state='submitted' AND txid=repeat('e',64) AND signature=repeat('e',130) AND plan->>'ID'='signed')=1 FROM loom.operations`).Scan(&intact))
		expect(t, intact)
	}
	fmt.Println("Legacy pending plans preserved across six SIGTERM cycles")
}

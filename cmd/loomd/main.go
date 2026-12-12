package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teotells/AddrLoom-wallet-engine/engine"
)

const demoFile = "/state/demo.json"
const passwordFile = "/auth/password"

func save(path string, b []byte, mode os.FileMode) error {
	if _, e := os.Stat(path); e == nil {
		return nil
	}
	f, e := os.OpenFile(path+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if e != nil {
		return e
	}
	defer f.Close()
	if _, e = f.Write(b); e != nil {
		return e
	}
	if e = f.Chown(65532, 65532); e != nil {
		return e
	}
	if e = f.Sync(); e != nil {
		return e
	}
	return os.Rename(path+".tmp", path)
}

func initDemo() error {
	var b [32]byte
	rand.Read(b[:])
	if e := save(passwordFile, []byte(hex.EncodeToString(b[:])), 0444); e != nil {
		return e
	}
	data, e := json.Marshal(engine.DemoConfig())
	if e != nil {
		return e
	}
	return save(demoFile, data, 0600)
}

type jobs interface {
	Scan(context.Context) (bool, error)
	Work(context.Context) error
	Reconcile(context.Context) (any, error)
	Record(context.Context, string, any, error)
	CoverageDue(context.Context) bool
}

func worker(ctx context.Context, mode string, s jobs) {
	var wg sync.WaitGroup
	loop := func(stage string, budget, interval time.Duration, run func(context.Context) (any, error)) {
		wg.Go(func() {
			for ctx.Err() == nil {
				task, cancel := context.WithTimeout(ctx, budget)
				result, err := run(task)
				cancel()
				if ctx.Err() != nil {
					return
				}
				s.Record(ctx, stage, result, err)
				delay := interval
				if stage == "scan" {
					if err != nil {
						delay = 5 * time.Second
					} else if result == true {
						delay = 50 * time.Millisecond
					}
				}
				if stage == "reconcile" && err != nil {
					delay = 5 * time.Second
				}
				until := time.Now().Add(delay)
				for delay > 0 {
					wait := delay
					if stage == "reconcile" && err == nil {
						wait = min(wait, 2*time.Second)
					}
					select {
					case <-ctx.Done():
						return
					case <-time.After(wait):
					}
					delay = time.Until(until)
					if stage == "reconcile" && err == nil && delay > 0 && s.CoverageDue(ctx) {
						break
					}
				}
			}
		})
	}
	if mode != "demo" {
		loop("scan", 35*time.Second, time.Second, func(c context.Context) (any, error) { return s.Scan(c) })
		loop("reconcile", 4*time.Minute, time.Minute, s.Reconcile)
	}
	if mode != "observe" {
		loop("work", 40*time.Second, time.Second, func(c context.Context) (any, error) { return nil, s.Work(c) })
	}
	wg.Wait()
}

func run() error {
	args := os.Args[1:]
	if len(args) == 1 && args[0] == "init-demo" {
		return initDemo()
	}
	file := os.Getenv("LOOM_CONFIG")
	demo := file == ""
	if demo {
		file = demoFile
	}
	f, e := os.Open(file)
	if e != nil {
		return e
	}
	var c engine.Config
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || dec.Decode(new(any)) != io.EOF || demo != (c.Mode == "demo") {
		return errors.New("configuration")
	}
	f.Close()
	if demo && len(args) == 1 {
		switch args[0] {
		case "app-key":
			fmt.Println(c.AppKey)
			return nil
		case "ops-key":
			fmt.Println(c.OpsKey)
			return nil
		}
	}
	if len(args) > 0 {
		return errors.New("invalid arguments")
	}
	cfg, e := pgxpool.ParseConfig("")
	if e != nil {
		return e
	}
	if demo {
		b, e := os.ReadFile(passwordFile)
		if e != nil {
			return e
		}
		cfg.ConnConfig.Password = string(b)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, e := pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		return e
	}
	defer db.Close()
	s := &engine.Service{DB: db, Config: c}
	startup, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if e = s.Start(startup); e != nil {
		return e
	}
	addr := os.Getenv("LOOM_LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	srv := http.Server{BaseContext: func(net.Listener) context.Context { return ctx }, Addr: addr, Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	// Shutdown waits for a new connection to send its first header, even
	// when it is a speculative connection that will never carry a request.
	// Close only pre-request sockets. Active handlers drain with their context.
	var waiting sync.Map
	srv.ConnState = func(conn net.Conn, state http.ConnState) {
		if state != http.StateNew {
			waiting.Delete(conn)
			return
		}
		waiting.Store(conn, true)
		if ctx.Err() != nil {
			conn.Close()
		}
	}
	done := make(chan struct{})
	go func() { worker(ctx, s.Mode, s); close(done) }()
	defer func() { stop(); <-done }()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		waiting.Range(func(key, value any) bool { key.(net.Conn).Close(); return true })
		shutdown, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	log.Printf("wallet API started in %s mode", c.Mode)
	if e = srv.ListenAndServe(); errors.Is(e, http.ErrServerClosed) {
		<-drained
		return nil
	}
	return e
}

func main() {
	if e := run(); e != nil {
		engine.LogFailure(context.Background(), "startup", "", e)
		os.Exit(1)
	}
}

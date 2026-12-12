// Command loom is an operator client. Database access is its authorization boundary.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teotells/AddrLoom-wallet-engine"
)

var usage = errors.New(`loom import POOL PUBLIC_LIST PIN_SHA256
loom stats POOL
loom current POOL OWNER
loom issue POOL OWNER REQUEST ACTOR REASON [TARGET]
loom rotate POOL OWNER REQUEST ACTOR REASON EXPECTED [TARGET]
loom hold POOL ADDRESS
loom pause POOL
loom resume POOL
loom change-treasury POOL OLD_HOT OLD_COLD NEW_HOT NEW_COLD EVIDENCE
loom record-return POOL DEPOSIT_REFERENCE RETURN_TXID EVIDENCE
loom quarantine-free POOL`)

func read(path string, max int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, addrloom.ErrInput
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(b)) > max {
		return nil, addrloom.ErrInput
	}
	return b, nil
}

func operate(ctx context.Context, db *pgxpool.Pool, args []string) (any, error) {
	if len(args) < 2 {
		return nil, usage
	}
	op, pool := args[0], args[1]
	switch {
	case op == "import" && len(args) == 4:
		data, err := read(args[2], 1660000)
		if err != nil {
			return nil, err
		}
		return nil, addrloom.Register(ctx, db, pool, data, args[3])
	case op == "change-treasury" && len(args) == 7:
		return nil, changeTreasury(ctx, db, pool, args[2], args[3], args[4], args[5], args[6])
	case op == "record-return" && len(args) == 5:
		return nil, recordReturn(ctx, db, pool, args[2], args[3], args[4])
	case op == "stats" && len(args) == 2:
		var s struct {
			Paused                      bool
			Free, Current, Former, Held int64
		}
		err := db.QueryRow(ctx, `SELECT paused,count(*) FILTER(WHERE state='free'),count(*) FILTER(WHERE state='current'),
     count(*) FILTER(WHERE state='former'),count(*) FILTER(WHERE state='held')
     FROM addrloom.pools LEFT JOIN addrloom.slots ON pool=name WHERE name=$1 GROUP BY paused`, pool).Scan(&s.Paused, &s.Free, &s.Current, &s.Former, &s.Held)
		return s, err
	case op == "current" && len(args) == 3:
		return addrloom.Current(ctx, db, pool, args[2])
	case op == "hold" && len(args) == 3 && args[2] != "":
		return nil, addrloom.Hold(ctx, db, pool, args[2])
	case op == "quarantine-free" && len(args) == 2:
		return nil, addrloom.Hold(ctx, db, pool, "")
	case (op == "pause" || op == "resume") && len(args) == 2:
		return nil, addrloom.Pause(ctx, db, pool, op == "pause")
	case op == "issue" && (len(args) == 6 || len(args) == 7), op == "rotate" && (len(args) == 7 || len(args) == 8):
		r := addrloom.Request{Pool: pool, Owner: args[2], ID: args[3], Actor: args[4], Reason: args[5]}
		rest := args[6:]
		if op == "rotate" {
			if rest[0] == "" {
				return nil, usage
			}
			r.Expected, rest = rest[0], rest[1:]
		}
		if len(rest) > 0 {
			if rest[0] == "" {
				return nil, usage
			}
			r.Target = rest[0]
		}
		data, err := read(os.Getenv("LOOM_NETWORK_FILE"), 65536)
		if err != nil {
			return nil, addrloom.ErrInput
		}
		var n addrloom.Network
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if dec.Decode(&n) != nil || dec.Decode(new(any)) != io.EOF || n.Pool != pool {
			return nil, addrloom.ErrInput
		}
		return addrloom.Issue(ctx, db, r, n.Inspect)
	default:
		return nil, usage
	}
}

func run() error {
	if len(os.Args) < 3 {
		return usage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := pgxpool.New(ctx, "")
	if err != nil {
		return err
	}
	defer db.Close()
	result, err := operate(ctx, db, os.Args[1:])
	if err != nil {
		return err
	}
	if result == nil {
		return nil
	}
	return json.NewEncoder(os.Stdout).Encode(result)
}

func main() {
	if err := run(); err != nil {
		message := "operation failed, check configuration and database, retry writes with the same request ID"
		for _, e := range []error{usage, addrloom.ErrInput, addrloom.ErrProof, addrloom.ErrPaused, addrloom.ErrConflict, addrloom.ErrStale, addrloom.ErrEmpty, addrloom.ErrUnknown, addrloom.ErrUnsafe, addrloom.ErrBoundary} {
			if errors.Is(err, e) {
				message = e.Error()
				break
			}
		}
		fmt.Fprintln(os.Stderr, message)
		os.Exit(1)
	}
}

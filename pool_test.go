package addrloom

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("expected %v, got %v", target, err)
	}
}

func cluster(t *testing.T) *pgxpool.Pool {
	t.Helper()
	d := os.Getenv("ADDRLOOM_TEST_DIR")
	if d == "" {
		t.Skip("run scripts/verify.sh for PostgreSQL")
	}
	if !strings.HasPrefix(d, "/tmp/addrloom.") || os.Getenv("PGHOST") != d || os.Getenv("PGUSER") != "loomtest" {
		t.Fatal("expected disposable cluster")
	}
	db, err := pgxpool.New(t.Context(), "")
	must(t, err)
	t.Cleanup(db.Close)
	return db
}

func pin(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func key(t *testing.T) *secp256k1.PrivateKey {
	k, err := secp256k1.GeneratePrivateKey()
	must(t, err)
	t.Cleanup(k.Zero)
	return k
}

func row(pool string, k *secp256k1.PrivateKey) []byte {
	addr := tron.Address(k.PubKey())
	h := tron.Challenge(pool, addr)
	return []byte(fmt.Sprintf("%s %x\n", addr, ecdsa.SignCompact(k, h[:], true)))
}

func good(context.Context, string, string) (Checkpoint, error) {
	return Checkpoint{100, pin([]byte("tip")), time.Now()}, nil
}

func initial(pool, owner string) Request {
	return Request{Pool: pool, Owner: owner, ID: "open-" + owner, Actor: "app", Reason: "signup"}
}

func TestWorkflow(t *testing.T) {
	db := cluster(t)
	ctx := t.Context()
	_, err := db.Exec(ctx, Schema)
	must(t, err)
	d := os.Getenv("ADDRLOOM_TEST_DIR")
	batch, err := os.ReadFile(filepath.Join(d, "batch", "public.list"))
	must(t, err)
	checksum, err := os.ReadFile(filepath.Join(d, "pin"))
	must(t, err)
	if string(checksum) != "SHA256 "+pin(batch)+"\n" {
		t.Fatal("unexpected checksum")
	}
	lines := bytes.Split(batch, []byte{'\n'})
	addr := func(i int) string { return string(lines[i][:34]) }
	add := func(pool string, b []byte) error { return Register(ctx, db, pool, b, pin(b)) }
	want(t, Register(ctx, db, "demo", batch, "bad"), ErrProof)
	want(t, add("other", batch), ErrProof)
	want(t, add("demo", append(bytes.Clone(batch), batch...)), ErrProof)
	tampered := bytes.Clone(batch)
	tampered[40] ^= 1
	want(t, add("demo", tampered), ErrProof)
	must(t, add("demo", batch))
	r := initial("demo", "alpha")
	issue := func(r Request, check Inspector, target error) Assignment {
		t.Helper()
		a, err := Issue(ctx, db, r, check)
		want(t, err, target)
		if err != nil && a.Address != "" {
			t.Fatal("address leaked after error")
		}
		return a
	}
	issue(r, good, ErrPaused)
	must(t, Pause(ctx, db, r.Pool, false))
	issue(r, nil, ErrInput)
	issue(r, func(context.Context, string, string) (Checkpoint, error) { return Checkpoint{}, ErrUnsafe }, ErrUnsafe)
	// Pause must complete during inspection and prevent publication.
	issue(r, func(ctx context.Context, pool, address string) (Checkpoint, error) {
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		must(t, Pause(short, db, pool, true))
		return good(ctx, pool, address)
	}, ErrPaused)
	must(t, Pause(ctx, db, r.Pool, false))
	a := issue(r, good, nil)
	if !a.Current || a.Address != addr(0) || a.Owner != r.Owner {
		t.Fatal("first issue")
	}
	if got := issue(r, good, nil); got != a {
		t.Fatal("replay changed result")
	}
	changed := r
	changed.Owner = "beta"
	issue(changed, good, ErrConflict)
	changed = r
	changed.ID = "second"
	issue(changed, good, ErrStale)
	changed.Expected = addr(1)
	issue(changed, good, ErrStale)
	changed.Expected = a.Address
	changed.Target = addr(3)
	for _, bad := range []Checkpoint{{99, a.Hash, time.Now()}, {100, pin(nil), time.Now()}, {101, a.Hash, time.Now().Add(-time.Hour)}, {101, a.Hash, time.Now().Add(time.Hour)}} {
		issue(changed, func(context.Context, string, string) (Checkpoint, error) { return bad, nil }, ErrUnsafe)
	}
	current, err := Current(ctx, db, r.Pool, r.Owner)
	must(t, err)
	if current != a {
		t.Fatal("failed rotation changed owner")
	}
	b := issue(changed, good, nil)
	if b.Previous != a.Address || b.Address != addr(3) || !b.Current || issue(r, good, nil).Current {
		t.Fatal("incorrect rotation")
	}
	third := changed
	third.Target = ""
	third.Expected = b.Address
	third.ID = "third"
	c := issue(third, good, nil)
	if c.Previous != b.Address || c.Address != addr(1) {
		t.Fatal("second rotation")
	}
	latest, err := GetOrCreate(ctx, db, "demo", "alpha", good)
	must(t, err)
	if latest != c {
		t.Fatal("get-or-create exposed a former address")
	}
	must(t, add("demo", batch))
	other := initial("demo", "beta")
	other.Target = a.Address
	issue(other, good, ErrEmpty)
	must(t, Hold(ctx, db, r.Pool, addr(2)))
	other.Target = addr(2)
	issue(other, good, ErrEmpty)
	for _, sql := range []string{"DELETE FROM addrloom.slots", "UPDATE addrloom.slots SET state='free' WHERE state='held'", "UPDATE addrloom.slots SET owner_id='other' WHERE state='former'"} {
		if _, err = db.Exec(ctx, sql); err == nil {
			t.Fatal("immutable state changed")
		}
	}
	must(t, Pause(ctx, db, r.Pool, true))
	_, err = Current(ctx, db, r.Pool, r.Owner)
	want(t, err, ErrPaused)
	issue(r, good, ErrPaused)
	canonical := func(_ context.Context, h int64) (string, error) {
		if h != a.Height {
			t.Fatal("wrong anchor")
		}
		return a.Hash, nil
	}
	late := c.IssuedAt.Add(time.Minute)
	hit, err := Resolve(ctx, db, r.Pool, a.Address, a.Height+1, late, canonical)
	must(t, err)
	if hit.Current || hit.Owner != r.Owner {
		t.Fatal("lost late receipt")
	}
	_, err = Resolve(ctx, db, r.Pool, a.Address, a.Height, late, canonical)
	want(t, err, ErrBoundary)
	_, err = Resolve(ctx, db, r.Pool, a.Address, a.Height+1, a.IssuedAt, canonical)
	want(t, err, ErrBoundary)
	_, err = Resolve(ctx, db, r.Pool, a.Address, a.Height+1, late, func(context.Context, int64) (string, error) { return pin(nil), nil })
	want(t, err, ErrBoundary)
	_, err = Resolve(ctx, db, r.Pool, addr(2), a.Height+1, late, canonical)
	want(t, err, ErrUnknown)
	must(t, Pause(ctx, db, r.Pool, false))

	k := key(t)
	must(t, add("one", row("one", k)))
	want(t, add("two", append(row("two", key(t)), row("two", k)...)), ErrProof)
	want(t, Pause(ctx, db, "two", false), ErrUnknown)
	must(t, Pause(ctx, db, "one", false))
	var wg sync.WaitGroup
	const count = 24
	results := make([]Assignment, count)
	errs := make([]error, count)
	race := func(same bool) {
		for i := range count {
			wg.Go(func() {
				owner := fmt.Sprintf("client-%d", i)
				if same {
					owner = "same"
				}
				if same {
					results[i], errs[i] = GetOrCreate(ctx, db, "one", owner, good)
				} else {
					results[i], errs[i] = Issue(ctx, db, initial("one", owner), good)
				}
			})
		}
		wg.Wait()
	}
	race(false)
	wins := 0
	for i, e := range errs {
		if e == nil {
			wins++
			if results[i].Address != tron.Address(k.PubKey()) {
				t.Fatal("wrong pool")
			}
		} else {
			want(t, e, ErrEmpty)
		}
	}
	if wins != 1 {
		t.Fatalf("race winners %d", wins)
	}
	must(t, add("one", row("one", key(t))))
	race(true)
	for i, e := range errs {
		must(t, e)
		if results[i] != results[0] {
			t.Fatal("concurrent retry mismatch")
		}
	}
}

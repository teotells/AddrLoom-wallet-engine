//go:build grants

package addrloom

import (
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestGrants(t *testing.T) {
	ctx := t.Context()
	if os.Getenv("PGHOST") != os.Getenv("ADDRLOOM_TEST_DIR") || os.Getenv("ADDRLOOM_TEST_DIR") == "" || os.Getenv("PGUSER") != "loom_app" {
		t.Fatal("expected isolated application role")
	}
	db, err := pgxpool.New(ctx, "")
	must(t, err)
	defer db.Close()
	a, err := GetOrCreate(ctx, db, "demo", "restricted", good)
	must(t, err)
	r := initial("demo", "restricted")
	r.Expected = a.Address
	_, err = Issue(ctx, db, r, good)
	must(t, err)
}

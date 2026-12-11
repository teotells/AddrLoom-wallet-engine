//go:build restore

package addrloom

import "testing"

func TestRestore(t *testing.T) {
	db := cluster(t)
	ctx := t.Context()
	var free, held int
	must(t, db.QueryRow(ctx, "SELECT count(*) FROM addrloom.slots WHERE pool='demo' AND state='free'").Scan(&free))
	if free != 2 {
		t.Fatal("restore requires free inventory")
	}
	must(t, Hold(ctx, db, "demo", ""))
	must(t, db.QueryRow(ctx, "SELECT count(*) FROM addrloom.slots WHERE pool='demo' AND state='held'").Scan(&held))
	if held != free+1 {
		t.Fatal("quarantine missed restored inventory")
	}
	r := initial("demo", "new")
	_, err := Issue(ctx, db, r, good)
	want(t, err, ErrPaused)
	must(t, Pause(ctx, db, "demo", false))
	_, err = Issue(ctx, db, r, good)
	want(t, err, ErrEmpty)
	a, err := Current(ctx, db, "demo", "alpha")
	must(t, err)
	if a.RequestID != "third" {
		t.Fatal("lost assignment during restore")
	}
}

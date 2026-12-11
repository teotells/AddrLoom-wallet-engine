package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/teotells/AddrLoom-wallet-engine"
)

func TestOperatorInput(t *testing.T) {
	for _, args := range [][]string{nil, {"hold", "p", ""}, {"issue", "p", "c", "r", "a", "why", ""}, {"rotate", "p", "c", "r", "a", "why", ""}, {"resume", "p", "extra"}} {
		if _, err := operate(context.Background(), nil, args); !errors.Is(err, usage) {
			t.Fatal("unsafe command accepted")
		}
	}
	path := filepath.Join(t.TempDir(), "network")
	t.Setenv("LOOM_NETWORK_FILE", path)
	for _, config := range []string{`{"Pool":"other"}`, `{"Pool":"p","unexpected":true}`, `{"Pool":"p"} {}`} {
		if err := os.WriteFile(path, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := operate(t.Context(), nil, []string{"issue", "p", "c", "r", "a", "why"}); !errors.Is(err, addrloom.ErrInput) {
			t.Fatal("bad network accepted")
		}
	}
}

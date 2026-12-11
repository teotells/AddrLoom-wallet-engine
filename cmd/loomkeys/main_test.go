package main

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

func TestPrivateInput(t *testing.T) {
	k, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	defer k.Zero()
	s := hex.EncodeToString(k.Serialize())
	for _, bad := range []string{"", "x", strings.Repeat("0", 64), strings.Repeat("f", 64), strings.Repeat("g", 64), s + "\n" + s, s + "\nbad"} {
		var b bytes.Buffer
		if fromReader("demo", strings.NewReader(bad), &b) != badInput {
			t.Fatal("invalid input accepted")
		}
	}
	var pub bytes.Buffer
	if fromReader("demo", strings.NewReader(s), &pub) != nil || pub.Len() != 166 || strings.Contains(pub.String(), s) {
		t.Fatal("public output")
	}
}

func TestGenerate(t *testing.T) {
	if run(nil) == nil || run([]string{"prove", "!"}) == nil || run([]string{"generate", "demo", "0", "bad", "."}) == nil {
		t.Fatal("invalid options accepted")
	}
}

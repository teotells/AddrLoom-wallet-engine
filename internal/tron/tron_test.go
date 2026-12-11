package tron

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

func TestGeneratorPoint(t *testing.T) {
	// Public secp256k1 generator and its standard Ethereum payload.
	g := secp256k1.S256().Params()
	pub, err := secp256k1.ParsePubKey(append(append([]byte{4}, g.Gx.Bytes()...), g.Gy.Bytes()...))
	if err != nil {
		t.Fatal(err)
	}
	addr := Address(pub)
	raw, ok := Payload(addr)
	digest := sha256.Sum256(raw)
	if !ok || hex.EncodeToString(digest[:12]) != "d6f781065c489e6513f45bc3" {
		t.Fatal("unexpected keccak payload")
	}
	for _, bad := range []string{"", addr[:33] + "0", addr[:32] + "11", strings.Repeat("1", 34)} {
		if _, ok = Payload(bad); ok {
			t.Fatal("bad address accepted")
		}
	}
}

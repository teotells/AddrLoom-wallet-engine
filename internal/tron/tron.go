// Package tron implements the public address and proof formats shared by both tools.
package tron

import (
	"bytes"
	"crypto/sha256"
	"math/big"
	"regexp"
	"strings"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"golang.org/x/crypto/sha3"
)

var ID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,95}$`)

func Challenge(pool, address string) [32]byte {
	return sha256.Sum256([]byte("github.com/teotells/AddrLoom-wallet-engine/v1/tron/" + pool + "/" + address))
}

const digits = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

func Address(public *secp256k1.PublicKey) string {
	h := sha3.NewLegacyKeccak256()
	h.Write(public.SerializeUncompressed()[1:])
	return Encode(h.Sum(nil)[12:])
}

func Encode(payload []byte) string {
	if len(payload) != 20 {
		return ""
	}
	var buf [25]byte
	buf[0] = 0x41
	copy(buf[1:21], payload)
	sum := sha256.Sum256(buf[:21])
	sum = sha256.Sum256(sum[:])
	copy(buf[21:], sum[:4])

	// The fixed network prefix makes every encoded result exactly 34 digits.

	n, base, mod := new(big.Int).SetBytes(buf[:]), big.NewInt(58), new(big.Int)
	var out [34]byte
	for i := len(out) - 1; i >= 0; i-- {
		n.DivMod(n, base, mod)
		out[i] = digits[mod.Int64()]
	}
	return string(out[:])
}

// Payload verifies a Base58Check address and returns its 20-byte ABI payload.
func Payload(s string) ([]byte, bool) {
	if len(s) != 34 || s[0] != 'T' {
		return nil, false
	}
	n, base := new(big.Int), big.NewInt(58)
	for _, c := range s {
		i := strings.IndexRune(digits, c)
		if i < 0 {
			return nil, false
		}
		n.Mul(n, base).Add(n, big.NewInt(int64(i)))
	}
	b := n.Bytes()
	if len(b) != 25 || b[0] != 0x41 {
		return nil, false
	}
	h := sha256.Sum256(b[:21])
	h = sha256.Sum256(h[:])
	return b[1:21], bytes.Equal(h[:4], b[21:])
}

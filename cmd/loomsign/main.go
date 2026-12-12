// loomsign reconstructs the transaction from independently approved fields.
package main

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/teotells/AddrLoom-wallet-engine/engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

func run() bool {
	if len(os.Args) != 4 {
		return false
	}
	var plan engine.Plan
	input, err := os.ReadFile(os.Args[1])
	if err != nil || json.Unmarshal(input, &plan) != nil {
		return false
	}
	d, err := plan.Digest()
	if plan.Genesis != os.Args[3] || err != nil || hex.EncodeToString(d[:]) != os.Args[2] || plan.Timestamp > time.Now().UnixMilli()+15000 || plan.Timestamp+600000 <= time.Now().UnixMilli() {
		return false
	}
	// A batch is streamed directly from the offline decryptor.
	var selected string
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := scanner.Bytes()
		var b [32]byte
		if len(line) != 64 {
			return false
		}
		_, e := hex.Decode(b[:], line)
		clear(line)
		var scalar secp256k1.ModNScalar
		if e != nil || scalar.SetBytes(&b) != 0 || scalar.IsZero() {
			return false
		}
		clear(b[:])
		k := secp256k1.NewPrivateKey(&scalar)
		scalar.Zero()
		if tron.Address(k.PubKey()) == plan.Source {
			if selected != "" {
				k.Zero()
				return false
			}
			sig := ecdsa.SignCompact(k, d[:], false)
			selected = hex.EncodeToString(append(sig[1:], sig[0]-27))
		}
		k.Zero()
	}
	if scanner.Err() != nil || selected == "" || plan.Timestamp+600000 <= time.Now().UnixMilli() {
		return false
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{"signature": selected}) == nil
}

func main() {
	if !run() {
		fmt.Fprintln(os.Stderr, "expected loomsign PLAN_FILE APPROVED_TXID APPROVED_GENESIS with matching unexpired plan and private input")
		os.Exit(1)
	}
}

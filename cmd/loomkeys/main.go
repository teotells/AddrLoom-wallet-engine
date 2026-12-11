// Command loomkeys prepares address lists offline. Only public proofs leave the signer.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

const limit = 10000

var badInput = errors.New("invalid or duplicate key, empty input or more than 10000 entries")
var recipient = regexp.MustCompile(`^age1[a-z0-9]{58}$`)

func proof(pool string, k *secp256k1.PrivateKey, out *bytes.Buffer, seen map[string]bool) error {
	defer k.Zero()
	a := tron.Address(k.PubKey())
	if seen[a] || len(seen) >= limit {
		return badInput
	}
	seen[a] = true
	d := tron.Challenge(pool, a)
	fmt.Fprintf(out, "%s %x\n", a, ecdsa.SignCompact(k, d[:], true))
	return nil
}

func fromReader(pool string, r io.Reader, out *bytes.Buffer) error {
	seen := map[string]bool{}
	s := bufio.NewScanner(r)
	for s.Scan() {
		var key secp256k1.ModNScalar
		var raw [32]byte
		if len(s.Bytes()) != 64 {
			return badInput
		}
		_, err := hex.Decode(raw[:], s.Bytes())
		clear(s.Bytes())
		overflow := key.SetBytes(&raw)
		clear(raw[:])
		if err != nil || overflow != 0 || key.IsZero() {
			key.Zero()
			return badInput
		}
		k := secp256k1.NewPrivateKey(&key)
		key.Zero()
		if err = proof(pool, k, out, seen); err != nil {
			return err
		}
	}
	if s.Err() != nil || len(seen) == 0 {
		return badInput
	}
	return nil
}

func generate(pool string, n int, dest, dir string, out *bytes.Buffer) error {
	if n < 1 || n > limit || !recipient.MatchString(dest) {
		return errors.New("expected count 1..10000 and an age X25519 recipient")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return errors.New("use a new directory with an existing parent")
	}
	// Keep even an incomplete encrypted backup on failure. Never publish a partial list.
	f, err := os.OpenFile(filepath.Join(dir, "keys.age"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("cannot create backup")
	}
	defer f.Close()
	cmd := exec.Command("age", "-r", dest)
	cmd.Stdout = f
	pipe, err := cmd.StdinPipe()
	if err != nil || cmd.Start() != nil {
		return errors.New("cannot start age")
	}
	seen := map[string]bool{}
	for range n {
		var k *secp256k1.PrivateKey
		k, err = secp256k1.GeneratePrivateKey()
		if err != nil {
			break
		}
		raw := k.Serialize()
		var line [65]byte
		hex.Encode(line[:64], raw)
		clear(raw)
		line[64] = '\n'
		_, err = pipe.Write(line[:])
		clear(line[:])
		if err != nil {
			k.Zero()
			break
		}
		if err = proof(pool, k, out, seen); err != nil {
			break
		}
	}
	closed := pipe.Close()
	waited := cmd.Wait()
	if err != nil || closed != nil || waited != nil || f.Sync() != nil || f.Close() != nil {
		return errors.New("generation or encryption failed, discard batch")
	}
	m, err := os.OpenFile(filepath.Join(dir, "public.list"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("cannot create public list")
	}
	defer m.Close()
	if _, err = m.Write(out.Bytes()); err != nil || m.Sync() != nil || m.Close() != nil {
		return errors.New("cannot save public list")
	}
	return nil
}

func run(args []string) error {
	usage := errors.New("usage: loomkeys generate POOL COUNT AGE_RECIPIENT NEW_DIR | loomkeys prove POOL < private-input")
	if len(args) < 2 || !tron.ID.MatchString(args[1]) {
		return usage
	}
	var out bytes.Buffer
	switch {
	case len(args) == 5 && args[0] == "generate":
		count, err := strconv.Atoi(args[2])
		if err != nil {
			return usage
		}
		if err = generate(args[1], count, args[3], args[4], &out); err != nil {
			return err
		}
	case len(args) == 2 && args[0] == "prove":
		if err := fromReader(args[1], os.Stdin, &out); err != nil {
			return err
		}
		if _, err := os.Stdout.Write(out.Bytes()); err != nil {
			return errors.New("public output failed")
		}
	default:
		return usage
	}
	fmt.Fprintf(os.Stderr, "SHA256 %x\n", sha256.Sum256(out.Bytes()))
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

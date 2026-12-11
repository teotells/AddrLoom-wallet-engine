package addrloom

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTwoNodes(t *testing.T) {
	addr := tron.Address(key(t).PubKey())
	payload, _ := tron.Payload(addr)
	now := time.Now().UnixMilli()
	genesis := pin([]byte("chain"))
	config := Network{Pool: "demo", Genesis: genesis, Token: tron.Address(key(t).PubKey()), Caller: tron.Address(key(t).PubKey()),
		Nodes: [2]Node{{URL: "https://first.invalid"}, {URL: "https://second.invalid"}}}
	for _, mode := range []string{"ok", "adjacent", "nonzero", "unknown", "null", "active", "fork", "stale", "offline", "wrong-network", "redirect", "oversized", "same-host", "wrong-parent"} {
		t.Run(mode, func(t *testing.T) {
			n := config
			if mode == "same-host" {
				n.Nodes[1] = n.Nodes[0]
			}
			n.Client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.Method != "POST" {
					t.Error("wrong method")
				}
				var in map[string]any
				if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
					t.Error(err)
				}
				req.Body.Close()
				second := req.URL.Host == "second.invalid"
				reply := func(body string) (*http.Response, error) {
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
				}
				if second {
					switch mode {
					case "offline":
						return nil, context.DeadlineExceeded
					case "redirect":
						return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"https://elsewhere.invalid"}}, Body: http.NoBody}, nil
					case "oversized":
						return reply(strings.Repeat(" ", (8<<20)+1))
					}
				}
				switch req.URL.Path {
				case "/wallet/getblockbynum":
					if second && mode == "wrong-network" {
						return reply("{}")
					}
					return reply(fmt.Sprintf(`{"blockID":%q}`, genesis))
				case "/walletsolidity/getaccount":
					if in["address"] != addr {
						t.Error("account query")
					}
					if second {
						switch mode {
						case "unknown":
							return reply(`{"Error":"rejected"}`)
						case "null":
							return reply("null")
						case "active":
							return reply(`{"address":"activated"}`)
						}
					}
					return reply("{}")
				case "/walletsolidity/triggerconstantcontract":
					if in["parameter"] != fmt.Sprintf("%064x", payload) || in["contract_address"] != config.Token || in["owner_address"] != config.Caller || in["function_selector"] != "balanceOf(address)" {
						t.Error("balance query")
					}
					v := 0
					if second && mode == "nonzero" {
						v = 1
					}
					return reply(fmt.Sprintf(`{"result":{"result":true},"constant_result":["%064x"]}`, v))
				case "/walletsolidity/getnowblock", "/wallet/getnowblock":
					h := 100
					if req.URL.Path == "/wallet/getnowblock" {
						h = 110
					}
					if second && (mode == "adjacent" || mode == "wrong-parent") {
						h++
					}
					ts := now + int64(h-110)*3000
					hash := func(i int) string { return pin([]byte(fmt.Sprint(i))) }
					id, parent := hash(h), hash(h-1)
					if second {
						switch mode {
						case "fork":
							id = hash(500)
						case "stale":
							ts -= 600000
						case "wrong-parent":
							parent = hash(500)
						}
					}
					return reply(fmt.Sprintf(`{"blockID":%q,"block_header":{"raw_data":{"number":%d,"parentHash":%q,"timestamp":%d}}}`, id, h, parent, ts))
				}
				t.Error("unexpected route")
				return nil, ErrUnsafe
			})}
			tip, err := n.Inspect(t.Context(), "demo", addr)
			switch mode {
			case "ok":
				must(t, err)
				if tip.Height != 110 {
					t.Fatal("wrong height")
				}
			case "adjacent":
				must(t, err)
				if tip.Height != 111 {
					t.Fatal("wrong height")
				}
			default:
				want(t, err, ErrUnsafe)
			}
		})
	}
}

func TestInvalidInput(t *testing.T) {
	ctx := t.Context()
	r := initial("pool", " a")
	_, err := Issue(ctx, nil, r, good)
	want(t, err, ErrInput)
	r = initial("pool", "a")
	r.Target = "bad"
	_, err = Issue(ctx, nil, r, good)
	want(t, err, ErrInput)
	for _, list := range [][]byte{nil, []byte("bad"), []byte("bad\n"), make([]byte, 1660001)} {
		want(t, Register(ctx, nil, "pool", list, pin(list)), ErrProof)
	}
}

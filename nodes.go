package addrloom

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

// Node must be an independent HTTPS service. Credentials are sent only to that endpoint.
type Node struct {
	URL     string
	Headers http.Header
}

// Network implements the conservative issuance policy for fresh, unactivated addresses.
// Use one immutable network and token configuration per pool.
type Network struct {
	Pool, Genesis, Token, Caller string
	Nodes                        [2]Node
	// Client may customize TLS roots and transport. Redirects and cookies are disabled.
	Client *http.Client `json:"-"`
}

type block struct {
	ID     string `json:"blockID"`
	Header struct {
		Data struct {
			Height int64  `json:"number"`
			Parent string `json:"parentHash"`
			Millis int64  `json:"timestamp"`
		} `json:"raw_data"`
	} `json:"block_header"`
}

func (b block) tip() Checkpoint {
	d := b.Header.Data
	return Checkpoint{d.Height, b.ID, time.UnixMilli(d.Millis)}
}

func (b block) fresh() bool {
	t := b.tip()
	age := time.Since(t.Time)
	return t.Height > 0 && hashPattern.MatchString(t.Hash) && hashPattern.MatchString(b.Header.Data.Parent) && age >= -15*time.Second && age <= 2*time.Minute
}

func agree(a, b block) (Checkpoint, bool) {
	x, y := a.tip(), b.tip()
	if x.Height > y.Height {
		return agree(b, a)
	}
	if x.Height == y.Height {
		return y, x == y && a.Header.Data.Parent == b.Header.Data.Parent
	}
	return y, x.Height+1 == y.Height && x.Hash == b.Header.Data.Parent && x.Time.Before(y.Time)
}

func (n Node) post(ctx context.Context, c *http.Client, route string, input any, out any) bool {
	data, err := json.Marshal(input)
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(n.URL, "/")+route, bytes.NewReader(data))
	if err != nil {
		return false
	}
	if n.Headers != nil {
		req.Header = n.Headers.Clone()
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false
	}
	const limit = 8 << 20
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || len(body) > limit {
		return false
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(body, &envelope) != nil || envelope == nil {
		return false
	}
	for k := range envelope {
		if strings.EqualFold(k, "error") || strings.EqualFold(k, "code") {
			return false
		}
	}
	return json.Unmarshal(body, out) == nil
}

type observation struct{ solid, head block }

func (net Network) observe(ctx context.Context, c *http.Client, n Node, addr, param string) (observation, bool) {
	var genesis block
	if !n.post(ctx, c, "/wallet/getblockbynum", map[string]int{"num": 0}, &genesis) || genesis.ID != net.Genesis {
		return observation{}, false
	}
	empty := struct{}{}
	const solid = "/walletsolidity/getnowblock"
	for range 2 {
		var before, after, head block
		if !n.post(ctx, c, solid, empty, &before) || !before.fresh() {
			return observation{}, false
		}
		var account map[string]json.RawMessage
		if !n.post(ctx, c, "/walletsolidity/getaccount", map[string]any{"visible": true, "address": addr}, &account) || len(account) != 0 {
			return observation{}, false
		}
		var balance struct {
			Result struct {
				Success bool `json:"result"`
			} `json:"result"`
			Values []string `json:"constant_result"`
		}
		query := map[string]any{"visible": true, "owner_address": net.Caller, "contract_address": net.Token, "function_selector": "balanceOf(address)", "parameter": param}
		if !n.post(ctx, c, "/walletsolidity/triggerconstantcontract", query, &balance) || !balance.Result.Success || len(balance.Values) != 1 || balance.Values[0] != strings.Repeat("0", 64) {
			return observation{}, false
		}
		if !n.post(ctx, c, solid, empty, &after) || !after.fresh() {
			return observation{}, false
		}
		if _, ok := agree(before, after); !ok || after.tip().Height < before.tip().Height {
			return observation{}, false
		}
		if before.ID != after.ID {
			continue
		}
		if !n.post(ctx, c, "/wallet/getnowblock", empty, &head) || !head.fresh() {
			return observation{}, false
		}
		a, h := after.tip(), head.tip()
		if h.Height < a.Height || h.Time.Before(a.Time) {
			return observation{}, false
		}
		if h.Height-a.Height <= 1 {
			if _, ok := agree(after, head); !ok {
				return observation{}, false
			}
		}
		return observation{after, head}, true
	}
	return observation{}, false
}

// Inspect requires both nodes to report a missing account, zero token balance,
// stable finalized state and matching or adjacent tips. It never signs a transaction.
func (net Network) Inspect(ctx context.Context, pool, address string) (Checkpoint, error) {
	raw, ok := tron.Payload(address)
	_, token := tron.Payload(net.Token)
	_, caller := tron.Payload(net.Caller)
	if !ok || !token || !caller || pool != net.Pool || !hashPattern.MatchString(net.Genesis) {
		return Checkpoint{}, ErrUnsafe
	}
	var hosts [2]string
	for i, n := range net.Nodes {
		u, err := url.Parse(n.URL)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return Checkpoint{}, ErrUnsafe
		}
		hosts[i] = strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	}
	if hosts[0] == hosts[1] {
		return Checkpoint{}, ErrUnsafe
	}
	client := http.Client{}
	if net.Client != nil {
		client = *net.Client
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Jar = nil
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var result [2]observation
	var good [2]bool
	for i, n := range net.Nodes {
		wg.Go(func() { result[i], good[i] = net.observe(ctx, &client, n, address, fmt.Sprintf("%064x", raw)) })
	}
	wg.Wait()
	if !good[0] || !good[1] {
		return Checkpoint{}, ErrUnsafe
	}
	_, solid := agree(result[0].solid, result[1].solid)
	tip, live := agree(result[0].head, result[1].head)
	if !solid || !live {
		return Checkpoint{}, ErrUnsafe
	}
	return tip, nil
}

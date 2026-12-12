package engine

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/teotells/AddrLoom-wallet-engine"
	"github.com/teotells/AddrLoom-wallet-engine/internal/tron"
)

type endpoint func(*http.Request) (any, error)

func body(r *http.Request, v any) error {
	typ, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if e != nil || typ != "application/json" {
		return invalid
	}
	raw, e := io.ReadAll(r.Body)
	if e != nil {
		return invalid
	}
	fields := json.NewDecoder(bytes.NewReader(raw))
	if tok, e := fields.Token(); e != nil || tok != json.Delim('{') {
		return invalid
	}
	seen := map[string]bool{}
	for fields.More() {
		tok, e := fields.Token()
		name, ok := tok.(string)
		name = strings.ToLower(name)
		if e != nil || !ok || seen[name] {
			return invalid
		}
		seen[name] = true
		var value string
		if fields.Decode(&value) != nil || value == "" {
			return invalid
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
		return invalid
	}
	return nil
}

var idPattern = regexp.MustCompile(`^[a-f0-9]{8}(-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	slots := make(chan struct{}, 32)
	route := func(path, key string, fn endpoint) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Wallet-Mode", s.Mode)
			if key != "" && (len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1) {
				w.WriteHeader(401)
				return
			}
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			default:
				w.WriteHeader(429)
				return
			}
			if id := r.PathValue("id"); id != "" && !idPattern.MatchString(id) {
				w.WriteHeader(400)
				return
			}
			if owner := r.PathValue("owner"); owner != "" && !tron.ID.MatchString(owner) {
				w.WriteHeader(400)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			r.Body = http.MaxBytesReader(w, r.Body, 8192)
			v, e := fn(r.WithContext(ctx))
			if e != nil {
				code, msg := 503, "unavailable"
				switch {
				case errors.Is(e, invalid), errors.Is(e, addrloom.ErrInput):
					code, msg = 400, "invalid_input"
				case errors.Is(e, pgx.ErrNoRows), errors.Is(e, addrloom.ErrUnknown):
					code, msg = 404, "not_found"
				case errors.Is(e, insufficient):
					code, msg = 409, "insufficient_balance"
				case errors.Is(e, conflict), errors.Is(e, addrloom.ErrStale), errors.Is(e, addrloom.ErrConflict):
					code, msg = 409, "conflict"
				case errors.Is(e, addrloom.ErrEmpty):
					msg = "empty_pool"
				case errors.Is(e, addrloom.ErrPaused):
					msg = "paused"
				}
				w.WriteHeader(code)
				v = map[string]string{"error": msg}
			}
			json.NewEncoder(w).Encode(v)
		})
	}
	route("GET /health", "", func(r *http.Request) (any, error) {
		return map[string]string{"mode": s.Mode}, s.DB.Ping(r.Context())
	})
	route("GET /ready", "", func(r *http.Request) (any, error) {
		var ready bool
		e := s.DB.QueryRow(r.Context(), `SELECT NOT paused
 AND ($1='observe' OR EXISTS(SELECT FROM loom.health WHERE stage='work' AND success>now()-interval '90 seconds' AND failure IS NULL))
 AND ($1='demo' OR (b.stamp>now()-interval '2 minutes'
 AND EXISTS(SELECT FROM loom.health WHERE stage='scan' AND success>now()-interval '90 seconds' AND failure IS NULL)
 AND (SELECT state='healthy' FROM loom.coverage)))
 FROM loom.chain c JOIN addrloom.pools p ON c.pool=p.name JOIN loom.blocks b ON b.height=c.height`, s.Mode).Scan(&ready)
		if e == nil && !ready {
			e = unsafe
		}
		return map[string]string{"mode": s.Mode}, e
	})
	route("GET /v1/status", s.OpsKey, func(r *http.Request) (any, error) {
		var out json.RawMessage
		err := s.DB.QueryRow(r.Context(), `SELECT jsonb_build_object('mode',$1::text,'height',c.height,'last_block',b.stamp,'paused',p.paused,
    'free',(SELECT count(*) FROM addrloom.slots WHERE pool=c.pool AND state='free'),
    'coverage',(SELECT state FROM loom.coverage),
 'reconcile_started',(SELECT started FROM loom.fence),
 'unknown_broadcasts',(SELECT count(DISTINCT b.operation) FROM loom.broadcasts b JOIN loom.operations o ON b.operation=o.id AND b.txid=o.txid WHERE o.state='submitted' AND (b.outcome IS NULL OR b.outcome='unknown')),
 'work_errors',(SELECT count(*) FROM loom.work_results w JOIN loom.operations o ON o.id=w.operation WHERE w.error_code IS NOT NULL AND o.state IN ('submitted','resources','ready','review')),
 'oldest_withdrawal_seconds',(SELECT extract(epoch from now()-min(created))::bigint FROM loom.operations WHERE kind='withdraw' AND state IN ('review','ready','resources','signing','submitted')),
 'workers',(SELECT jsonb_object_agg(stage,to_jsonb(h)-'stage') FROM loom.health h),
 'quarantined',(SELECT count(*) FROM loom.quarantine),
 'oversize',(SELECT count(*) FROM loom.oversize WHERE txid||'.'||log_index NOT IN (SELECT reference FROM loom.returns)),
 'unmatched_outflows',(SELECT count(*) FROM loom.outflows WHERE txid NOT IN (SELECT txid FROM loom.returns)),
 'failed_sweeps',(SELECT count(*) FROM loom.operations WHERE kind='sweep' AND state='failed'),
 'unswept',(SELECT coalesce(sum(amount),0)::text FROM loom.operations WHERE kind='sweep' AND state<>'confirmed'),
 'oldest_pending_seconds',(SELECT extract(epoch from now()-min(created))::bigint FROM loom.operations WHERE (kind<>'deposit' OR reference NOT IN (SELECT reference FROM loom.returns)) AND state NOT IN ('confirmed','credited','rejected') AND (state<>'failed' OR kind='sweep')),
 'pending',(SELECT jsonb_object_agg(state,n) FROM (SELECT state,count(*) n FROM loom.operations WHERE (kind<>'deposit' OR reference NOT IN (SELECT reference FROM loom.returns)) AND state NOT IN ('confirmed','credited','failed','rejected') GROUP BY state) q))
    FROM loom.chain c JOIN addrloom.pools p ON p.name=c.pool JOIN loom.blocks b ON b.height=c.height`, s.Mode).Scan(&out)
		return out, err
	})
	route("PUT /v1/wallets/{owner}", s.AppKey, func(r *http.Request) (any, error) {
		a, e := addrloom.GetOrCreate(r.Context(), s.DB, s.Network.Pool, r.PathValue("owner"), s.inspect)
		if e == nil {
			e = s.checkWallet(r.Context(), a.Owner, a.Address)
		}
		return a, e
	})
	route("GET /v1/wallets/{owner}", s.AppKey, func(r *http.Request) (any, error) {
		var b struct{ Address, Available, Reserved string }
		err := s.DB.QueryRow(r.Context(), `SELECT address,
   coalesce((SELECT units::text FROM loom.balances WHERE account='available/'||$2),'0'),
   coalesce((SELECT units::text FROM loom.balances WHERE account='reserved/'||$2),'0')
   FROM addrloom.slots JOIN addrloom.pools ON pool=name WHERE pool=$1 AND owner_id=$2 AND state='current' AND NOT paused`, s.Network.Pool, r.PathValue("owner")).Scan(&b.Address, &b.Available, &b.Reserved)
		if err == nil {
			err = s.checkWallet(r.Context(), r.PathValue("owner"), b.Address)
		}
		return b, err
	})
	route("POST /v1/wallets/{owner}/rotate", s.OpsKey, func(r *http.Request) (any, error) {
		var x struct{ Expected, Reason, Actor, Target string }
		if body(r, &x) != nil || x.Expected == "" {
			return nil, invalid
		}
		a, e := addrloom.Issue(r.Context(), s.DB, addrloom.Request{Pool: s.Network.Pool, Owner: r.PathValue("owner"), ID: requestKey(r), Expected: x.Expected, Reason: x.Reason, Actor: x.Actor, Target: x.Target}, s.inspect)
		if e == nil && a.Current {
			e = s.checkWallet(r.Context(), a.Owner, a.Address)
		}
		return a, e
	})
	route("GET /v1/operations/{id}", s.AppKey, func(r *http.Request) (any, error) {
		return read(s.DB.QueryRow(r.Context(), "SELECT "+columns+" FROM loom.operations WHERE id=$1", r.PathValue("id")))
	})
	route("GET /v1/events", s.AppKey, func(r *http.Request) (any, error) {
		cursor := r.URL.Query().Get("after")
		if cursor == "" {
			cursor = "0"
		}
		n, e := strconv.ParseInt(cursor, 10, 64)
		if e != nil || n < 0 {
			return nil, invalid
		}
		rows, e := s.DB.Query(r.Context(), "SELECT seq::text,operation::text,state,at FROM loom.events WHERE seq>$1 ORDER BY seq LIMIT 100", n)
		if e != nil {
			return nil, e
		}
		type event struct {
			Seq, ID, State string
			At             time.Time
		}
		return pgx.CollectRows(rows, pgx.RowToStructByPos[event])
	})
	if s.Mode == "observe" {
		return mux
	}
	route("POST /v1/withdrawals", s.AppKey, func(r *http.Request) (any, error) {
		var x struct {
			Owner, Destination string
			Amount             int64 `json:",string"`
		}
		if body(r, &x) != nil {
			return nil, invalid
		}
		return s.send(r.Context(), "withdraw", x.Owner, requestKey(r), x.Destination, x.Amount)
	})
	route("POST /v1/treasury", s.OpsKey, func(r *http.Request) (any, error) {
		var x struct {
			Kind   string
			Amount int64 `json:",string"`
		}
		if body(r, &x) != nil || x.Kind != "cold" && x.Kind != "refill" {
			return nil, invalid
		}
		return s.send(r.Context(), x.Kind, "treasury", requestKey(r), "", x.Amount)
	})
	if s.RiskURL == "" {
		route("POST /v1/operations/{id}/review", s.OpsKey, func(r *http.Request) (any, error) {
			var x struct{ Decision, Evidence string }
			if body(r, &x) != nil {
				return nil, invalid
			}
			return s.decide(r.Context(), r.PathValue("id"), x.Decision, x.Evidence, false)
		})
	}
	if s.Mode == "demo" {
		route("POST /v1/demo/deposits", s.OpsKey, func(r *http.Request) (any, error) {
			var x struct {
				Owner  string
				Amount int64 `json:",string"`
			}
			if body(r, &x) != nil {
				return nil, invalid
			}
			return s.simulate(r.Context(), x.Owner, requestKey(r), x.Amount)
		})
	} else {
		route("POST /v1/operations/{id}/retry", s.OpsKey, func(r *http.Request) (any, error) {
			var x struct{ Expected, Evidence string }
			if body(r, &x) != nil {
				return nil, invalid
			}
			return struct{}{}, s.retrySweep(r.Context(), r.PathValue("id"), x.Expected, x.Evidence)
		})
		route("POST /v1/operations/{id}/renew", s.OpsKey, func(r *http.Request) (any, error) {
			var x struct{ Expected, Evidence string }
			if body(r, &x) != nil {
				return nil, invalid
			}
			return struct{}{}, s.renew(r.Context(), r.PathValue("id"), x.Expected, x.Evidence)
		})
		route("GET /v1/operations/{id}/plan", s.OpsKey, func(r *http.Request) (any, error) {
			var p Plan
			e := s.DB.QueryRow(r.Context(), "SELECT plan FROM loom.operations WHERE id=$1 AND state='signing'", r.PathValue("id")).Scan(&p)
			return p, e
		})
		route("POST /v1/operations/{id}/signature", s.OpsKey, func(r *http.Request) (any, error) {
			var x struct{ Signature string }
			if body(r, &x) != nil {
				return nil, invalid
			}
			return struct{}{}, s.submit(r.Context(), r.PathValue("id"), x.Signature)
		})
	}
	return mux
}

func requestKey(r *http.Request) string {
	if len(r.Header.Values("Idempotency-Key")) != 1 {
		return ""
	}
	return r.Header.Get("Idempotency-Key")
}

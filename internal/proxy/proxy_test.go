package proxy

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/facundogirardi/strangler-proxy/internal/config"
	"github.com/facundogirardi/strangler-proxy/internal/stats"
)

type backend struct {
	*httptest.Server
	mu    sync.Mutex
	calls int
}

func newBackend(t *testing.T, h http.HandlerFunc) *backend {
	b := &backend{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.calls++
		b.mu.Unlock()
		h(w, r)
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *backend) n() int { b.mu.Lock(); defer b.mu.Unlock(); return b.calls }

func setup(t *testing.T, routes string, legacy, modern http.HandlerFunc) (*Proxy, *stats.Registry, *backend, *backend) {
	t.Helper()
	l, m := newBackend(t, legacy), newBackend(t, modern)
	cfg, err := config.Parse([]byte(fmt.Sprintf("legacy: %s\nmodern: %s\nroutes:\n%s", l.URL, m.URL, routes)))
	if err != nil {
		t.Fatal(err)
	}
	reg := stats.New(10)
	return New(cfg, reg, slog.New(slog.NewTextHandler(io.Discard, nil))), reg, l, m
}

func text(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, s)
	}
}

func do(p http.Handler, method, path string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(`{"x":1}`))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

func TestModosBasicos(t *testing.T) {
	p, _, l, m := setup(t, "  - {name: nuevo, prefix: /n, mode: modern}\n", text(`"L"`), text(`"M"`))
	if r := do(p, "GET", "/n/1"); r.Body.String() != `"M"` || r.Header().Get(HeaderServedBy) != "modern" || r.Header().Get(HeaderRoute) != "nuevo" {
		t.Errorf("modern: %q %v", r.Body, r.Header())
	}
	if r := do(p, "GET", "/otra"); r.Body.String() != `"L"` || r.Header().Get(HeaderRoute) != DefaultRoute {
		t.Errorf("default: %q", r.Body)
	}
	if l.n() != 1 || m.n() != 1 {
		t.Errorf("llamadas legacy=%d modern=%d", l.n(), m.n())
	}
}

func TestShadow(t *testing.T) {
	p, reg, _, m := setup(t, "  - {name: s, prefix: /s, mode: shadow, compare: {ignore: [$.ts]}}\n",
		func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"saldo":10.50,"ts":"a"}`) },
		func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "7") {
				io.WriteString(w, `{"saldo":10.51,"ts":"b"}`)
				return
			}
			io.WriteString(w, `{"saldo":10.5,"ts":"b"}`)
		})
	var wg sync.WaitGroup
	p.shadowDone = wg.Done
	wg.Add(3)
	for _, path := range []string{"/s/1", "/s/2", "/s/7"} {
		if r := do(p, "GET", path); r.Header().Get(HeaderServedBy) != "legacy" || !strings.Contains(r.Body.String(), "10.50") {
			t.Fatalf("shadow debe responder legacy: %q", r.Body)
		}
	}
	wg.Wait()
	// Una escritura no se duplica al sistema nuevo.
	before := m.n()
	do(p, "POST", "/s/1")
	if m.n() != before {
		t.Error("un POST en shadow no debe llegar al sistema nuevo")
	}
	snap := reg.Snapshot()
	rs := snap.Routes[0]
	if rs.Shadow[stats.Match] != 2 || rs.Shadow[stats.Mismatch] != 1 {
		t.Fatalf("shadow: %+v", rs.Shadow)
	}
	if len(snap.Recent) != 1 || snap.Recent[0].Path != "/s/7" || snap.Recent[0].Differences[0].Path != "$.saldo" {
		t.Errorf("diferencias: %+v", snap.Recent)
	}
}

func TestShadowStatusDistinto(t *testing.T) {
	p, reg, _, _ := setup(t, "  - {name: s, prefix: /, mode: shadow}\n", text(`{}`),
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500); io.WriteString(w, `{}`) })
	var wg sync.WaitGroup
	wg.Add(1)
	p.shadowDone = wg.Done
	do(p, "GET", "/")
	wg.Wait()
	if ev := reg.Snapshot().Recent; len(ev) != 1 || ev[0].Differences[0].Path != "status" {
		t.Errorf("%+v", ev)
	}
}

func TestCanarySticky(t *testing.T) {
	p, _, _, _ := setup(t, "  - {name: c, prefix: /, mode: canary, canary_percent: 30, sticky_header: X-Cliente}\n", text(`"L"`), text(`"M"`))
	modern := 0
	for i := 0; i < 1000; i++ {
		id := fmt.Sprint(i)
		first := do(p, "GET", "/x", "X-Cliente", id).Header().Get(HeaderServedBy)
		if again := do(p, "GET", "/x", "X-Cliente", id).Header().Get(HeaderServedBy); again != first {
			t.Fatalf("cliente %s cambió de destino", id)
		}
		if first == "modern" {
			modern++
		}
	}
	if modern < 230 || modern > 370 {
		t.Errorf("con 30%% esperaba ~300 de 1000 al nuevo, fueron %d", modern)
	}
}

func TestFallback(t *testing.T) {
	p, reg, l, _ := setup(t, "  - {name: f, prefix: /, mode: modern, fallback: true}\n", text(`"L"`),
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })
	if r := do(p, "GET", "/x"); r.Body.String() != `"L"` || r.Header().Get(HeaderServedBy) != "legacy" {
		t.Errorf("GET debería resolverse con legacy: %d %q", r.Code, r.Body)
	}
	if r := do(p, "POST", "/x"); r.Code != 503 {
		t.Errorf("POST no se reintenta: %d", r.Code)
	}
	if l.n() != 1 || reg.Snapshot().Routes[0].Fallbacks != 1 {
		t.Errorf("fallbacks")
	}
}

func TestBackendCaido(t *testing.T) {
	p, _, l, _ := setup(t, "", text(`"L"`), text(`"M"`))
	l.Close()
	if r := do(p, "GET", "/"); r.Code != http.StatusBadGateway {
		t.Errorf("esperaba 502, fue %d", r.Code)
	}
}

func TestQueryYHeaders(t *testing.T) {
	p, _, _, _ := setup(t, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Eco", r.URL.RawQuery+"|"+r.Header.Get("X-Pedido")+"|"+r.Header.Get("X-Forwarded-For"))
	}, text(""))
	r := do(p, "GET", "/a?b=1", "X-Pedido", "p1")
	if got := r.Header().Get("X-Eco"); got != "b=1|p1|192.0.2.1" {
		t.Errorf("eco: %q", got)
	}
}

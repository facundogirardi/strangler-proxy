package admin

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/facundogirardi/strangler-proxy/internal/config"
	"github.com/facundogirardi/strangler-proxy/internal/demo"
	"github.com/facundogirardi/strangler-proxy/internal/proxy"
	"github.com/facundogirardi/strangler-proxy/internal/stats"
)

func server(t *testing.T, opt Options) *httptest.Server {
	b, err := demo.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	cfg, err := config.Parse([]byte(b.YAML()))
	if err != nil {
		t.Fatal(err)
	}
	reg := stats.New(20)
	p := proxy.New(cfg, reg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	var srv *httptest.Server
	opt.Simulate = func(ctx context.Context, n int) (int, int) { return demo.Simulate(ctx, srv.URL, n) }
	srv = httptest.NewServer(Handler(p, reg, opt))
	t.Cleanup(srv.Close)
	return srv
}

func TestDemoCompleta(t *testing.T) {
	srv := server(t, Options{Demo: true, Version: "test"})
	r, err := http.Post(srv.URL+Prefix+"api/simulate?n=150", "", nil)
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("simulate: %v %v", r.Status, err)
	}
	r.Body.Close()
	var st stateResponse
	r, _ = http.Get(srv.URL + Prefix + "api/state")
	_ = json.NewDecoder(r.Body).Decode(&st)
	r.Body.Close()
	if st.Stats.Total < 150 || len(st.Routes) != 4 {
		t.Fatalf("estado: total=%d rutas=%d", st.Stats.Total, len(st.Routes))
	}
	r, _ = http.Get(srv.URL + Prefix + "metrics")
	b, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(b), `strangler_requests_total{route="saldos",target="legacy"}`) {
		t.Errorf("métricas:\n%s", b)
	}
	// Cambio de modo en caliente.
	req, _ := http.NewRequest("PUT", srv.URL+Prefix+"api/routes/saldos", strings.NewReader(`{"mode":"modern"}`))
	r, _ = http.DefaultClient.Do(req)
	r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatalf("PUT: %d", r.StatusCode)
	}
	r, _ = http.Get(srv.URL + "/api/cuentas/1/saldo")
	r.Body.Close()
	if r.Header.Get(proxy.HeaderServedBy) != "modern" {
		t.Error("después del PUT debería atender el nuevo")
	}
	// La raíz en demo lleva al dashboard.
	r, _ = http.Get(srv.URL + "/")
	b, _ = io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(b), "strangler-proxy") {
		t.Error("la raíz debería mostrar el dashboard")
	}
}

func TestToken(t *testing.T) {
	srv := server(t, Options{Token: "secreto"})
	put := func(auth string) int {
		req, _ := http.NewRequest("PUT", srv.URL+Prefix+"api/routes/saldos", strings.NewReader(`{"mode":"legacy"}`))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		r, _ := http.DefaultClient.Do(req)
		r.Body.Close()
		return r.StatusCode
	}
	if put("") != 403 || put("otro") != 403 || put("secreto") != 200 {
		t.Error("el token debería ser obligatorio")
	}
	r, _ := http.Post(srv.URL+Prefix+"api/simulate", "", nil)
	r.Body.Close()
	if r.StatusCode != 404 {
		t.Error("simulate solo en demo")
	}
}

func TestRecommend(t *testing.T) {
	if !strings.Contains(Recommend(config.ModeShadow, stats.RouteSummary{Shadow: map[string]int64{"match": 300}, MatchRate: 100}), "lista para canary") {
		t.Error("shadow al 100%")
	}
	if !strings.Contains(Recommend(config.ModeShadow, stats.RouteSummary{Shadow: map[string]int64{"match": 250, "mismatch": 50}, MatchRate: 83}), "revisá") {
		t.Error("shadow con diferencias")
	}
	rs := stats.RouteSummary{Targets: map[string]stats.TargetSummary{"modern": {Requests: 500, Errors: 1}}}
	if !strings.Contains(Recommend(config.ModeCanary, rs), "lista para pasar a modern") {
		t.Error("canary sano")
	}
}

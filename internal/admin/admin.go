// Package admin expone el panel del proxy en /_strangler/: dashboard, estado, cambio de
// modo en caliente, métricas Prometheus y, en modo demo, un generador de tráfico.
package admin

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/facundogirardi/strangler-proxy/internal/config"
	"github.com/facundogirardi/strangler-proxy/internal/proxy"
	"github.com/facundogirardi/strangler-proxy/internal/stats"
)

// Prefix es donde se monta el panel.
const Prefix = "/_strangler/"

//go:embed dashboard.html
var dashboard []byte

// Umbrales para recomendar el próximo paso de una ruta.
const (
	MinSamples      = 200
	MinMatchRate    = 99.5
	MaxModernErrors = 1.0
)

// Options configura el panel.
type Options struct {
	Token    string // si no está vacío, se exige "Authorization: Bearer <token>" para cambiar rutas
	Demo     bool   // habilita /simulate y permite cambiar rutas sin token
	Simulate func(ctx context.Context, n int) (ok, failed int)
	Version  string
}

// Handler arma el mux completo: panel en /_strangler/ y proxy en todo lo demás.
func Handler(p *proxy.Proxy, reg *stats.Registry, opt Options) http.Handler {
	a := &admin{p: p, reg: reg, opt: opt}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+Prefix+"{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(dashboard)
	})
	mux.HandleFunc("GET "+Prefix+"health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, map[string]string{"status": "ok", "version": opt.Version})
	})
	mux.HandleFunc("GET "+Prefix+"metrics", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		reg.WritePrometheus(w)
	})
	mux.HandleFunc("GET "+Prefix+"api/state", a.state)
	mux.HandleFunc("PUT "+Prefix+"api/routes/{name}", a.setRoute)
	mux.HandleFunc("POST "+Prefix+"api/simulate", a.simulate)
	if opt.Demo {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, Prefix, http.StatusFound)
		})
	}
	mux.Handle("/", p)
	return mux
}

type admin struct {
	p   *proxy.Proxy
	reg *stats.Registry
	opt Options

	simMu   sync.Mutex
	simLast time.Time
}

// RouteState es la vista de una ruta para el panel.
type RouteState struct {
	Name           string   `json:"name"`
	Prefix         string   `json:"prefix"`
	Methods        []string `json:"methods,omitempty"`
	Mode           string   `json:"mode"`
	CanaryPercent  int      `json:"canary_percent"`
	Fallback       bool     `json:"fallback"`
	Recommendation string   `json:"recommendation"`
}

type stateResponse struct {
	Version  string         `json:"version"`
	Demo     bool           `json:"demo"`
	Editable bool           `json:"editable"`
	Default  string         `json:"default"`
	Routes   []RouteState   `json:"routes"`
	Stats    stats.Snapshot `json:"stats"`
}

func (a *admin) state(w http.ResponseWriter, _ *http.Request) {
	cfg := a.p.Config()
	snap := a.reg.Snapshot()
	byName := map[string]stats.RouteSummary{}
	for _, rs := range snap.Routes {
		byName[rs.Name] = rs
	}
	resp := stateResponse{Version: a.opt.Version, Demo: a.opt.Demo, Editable: a.opt.Demo || a.opt.Token != "", Default: cfg.Default, Stats: snap}
	for _, r := range cfg.Routes {
		mode, pct := r.State()
		resp.Routes = append(resp.Routes, RouteState{
			Name: r.Name, Prefix: r.Prefix, Methods: r.Methods, Mode: mode, CanaryPercent: pct, Fallback: r.Fallback,
			Recommendation: Recommend(mode, byName[r.Name]),
		})
	}
	writeJSON(w, 200, resp)
}

// Recommend sugiere el próximo paso de la migración de una ruta según sus métricas.
func Recommend(mode string, rs stats.RouteSummary) string {
	switch mode {
	case config.ModeLegacy:
		return "Pasala a shadow para empezar a comparar el sistema nuevo sin riesgo."
	case config.ModeShadow:
		var n int64
		for _, v := range rs.Shadow {
			n += v
		}
		switch {
		case n < MinSamples:
			return "Juntando muestras: " + strconv.FormatInt(n, 10) + " de " + strconv.Itoa(MinSamples) + " comparaciones."
		case rs.MatchRate >= MinMatchRate:
			return "Coincidencia " + pct(rs.MatchRate) + ": lista para canary."
		default:
			return "Coincidencia " + pct(rs.MatchRate) + " (mínimo " + pct(MinMatchRate) + "): revisá las diferencias antes de avanzar."
		}
	case config.ModeCanary:
		m := rs.Targets[stats.Modern]
		if m.Requests < MinSamples {
			return "Canary en curso: " + strconv.FormatInt(m.Requests, 10) + " de " + strconv.Itoa(MinSamples) + " pedidos al sistema nuevo."
		}
		errRate := float64(m.Errors) * 100 / float64(m.Requests)
		if errRate <= MaxModernErrors {
			return "Errores del nuevo " + pct(errRate) + ": lista para pasar a modern."
		}
		return "Errores del nuevo " + pct(errRate) + " (máximo " + pct(MaxModernErrors) + "): no avanzar."
	case config.ModeModern:
		return "Migrada. Cuando no queden consumidores del legacy, se puede apagar."
	}
	return ""
}

func pct(v float64) string { return strconv.FormatFloat(v, 'f', 1, 64) + "%" }

func (a *admin) authorized(r *http.Request) bool {
	if a.opt.Token != "" {
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		return subtle.ConstantTimeCompare([]byte(got), []byte(a.opt.Token)) == 1
	}
	return a.opt.Demo
}

func (a *admin) setRoute(w http.ResponseWriter, r *http.Request) {
	if !a.authorized(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "se requiere ADMIN_TOKEN"})
		return
	}
	var in struct {
		Mode          string `json:"mode"`
		CanaryPercent int    `json:"canary_percent"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "JSON inválido"})
		return
	}
	for _, rt := range a.p.Config().Routes {
		if rt.Name == r.PathValue("name") {
			if err := rt.SetMode(in.Mode, in.CanaryPercent); err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
			mode, p := rt.State()
			writeJSON(w, 200, map[string]any{"name": rt.Name, "mode": mode, "canary_percent": p})
			return
		}
	}
	writeJSON(w, 404, map[string]string{"error": "ruta inexistente"})
}

func (a *admin) simulate(w http.ResponseWriter, r *http.Request) {
	if !a.opt.Demo || a.opt.Simulate == nil {
		writeJSON(w, 404, map[string]string{"error": "solo disponible en modo demo"})
		return
	}
	a.simMu.Lock()
	if time.Since(a.simLast) < 2*time.Second {
		a.simMu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "esperá un par de segundos"})
		return
	}
	a.simLast = time.Now()
	a.simMu.Unlock()
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 || n > 200 {
		n = 100
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	ok, failed := a.opt.Simulate(ctx, n)
	writeJSON(w, 200, map[string]int{"sent": n, "ok": ok, "failed": failed})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

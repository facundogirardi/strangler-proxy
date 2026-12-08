// Package stats acumula métricas por ruta: tráfico por destino, latencias,
// resultados de la comparación shadow y las últimas diferencias encontradas.
package stats

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/facundogirardi/strangler-proxy/internal/diff"
)

// Destinos y resultados.
const (
	Legacy = "legacy"
	Modern = "modern"

	Match    = "match"
	Mismatch = "mismatch"
	Error    = "error"
)

const samples = 512 // latencias guardadas por ruta y destino

// Mismatch es una diferencia registrada en modo shadow.
type MismatchEvent struct {
	Time         time.Time         `json:"time"`
	Route        string            `json:"route"`
	Method       string            `json:"method"`
	Path         string            `json:"path"`
	LegacyStatus int               `json:"legacy_status"`
	ModernStatus int               `json:"modern_status"`
	Error        string            `json:"error,omitempty"`
	Differences  []diff.Difference `json:"differences,omitempty"`
}

type latencies struct {
	buf  [samples]time.Duration
	n    int
	next int
}

func (l *latencies) add(d time.Duration) {
	l.buf[l.next] = d
	l.next = (l.next + 1) % samples
	if l.n < samples {
		l.n++
	}
}

func (l *latencies) quantile(q float64) time.Duration {
	if l.n == 0 {
		return 0
	}
	s := append([]time.Duration(nil), l.buf[:l.n]...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[int(float64(l.n-1)*q)]
}

type routeStats struct {
	requests map[string]int64 // por destino
	errors   map[string]int64 // 5xx o error de transporte, por destino
	lat      map[string]*latencies
	shadow   map[string]int64 // match / mismatch / error
	fallback int64
}

// Registry es seguro para uso concurrente.
type Registry struct {
	mu      sync.Mutex
	routes  map[string]*routeStats
	recent  []MismatchEvent
	keep    int
	started time.Time
	total   int64
}

// New crea un registro que guarda las últimas keep diferencias.
func New(keep int) *Registry {
	return &Registry{routes: map[string]*routeStats{}, keep: keep, started: time.Now()}
}

func (r *Registry) route(name string) *routeStats {
	s := r.routes[name]
	if s == nil {
		s = &routeStats{requests: map[string]int64{}, errors: map[string]int64{}, lat: map[string]*latencies{}, shadow: map[string]int64{}}
		r.routes[name] = s
	}
	return s
}

// Request registra un pedido atendido por target.
func (r *Registry) Request(route, target string, status int, d time.Duration, failed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.route(route)
	s.requests[target]++
	if failed || status >= 500 {
		s.errors[target]++
	}
	l := s.lat[target]
	if l == nil {
		l = &latencies{}
		s.lat[target] = l
	}
	l.add(d)
	r.total++
}

// Shadow registra el resultado de una comparación. Con mismatch o error guarda el evento.
func (r *Registry) Shadow(result string, ev *MismatchEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.route(ev.Route).shadow[result]++
	if result == Match {
		return
	}
	r.recent = append(r.recent, *ev)
	if len(r.recent) > r.keep {
		r.recent = r.recent[len(r.recent)-r.keep:]
	}
}

// Fallback registra que un pedido al nuevo falló y se resolvió con legacy.
func (r *Registry) Fallback(route string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.route(route).fallback++
}

// TargetSummary resume un destino de una ruta.
type TargetSummary struct {
	Requests int64   `json:"requests"`
	Errors   int64   `json:"errors"`
	P50ms    float64 `json:"p50_ms"`
	P95ms    float64 `json:"p95_ms"`
}

// RouteSummary resume una ruta.
type RouteSummary struct {
	Name      string                   `json:"name"`
	Targets   map[string]TargetSummary `json:"targets"`
	Shadow    map[string]int64         `json:"shadow"`
	MatchRate float64                  `json:"match_rate"` // 0-100, -1 si no hubo comparaciones
	Fallbacks int64                    `json:"fallbacks"`
}

// Snapshot es una foto de todas las métricas.
type Snapshot struct {
	Uptime  string          `json:"uptime"`
	Total   int64           `json:"total"`
	Routes  []RouteSummary  `json:"routes"`
	Recent  []MismatchEvent `json:"recent_mismatches"`
	TakenAt time.Time       `json:"taken_at"`
}

// Snapshot devuelve una copia consistente de las métricas.
func (r *Registry) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := Snapshot{Uptime: time.Since(r.started).Round(time.Second).String(), Total: r.total, TakenAt: time.Now()}
	for name, s := range r.routes {
		rs := RouteSummary{Name: name, Targets: map[string]TargetSummary{}, Shadow: map[string]int64{}, MatchRate: -1, Fallbacks: s.fallback}
		for t, n := range s.requests {
			ts := TargetSummary{Requests: n, Errors: s.errors[t]}
			if l := s.lat[t]; l != nil {
				ts.P50ms = ms(l.quantile(0.5))
				ts.P95ms = ms(l.quantile(0.95))
			}
			rs.Targets[t] = ts
		}
		var compared int64
		for k, v := range s.shadow {
			rs.Shadow[k] = v
			compared += v
		}
		if compared > 0 {
			rs.MatchRate = float64(s.shadow[Match]) * 100 / float64(compared)
		}
		snap.Routes = append(snap.Routes, rs)
	}
	sort.Slice(snap.Routes, func(i, j int) bool { return snap.Routes[i].Name < snap.Routes[j].Name })
	for i := len(r.recent) - 1; i >= 0; i-- {
		snap.Recent = append(snap.Recent, r.recent[i])
	}
	return snap
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// WritePrometheus escribe las métricas en formato de texto de Prometheus.
func (r *Registry) WritePrometheus(w io.Writer) {
	snap := r.Snapshot()
	var b strings.Builder
	b.WriteString("# HELP strangler_requests_total Pedidos atendidos por ruta y destino.\n# TYPE strangler_requests_total counter\n")
	for _, rs := range snap.Routes {
		for t, ts := range rs.Targets {
			fmt.Fprintf(&b, "strangler_requests_total{route=%q,target=%q} %d\n", rs.Name, t, ts.Requests)
		}
	}
	b.WriteString("# HELP strangler_errors_total Respuestas 5xx o errores de transporte.\n# TYPE strangler_errors_total counter\n")
	for _, rs := range snap.Routes {
		for t, ts := range rs.Targets {
			fmt.Fprintf(&b, "strangler_errors_total{route=%q,target=%q} %d\n", rs.Name, t, ts.Errors)
		}
	}
	b.WriteString("# HELP strangler_latency_ms Latencia por cuantil (ventana de las últimas muestras).\n# TYPE strangler_latency_ms gauge\n")
	for _, rs := range snap.Routes {
		for t, ts := range rs.Targets {
			fmt.Fprintf(&b, "strangler_latency_ms{route=%q,target=%q,quantile=\"0.5\"} %g\n", rs.Name, t, ts.P50ms)
			fmt.Fprintf(&b, "strangler_latency_ms{route=%q,target=%q,quantile=\"0.95\"} %g\n", rs.Name, t, ts.P95ms)
		}
	}
	b.WriteString("# HELP strangler_shadow_total Comparaciones shadow por resultado.\n# TYPE strangler_shadow_total counter\n")
	for _, rs := range snap.Routes {
		for res, n := range rs.Shadow {
			fmt.Fprintf(&b, "strangler_shadow_total{route=%q,result=%q} %d\n", rs.Name, res, n)
		}
	}
	b.WriteString("# HELP strangler_fallback_total Pedidos al sistema nuevo resueltos por legacy tras un error.\n# TYPE strangler_fallback_total counter\n")
	for _, rs := range snap.Routes {
		fmt.Fprintf(&b, "strangler_fallback_total{route=%q} %d\n", rs.Name, rs.Fallbacks)
	}
	_, _ = io.WriteString(w, b.String())
}

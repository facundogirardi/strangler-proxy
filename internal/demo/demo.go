// Package demo levanta dos backends de ejemplo para ver el proxy funcionando:
// un "core bancario legacy" (lento, respuestas tipo CICS) y un microservicio nuevo
// (rápido, con un bug de redondeo a propósito que el modo shadow debe detectar).
package demo

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Config es la configuración YAML de la demo. %s se reemplaza por las URLs de los backends.
const Config = `# Demo: migración de un core bancario a microservicios.
legacy: %s
modern: %s
default: legacy
timeout: 5s
shadow_timeout: 3s
routes:
  # Consulta de saldos: el nuevo servicio corre en sombra; se compara cada respuesta.
  - name: saldos
    prefix: /api/cuentas/
    methods: [GET]
    mode: shadow
    compare:
      ignore: [$.consultado, $.origen]
  # Clientes: 30%% del tráfico ya va al nuevo, siempre el mismo cliente al mismo lado.
  - name: clientes
    prefix: /api/clientes/
    mode: canary
    canary_percent: 30
    sticky_header: X-Cliente-Id
    fallback: true
  # Tasas: ruta ya migrada por completo.
  - name: tasas
    prefix: /api/tasas
    mode: modern
    fallback: true
  # Transferencias: escrituras, todavía en el legacy.
  - name: transferencias
    prefix: /api/transferencias
    methods: [POST]
    mode: legacy
`

// Backends son los dos servidores de la demo.
type Backends struct {
	LegacyURL, ModernURL string
	servers              []*http.Server
}

// Start levanta los backends en puertos libres de localhost.
func Start() (*Backends, error) {
	b := &Backends{}
	for _, h := range []http.Handler{Legacy(), Modern()} {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			b.Close()
			return nil, err
		}
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = srv.Serve(ln) }()
		b.servers = append(b.servers, srv)
		u := "http://" + ln.Addr().String()
		if b.LegacyURL == "" {
			b.LegacyURL = u
		} else {
			b.ModernURL = u
		}
	}
	return b, nil
}

// YAML devuelve la configuración de la demo apuntando a estos backends.
func (b *Backends) YAML() string { return fmt.Sprintf(Config, b.LegacyURL, b.ModernURL) }

// Close apaga los backends.
func (b *Backends) Close() {
	for _, s := range b.servers {
		_ = s.Close()
	}
}

// saldo calcula un saldo determinístico en centavos a partir del número de cuenta.
func saldo(cuenta string) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(cuenta))
	return int64(h.Sum32()%50_000_000) + 1_000
}

func money(cents int64) json.Number {
	return json.Number(fmt.Sprintf("%d.%02d", cents/100, cents%100))
}

var nombres = []string{"GOMEZ MARIA", "PEREZ JUAN", "FERNANDEZ LUCIA", "LOPEZ DIEGO", "MARTINEZ SOFIA", "GARCIA PABLO", "RODRIGUEZ ANA", "SOSA MARTIN"}

func cliente(id string) map[string]any {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	n := h.Sum32()
	seg := []string{"individuos", "pyme", "premium"}[n%3]
	return map[string]any{
		"id": id, "nombre": nombres[n%uint32(len(nombres))], "segmento": seg,
		"cuentas": []string{fmt.Sprintf("4000%08d", n%100_000_000), fmt.Sprintf("4100%08d", (n/7)%100_000_000)},
	}
}

var tasas = map[string]any{"plazo_fijo_30d": json.Number("32.50"), "plazo_fijo_90d": json.Number("33.75"), "caja_ahorro": json.Number("0.00"), "moneda": "ARS"}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func sleep(min, max time.Duration) {
	time.Sleep(min + time.Duration(rand.Int64N(int64(max-min))))
}

func cuentaDe(path string) (string, bool) {
	// /api/cuentas/{nro}/saldo
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 4 || parts[3] != "saldo" || parts[2] == "" {
		return "", false
	}
	return parts[2], true
}

// Legacy es el core bancario: lento y estable.
func Legacy() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cuentas/", func(w http.ResponseWriter, r *http.Request) {
		sleep(60*time.Millisecond, 180*time.Millisecond) // transacción CICS + DB2
		c, ok := cuentaDe(r.URL.Path)
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "cuenta inexistente"})
			return
		}
		writeJSON(w, 200, map[string]any{"cuenta": c, "saldo": money(saldo(c)), "moneda": "ARS", "consultado": time.Now().Format(time.RFC3339Nano), "origen": "CICS/CTA0"})
	})
	mux.HandleFunc("GET /api/clientes/{id}", func(w http.ResponseWriter, r *http.Request) {
		sleep(50*time.Millisecond, 150*time.Millisecond)
		writeJSON(w, 200, cliente(r.PathValue("id")))
	})
	mux.HandleFunc("GET /api/tasas", func(w http.ResponseWriter, _ *http.Request) {
		sleep(40*time.Millisecond, 120*time.Millisecond)
		writeJSON(w, 200, tasas)
	})
	var mu sync.Mutex
	nro := 1000
	mux.HandleFunc("POST /api/transferencias", func(w http.ResponseWriter, r *http.Request) {
		sleep(100*time.Millisecond, 250*time.Millisecond)
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "JSON inválido"})
			return
		}
		mu.Lock()
		nro++
		n := nro
		mu.Unlock()
		writeJSON(w, 201, map[string]any{"transferencia": n, "estado": "ACEPTADA"})
	})
	return mux
}

// Modern es el microservicio nuevo: rápido, con dos defectos a propósito.
//   - Cuentas terminadas en 7: el interés del día se redondea mal y el saldo da un centavo más.
//   - 2% de los pedidos de clientes devuelven 503 (para ver el fallback a legacy).
func Modern() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/cuentas/", func(w http.ResponseWriter, r *http.Request) {
		sleep(5*time.Millisecond, 25*time.Millisecond)
		c, ok := cuentaDe(r.URL.Path)
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "cuenta inexistente"})
			return
		}
		s := saldo(c)
		if strings.HasSuffix(c, "7") {
			s++ // bug: redondeo del devengamiento con float64
		}
		writeJSON(w, 200, map[string]any{"cuenta": c, "saldo": money(s), "moneda": "ARS", "consultado": time.Now().UTC().Format(time.RFC3339Nano), "origen": "cuentas-svc"})
	})
	mux.HandleFunc("GET /api/clientes/{id}", func(w http.ResponseWriter, r *http.Request) {
		sleep(4*time.Millisecond, 20*time.Millisecond)
		if rand.IntN(100) < 2 {
			writeJSON(w, 503, map[string]string{"error": "pool de conexiones agotado"})
			return
		}
		writeJSON(w, 200, cliente(r.PathValue("id")))
	})
	mux.HandleFunc("GET /api/tasas", func(w http.ResponseWriter, _ *http.Request) {
		sleep(3*time.Millisecond, 12*time.Millisecond)
		writeJSON(w, 200, tasas)
	})
	return mux
}

// Simulate envía n pedidos variados al proxy en base, con algo de concurrencia.
func Simulate(ctx context.Context, base string, n int) (ok int, failed int) {
	client := &http.Client{Timeout: 10 * time.Second}
	var mu sync.Mutex
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			req := randomRequest(ctx, base)
			resp, err := client.Do(req)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failed++
				return
			}
			resp.Body.Close()
			if resp.StatusCode < 500 {
				ok++
			} else {
				failed++
			}
		}()
	}
	wg.Wait()
	return ok, failed
}

func randomRequest(ctx context.Context, base string) *http.Request {
	var req *http.Request
	switch x := rand.IntN(100); {
	case x < 50:
		req, _ = http.NewRequestWithContext(ctx, "GET", fmt.Sprintf("%s/api/cuentas/4000%06d/saldo", base, rand.IntN(1_000_000)), nil)
	case x < 80:
		id := fmt.Sprintf("%d", 20_000_000+rand.IntN(500))
		req, _ = http.NewRequestWithContext(ctx, "GET", base+"/api/clientes/"+id, nil)
		req.Header.Set("X-Cliente-Id", id)
	case x < 92:
		req, _ = http.NewRequestWithContext(ctx, "GET", base+"/api/tasas", nil)
	default:
		body := fmt.Sprintf(`{"origen":"4000%06d","destino":"4100%06d","importe":"%d.00"}`, rand.IntN(1e6), rand.IntN(1e6), 100+rand.IntN(5000))
		req, _ = http.NewRequestWithContext(ctx, "POST", base+"/api/transferencias", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// Package proxy implementa el patrón Strangler Fig: decide por ruta si un pedido lo
// atiende el sistema legacy, el nuevo, ambos (shadow) o un porcentaje de cada uno (canary).
package proxy

import (
	"bytes"
	"context"
	"errors"
	"hash/fnv"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/facundogirardi/strangler-proxy/internal/config"
	"github.com/facundogirardi/strangler-proxy/internal/diff"
	"github.com/facundogirardi/strangler-proxy/internal/stats"
)

// DefaultRoute es el nombre con el que se registran los pedidos que no matchean ninguna ruta.
const DefaultRoute = "(default)"

// Cabeceras que agrega el proxy a la respuesta.
const (
	HeaderServedBy = "X-Served-By"
	HeaderRoute    = "X-Strangler-Route"
)

var hopByHop = []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// Proxy es un http.Handler.
type Proxy struct {
	cfg    *config.Config
	legacy *url.URL
	modern *url.URL
	client *http.Client
	stats  *stats.Registry
	log    *slog.Logger
	// shadowDone, si no es nil, se llama al terminar cada comparación (para tests).
	shadowDone func()
}

// New crea el proxy. cfg debe estar validada.
func New(cfg *config.Config, reg *stats.Registry, log *slog.Logger) *Proxy {
	l, _ := url.Parse(cfg.Legacy)
	m, _ := url.Parse(cfg.Modern)
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 64
	return &Proxy{cfg: cfg, legacy: l, modern: m, stats: reg, log: log,
		client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// Config devuelve la configuración en uso.
func (p *Proxy) Config() *config.Config { return p.cfg }

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, p.cfg.MaxBody))
	if err != nil {
		http.Error(w, "cuerpo demasiado grande", http.StatusRequestEntityTooLarge)
		return
	}
	route := p.cfg.Find(r.Method, r.URL.Path)
	name, mode, percent := DefaultRoute, p.cfg.Default, 0
	if route != nil {
		name = route.Name
		mode, percent = route.State()
	}
	w.Header().Set(HeaderRoute, name)

	switch mode {
	case config.ModeModern:
		p.serveWithFallback(w, r, body, route, name, stats.Modern)
	case config.ModeCanary:
		target := stats.Legacy
		if bucket(name, stickyKey(r, route)) < percent {
			target = stats.Modern
		}
		p.serveWithFallback(w, r, body, route, name, target)
	case config.ModeShadow:
		if safe(r.Method) {
			p.serveShadow(w, r, body, route, name)
			return
		}
		// Las escrituras no se duplican: generarían efectos dobles en el sistema nuevo.
		p.serve(w, r, body, name, stats.Legacy)
	default:
		p.serve(w, r, body, name, stats.Legacy)
	}
}

// serve reenvía a un destino y copia la respuesta.
func (p *Proxy) serve(w http.ResponseWriter, r *http.Request, body []byte, name, target string) {
	resp, d, err := p.send(r.Context(), r, body, target)
	p.stats.Request(name, target, status(resp), d, err != nil)
	if err != nil {
		p.badGateway(w, name, target, err)
		return
	}
	defer resp.Body.Close()
	p.copyResponse(w, resp, target)
}

// serveWithFallback reenvía a target; si es el sistema nuevo y falla en un método idempotente,
// reintenta en legacy cuando la ruta lo permite.
func (p *Proxy) serveWithFallback(w http.ResponseWriter, r *http.Request, body []byte, route *config.Route, name, target string) {
	if target == stats.Legacy || route == nil || !route.Fallback || !idempotent(r.Method) {
		p.serve(w, r, body, name, target)
		return
	}
	resp, d, err := p.send(r.Context(), r, body, target)
	p.stats.Request(name, target, status(resp), d, err != nil)
	if err == nil && resp.StatusCode < 500 {
		defer resp.Body.Close()
		p.copyResponse(w, resp, target)
		return
	}
	if resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	p.stats.Fallback(name)
	p.log.Warn("fallback a legacy", "route", name, "status", status(resp), "err", err)
	p.serve(w, r, body, name, stats.Legacy)
}

// serveShadow responde con legacy y compara en segundo plano con la respuesta del nuevo.
func (p *Proxy) serveShadow(w http.ResponseWriter, r *http.Request, body []byte, route *config.Route, name string) {
	type result struct {
		status int
		body   []byte
		err    error
	}
	modernCh := make(chan result, 1)
	// El pedido al nuevo no depende del cliente: si el cliente corta, la comparación sigue.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), p.cfg.ShadowTimeout)
	go func() {
		defer cancel()
		resp, d, err := p.send(ctx, r, body, stats.Modern)
		p.stats.Request(name, stats.Modern, status(resp), d, err != nil)
		if err != nil {
			modernCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(io.LimitReader(resp.Body, p.cfg.MaxBody))
		modernCh <- result{status: resp.StatusCode, body: b, err: err}
	}()

	resp, d, err := p.send(r.Context(), r, body, stats.Legacy)
	p.stats.Request(name, stats.Legacy, status(resp), d, err != nil)
	if err != nil {
		p.badGateway(w, name, stats.Legacy, err)
		go func() { <-modernCh; p.done() }()
		return
	}
	legacyBody, err := io.ReadAll(io.LimitReader(resp.Body, p.cfg.MaxBody))
	resp.Body.Close()
	if err != nil {
		p.badGateway(w, name, stats.Legacy, err)
		go func() { <-modernCh; p.done() }()
		return
	}
	copyHeaders(w.Header(), resp.Header)
	w.Header().Set(HeaderServedBy, stats.Legacy)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(legacyBody)

	legacyStatus := resp.StatusCode
	ev := stats.MismatchEvent{Time: time.Now(), Route: name, Method: r.Method, Path: r.URL.RequestURI(), LegacyStatus: legacyStatus}
	go func() {
		defer p.done()
		m := <-modernCh
		if m.err != nil {
			ev.Error = m.err.Error()
			p.stats.Shadow(stats.Error, &ev)
			return
		}
		ev.ModernStatus = m.status
		var diffs []diff.Difference
		if m.status != legacyStatus {
			diffs = append(diffs, diff.Difference{Path: "status", Legacy: itoa(legacyStatus), Modern: itoa(m.status)})
		}
		diffs = append(diffs, diff.JSON(legacyBody, m.body, diff.Options{Ignore: route.Compare.Ignore, Tolerance: route.Compare.Tolerance})...)
		if len(diffs) == 0 {
			p.stats.Shadow(stats.Match, &ev)
			return
		}
		ev.Differences = diffs
		p.stats.Shadow(stats.Mismatch, &ev)
		p.log.Info("shadow mismatch", "route", name, "path", ev.Path, "diffs", len(diffs))
	}()
}

func (p *Proxy) done() {
	if p.shadowDone != nil {
		p.shadowDone()
	}
}

func (p *Proxy) send(ctx context.Context, in *http.Request, body []byte, target string) (*http.Response, time.Duration, error) {
	base := p.legacy
	if target == stats.Modern {
		base = p.modern
	}
	u := *base
	u.Path = strings.TrimSuffix(base.Path, "/") + in.URL.Path
	u.RawQuery = in.URL.RawQuery
	ctx, cancel := context.WithTimeout(ctx, p.cfg.Timeout)
	out, err := http.NewRequestWithContext(ctx, in.Method, u.String(), bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, 0, err
	}
	copyHeaders(out.Header, in.Header)
	if ip, _, err := net.SplitHostPort(in.RemoteAddr); err == nil {
		if prior := in.Header.Get("X-Forwarded-For"); prior != "" {
			ip = prior + ", " + ip
		}
		out.Header.Set("X-Forwarded-For", ip)
	}
	out.Header.Set("X-Forwarded-Host", in.Host)
	start := time.Now()
	resp, err := p.client.Do(out)
	d := time.Since(start)
	if err != nil {
		cancel()
		return nil, d, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, d, nil
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error { err := c.ReadCloser.Close(); c.cancel(); return err }

func (p *Proxy) copyResponse(w http.ResponseWriter, resp *http.Response, target string) {
	copyHeaders(w.Header(), resp.Header)
	w.Header().Set(HeaderServedBy, target)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (p *Proxy) badGateway(w http.ResponseWriter, name, target string, err error) {
	p.log.Error("backend no disponible", "route", name, "target", target, "err", err)
	w.Header().Set(HeaderServedBy, target)
	code := http.StatusBadGateway
	if errors.Is(err, context.DeadlineExceeded) {
		code = http.StatusGatewayTimeout
	}
	http.Error(w, "el sistema "+target+" no respondió", code)
}

func copyHeaders(dst, src http.Header) {
	for k, vv := range src {
		if isHopByHop(k) {
			continue
		}
		dst.Del(k)
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
}

func isHopByHop(k string) bool {
	for _, h := range hopByHop {
		if strings.EqualFold(h, k) {
			return true
		}
	}
	return false
}

func stickyKey(r *http.Request, route *config.Route) string {
	if route != nil && route.StickyHeader != "" {
		if v := r.Header.Get(route.StickyHeader); v != "" {
			return v
		}
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		return strings.TrimSpace(parts[len(parts)-1])
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}

// bucket asigna una clave a un valor estable entre 0 y 99.
func bucket(route, key string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(route + "\x00" + key))
	return int(h.Sum32() % 100)
}

func safe(m string) bool { return m == http.MethodGet || m == http.MethodHead }
func idempotent(m string) bool {
	return safe(m) || m == http.MethodPut || m == http.MethodDelete || m == http.MethodOptions
}

func status(r *http.Response) int {
	if r == nil {
		return 0
	}
	return r.StatusCode
}

func itoa(n int) string { return strconv.Itoa(n) + " " + http.StatusText(n) }

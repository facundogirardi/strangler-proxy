// Package config carga y valida la configuración del proxy (YAML).
package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Modos de una ruta.
const (
	ModeLegacy = "legacy" // todo al sistema legacy
	ModeModern = "modern" // todo al sistema nuevo (ruta migrada)
	ModeShadow = "shadow" // responde legacy; el nuevo recibe una copia y se comparan las respuestas
	ModeCanary = "canary" // un porcentaje del tráfico va al nuevo
)

// Config es la configuración completa.
type Config struct {
	Legacy        string        `yaml:"legacy" json:"legacy"`
	Modern        string        `yaml:"modern" json:"modern"`
	Default       string        `yaml:"default" json:"default"` // modo para lo que no matchea ninguna ruta
	Timeout       time.Duration `yaml:"timeout" json:"timeout"`
	ShadowTimeout time.Duration `yaml:"shadow_timeout" json:"shadow_timeout"`
	MaxBody       int64         `yaml:"max_body" json:"max_body"`
	Routes        []*Route      `yaml:"routes" json:"routes"`
}

// Route es una regla de ruteo.
type Route struct {
	Name          string   `yaml:"name" json:"name"`
	Prefix        string   `yaml:"prefix" json:"prefix"`
	Methods       []string `yaml:"methods" json:"methods,omitempty"`
	Mode          string   `yaml:"mode" json:"mode"`
	CanaryPercent int      `yaml:"canary_percent" json:"canary_percent,omitempty"`
	StickyHeader  string   `yaml:"sticky_header" json:"sticky_header,omitempty"`
	Fallback      bool     `yaml:"fallback" json:"fallback,omitempty"` // canary/modern: si el nuevo falla con 5xx, reintenta en legacy (solo métodos idempotentes)
	Compare       Compare  `yaml:"compare" json:"compare"`

	mu sync.RWMutex
}

// Compare configura la comparación en modo shadow.
type Compare struct {
	Ignore    []string `yaml:"ignore" json:"ignore,omitempty"`       // rutas JSON a ignorar: $.timestamp, $.items[*].id
	Tolerance float64  `yaml:"tolerance" json:"tolerance,omitempty"` // diferencia numérica aceptada
}

// Load lee y valida un archivo YAML.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse valida y completa valores por defecto.
func Parse(b []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	return &c, c.Validate()
}

// Validate completa valores por defecto y verifica la configuración.
func (c *Config) Validate() error {
	for name, u := range map[string]string{"legacy": c.Legacy, "modern": c.Modern} {
		p, err := url.Parse(u)
		if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return fmt.Errorf("config: %s debe ser una URL http(s), no %q", name, u)
		}
	}
	if c.Default == "" {
		c.Default = ModeLegacy
	}
	if c.Default != ModeLegacy && c.Default != ModeModern {
		return fmt.Errorf("config: default debe ser legacy o modern")
	}
	if c.Timeout == 0 {
		c.Timeout = 10 * time.Second
	}
	if c.ShadowTimeout == 0 {
		c.ShadowTimeout = 5 * time.Second
	}
	if c.MaxBody == 0 {
		c.MaxBody = 1 << 20
	}
	seen := map[string]bool{}
	for i, r := range c.Routes {
		if r.Name == "" {
			return fmt.Errorf("config: la ruta %d no tiene name", i+1)
		}
		if seen[r.Name] {
			return fmt.Errorf("config: ruta %q duplicada", r.Name)
		}
		seen[r.Name] = true
		if !strings.HasPrefix(r.Prefix, "/") {
			return fmt.Errorf("config: ruta %q: prefix debe empezar con /", r.Name)
		}
		for j, m := range r.Methods {
			r.Methods[j] = strings.ToUpper(m)
		}
		if err := r.SetMode(r.Mode, r.CanaryPercent); err != nil {
			return fmt.Errorf("config: ruta %q: %w", r.Name, err)
		}
	}
	return nil
}

// SetMode valida y aplica un modo.
func (r *Route) SetMode(mode string, percent int) error {
	switch mode {
	case ModeLegacy, ModeModern, ModeShadow:
	case ModeCanary:
		if percent < 0 || percent > 100 {
			return fmt.Errorf("canary_percent debe estar entre 0 y 100")
		}
	default:
		return fmt.Errorf("modo %q inválido (legacy, modern, shadow o canary)", mode)
	}
	r.mu.Lock()
	r.Mode, r.CanaryPercent = mode, percent
	r.mu.Unlock()
	return nil
}

// State devuelve el modo y el porcentaje canary actuales (se pueden cambiar en caliente).
func (r *Route) State() (mode string, percent int) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.Mode, r.CanaryPercent
}

// Match indica si la ruta aplica al pedido.
func (r *Route) Match(method, path string) bool {
	if !strings.HasPrefix(path, r.Prefix) {
		return false
	}
	if len(r.Methods) == 0 {
		return true
	}
	for _, m := range r.Methods {
		if m == method {
			return true
		}
	}
	return false
}

// Find devuelve la ruta más específica (prefijo más largo) que aplica, o nil.
func (c *Config) Find(method, path string) *Route {
	var best *Route
	for _, r := range c.Routes {
		if r.Match(method, path) && (best == nil || len(r.Prefix) > len(best.Prefix)) {
			best = r
		}
	}
	return best
}

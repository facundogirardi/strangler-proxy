package config

import "testing"

const ok = `
legacy: http://legacy:8080
modern: https://modern.example.com
routes:
  - {name: a, prefix: /api/, mode: legacy}
  - {name: b, prefix: /api/cuentas/, methods: [get], mode: canary, canary_percent: 20}
`

func TestParse(t *testing.T) {
	c, err := Parse([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if c.Default != ModeLegacy || c.Timeout == 0 || c.MaxBody == 0 {
		t.Errorf("valores por defecto: %+v", c)
	}
	if r := c.Find("GET", "/api/cuentas/1"); r == nil || r.Name != "b" {
		t.Errorf("debería ganar el prefijo más largo: %v", r)
	}
	if r := c.Find("POST", "/api/cuentas/1"); r == nil || r.Name != "a" {
		t.Errorf("POST no matchea b: %v", r)
	}
	if c.Find("GET", "/otra") != nil {
		t.Error("/otra no matchea")
	}
	if m, p := c.Routes[1].State(); m != ModeCanary || p != 20 {
		t.Errorf("estado: %s %d", m, p)
	}
}

func TestErrores(t *testing.T) {
	for name, y := range map[string]string{
		"url":        "legacy: ftp://x\nmodern: http://y\n",
		"modo":       "legacy: http://x\nmodern: http://y\nroutes: [{name: a, prefix: /, mode: magia}]\n",
		"porcentaje": "legacy: http://x\nmodern: http://y\nroutes: [{name: a, prefix: /, mode: canary, canary_percent: 101}]\n",
		"duplicada":  "legacy: http://x\nmodern: http://y\nroutes: [{name: a, prefix: /, mode: legacy}, {name: a, prefix: /b, mode: legacy}]\n",
		"prefix":     "legacy: http://x\nmodern: http://y\nroutes: [{name: a, prefix: api, mode: legacy}]\n",
		"campo":      "legacy: http://x\nmodern: http://y\nlegasy: 1\n",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: debería fallar", name)
		}
	}
}

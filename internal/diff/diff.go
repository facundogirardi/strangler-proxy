// Package diff compara respuestas JSON del sistema legacy y del nuevo.
//
// Ignora el orden de las claves, permite excluir rutas ($.timestamp, $.items[*].id) y
// acepta una tolerancia numérica. Los números se comparan como decimales exactos:
// "1520.70" y 1520.7 son iguales; 1520.75 y 1520.76 no.
package diff

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"
)

// Difference es una diferencia encontrada.
type Difference struct {
	Path   string `json:"path"`
	Legacy string `json:"legacy"`
	Modern string `json:"modern"`
}

// Options controla la comparación.
type Options struct {
	Ignore    []string
	Tolerance float64
	Max       int // máximo de diferencias a informar (0 = 20)
}

// JSON compara dos cuerpos. Si alguno no es JSON válido, compara los bytes tal cual.
func JSON(legacy, modern []byte, opt Options) []Difference {
	if opt.Max == 0 {
		opt.Max = 20
	}
	var a, b any
	if errA, errB := decode(legacy, &a), decode(modern, &b); errA != nil || errB != nil {
		if bytes.Equal(bytes.TrimSpace(legacy), bytes.TrimSpace(modern)) {
			return nil
		}
		return []Difference{{Path: "$", Legacy: clip(string(legacy)), Modern: clip(string(modern))}}
	}
	c := &cmp{opt: opt, ignore: compile(opt.Ignore)}
	c.walk("$", a, b)
	return c.out
}

func decode(b []byte, v *any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return fmt.Errorf("JSON con datos de más")
	}
	return nil
}

type cmp struct {
	opt    Options
	ignore []*regexp.Regexp
	out    []Difference
}

func compile(paths []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range paths {
		q := regexp.QuoteMeta(p)
		q = strings.ReplaceAll(q, `\[\*\]`, `\[\d+\]`)
		q = strings.ReplaceAll(q, `\.\*`, `\.[^.\[]+`)
		out = append(out, regexp.MustCompile("^"+q+"$"))
	}
	return out
}

func (c *cmp) ignored(path string) bool {
	for _, re := range c.ignore {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}

func (c *cmp) add(path string, a, b any) {
	if len(c.out) >= c.opt.Max {
		return
	}
	c.out = append(c.out, Difference{Path: path, Legacy: show(a), Modern: show(b)})
}

func (c *cmp) walk(path string, a, b any) {
	if c.ignored(path) || len(c.out) >= c.opt.Max {
		return
	}
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			c.add(path, a, b)
			return
		}
		keys := map[string]bool{}
		for k := range x {
			keys[k] = true
		}
		for k := range y {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			p := path + "." + k
			va, inA := x[k]
			vb, inB := y[k]
			switch {
			case !inA:
				if !c.ignored(p) {
					c.add(p, missing{}, vb)
				}
			case !inB:
				if !c.ignored(p) {
					c.add(p, va, missing{})
				}
			default:
				c.walk(p, va, vb)
			}
		}
	case []any:
		y, ok := b.([]any)
		if !ok {
			c.add(path, a, b)
			return
		}
		if len(x) != len(y) {
			c.add(path+".length", len(x), len(y))
		}
		for i := 0; i < len(x) && i < len(y); i++ {
			c.walk(fmt.Sprintf("%s[%d]", path, i), x[i], y[i])
		}
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			// "1520.75" (string) vs 1520.75 (número) es una diferencia de contrato.
			c.add(path, a, b)
			return
		}
		if !c.equalNumbers(x, y) {
			c.add(path, a, b)
		}
	default:
		if a != b {
			c.add(path, a, b)
		}
	}
}

func (c *cmp) equalNumbers(a, b json.Number) bool {
	x, ok1 := new(big.Rat).SetString(a.String())
	y, ok2 := new(big.Rat).SetString(b.String())
	if !ok1 || !ok2 {
		return a == b
	}
	d := new(big.Rat).Sub(x, y)
	d.Abs(d)
	tol := new(big.Rat)
	tol.SetFloat64(c.opt.Tolerance)
	return d.Cmp(tol) <= 0
}

type missing struct{}

func show(v any) string {
	switch x := v.(type) {
	case missing:
		return "(no existe)"
	case nil:
		return "null"
	case string:
		return clip(fmt.Sprintf("%q", x))
	case json.Number:
		return x.String()
	case map[string]any, []any:
		b, _ := json.Marshal(x)
		return clip(string(b))
	}
	return clip(fmt.Sprint(v))
}

func clip(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

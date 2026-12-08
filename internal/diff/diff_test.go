package diff

import "testing"

func TestJSON(t *testing.T) {
	cases := []struct {
		name        string
		legacy, mod string
		opt         Options
		want        int
	}{
		{"iguales con otro orden", `{"a":1,"b":[1,2]}`, `{"b":[1,2],"a":1}`, Options{}, 0},
		{"decimales equivalentes", `{"saldo":1520.70}`, `{"saldo":1520.7}`, Options{}, 0},
		{"un centavo", `{"saldo":1520.75}`, `{"saldo":1520.76}`, Options{}, 1},
		{"tolerancia", `{"saldo":1520.75}`, `{"saldo":1520.76}`, Options{Tolerance: 0.01}, 0},
		{"string vs número", `{"saldo":"1520.75"}`, `{"saldo":1520.75}`, Options{}, 1},
		{"ignorar", `{"ts":"a","x":1}`, `{"ts":"b","x":1}`, Options{Ignore: []string{"$.ts"}}, 0},
		{"ignorar en arrays", `{"items":[{"id":1,"v":2}]}`, `{"items":[{"id":9,"v":2}]}`, Options{Ignore: []string{"$.items[*].id"}}, 0},
		{"clave faltante", `{"a":1,"b":2}`, `{"a":1}`, Options{}, 1},
		{"largo distinto", `[1,2,3]`, `[1,2]`, Options{}, 1},
		{"no JSON iguales", `hola`, `hola`, Options{}, 0},
		{"no JSON distintos", `hola`, `chau`, Options{}, 1},
		{"máximo", `[1,2,3,4,5]`, `[6,7,8,9,0]`, Options{Max: 2}, 2},
	}
	for _, c := range cases {
		got := JSON([]byte(c.legacy), []byte(c.mod), c.opt)
		if len(got) != c.want {
			t.Errorf("%s: %d diferencias %+v, quiero %d", c.name, len(got), got, c.want)
		}
	}
	d := JSON([]byte(`{"saldo":1520.75}`), []byte(`{"saldo":1520.76}`), Options{})
	if d[0].Path != "$.saldo" || d[0].Legacy != "1520.75" || d[0].Modern != "1520.76" {
		t.Errorf("detalle: %+v", d[0])
	}
}

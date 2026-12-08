# strangler-proxy

[![ci](https://github.com/facundogirardi/strangler-proxy/actions/workflows/ci.yml/badge.svg)](https://github.com/facundogirardi/strangler-proxy/actions/workflows/ci.yml)
[![Go](https://img.shields.io/badge/Go-1.25+-00ADD8?logo=go&logoColor=white)](go.mod)
[![Cloud Run](https://img.shields.io/badge/Cloud_Run-demo_en_vivo-4285F4?logo=googlecloud&logoColor=white)](https://strangler-proxy-copognmqpa-uc.a.run.app)

Proxy reverso en Go para **migrar sistemas legacy de forma incremental** con el patrón [Strangler Fig](https://martinfowler.com/bliki/StranglerFigApplication.html): cada ruta pasa de legacy al sistema nuevo en etapas, y cada etapa se decide con datos, no con fe.

**Demo en vivo:** https://strangler-proxy-copognmqpa-uc.a.run.app — un core bancario simulado migrando a microservicios. Tocá *Simular 100 pedidos* y mirá cómo el modo shadow encuentra un bug de redondeo de un centavo en el servicio nuevo.

```
legacy ──► shadow ──► canary ──► modern
          (comparar)  (% real)   (migrada)
```

## Qué resuelve

Reescribir un core (mainframe, monolito) de una vez es la forma más cara de fallar. Este proxy se pone delante de ambos sistemas y permite, **ruta por ruta**:

| Modo | Comportamiento |
|---|---|
| `legacy` | Todo al sistema actual. |
| `shadow` | Responde el legacy; el nuevo recibe una **copia** del pedido y se **comparan las respuestas JSON** (orden de claves, decimales exactos, rutas ignoradas, tolerancia). Las escrituras nunca se duplican. |
| `canary` | Un % del tráfico va al nuevo, **sticky** por cliente (hash de una cabecera o IP). Con `fallback`, si el nuevo da 5xx en un método idempotente, responde el legacy. |
| `modern` | Ruta migrada. |

El panel en `/_strangler/` muestra tráfico, latencias p50/p95 de cada sistema, tasa de coincidencia, las últimas diferencias con su detalle y **recomienda el próximo paso** (por ejemplo: *"coincidencia 99.8% en 1.200 comparaciones: lista para canary"*). Los modos se cambian en caliente, sin reiniciar.

## Configuración

```yaml
legacy: https://zosconnect.banco.internal:9443
modern: https://api-nueva.banco.internal
default: legacy
routes:
  - name: saldos
    prefix: /api/cuentas/
    methods: [GET]
    mode: shadow
    compare:
      ignore: [$.consultado, $.movimientos[*].id_interno]
      tolerance: 0          # en importes no se tolera ni un centavo
  - name: clientes
    prefix: /api/clientes/
    mode: canary
    canary_percent: 10
    sticky_header: X-Cliente-Id
    fallback: true
```

Ejemplo completo en [`examples/strangler.yaml`](examples/strangler.yaml).

```bash
go run ./cmd/strangler-proxy -config examples/strangler.yaml
go run ./cmd/strangler-proxy -demo          # backends de ejemplo embebidos → http://localhost:8080
```

## Observabilidad y operación

- `GET /_strangler/metrics` — Prometheus: `strangler_requests_total`, `strangler_errors_total`, `strangler_latency_ms{quantile}`, `strangler_shadow_total{result}`, `strangler_fallback_total`.
- `GET /_strangler/api/state` — estado, métricas y recomendación por ruta (JSON).
- `PUT /_strangler/api/routes/{name}` — `{"mode":"canary","canary_percent":25}`; exige `Authorization: Bearer $ADMIN_TOKEN` (en modo demo es libre).
- Cabeceras `X-Served-By` y `X-Strangler-Route` en cada respuesta, logs estructurados (`slog` JSON, listos para Cloud Logging).

## Diseño

```mermaid
flowchart LR
  C[Cliente] --> P[strangler-proxy]
  P -->|ruta legacy / shadow| L[(Sistema legacy)]
  P -->|modern / canary / copia shadow| M[(Sistema nuevo)]
  P --> S[stats: contadores, p50/p95, diferencias]
  S --> D[/_strangler dashboard/]
  S --> X[/metrics Prometheus/]
```

- Sólo biblioteca estándar + `yaml.v3`. Ruteo por prefijo más largo y método.
- El pedido shadow usa un contexto propio (`context.WithoutCancel` + timeout): si el cliente corta, la comparación igual termina.
- Comparación JSON con `json.Number` y `big.Rat`: `1520.70` = `1520.7`, pero `1520.75` ≠ `1520.76`, y `"1520.75"` (string) ≠ `1520.75` (número) porque es un cambio de contrato.
- Tests con backends reales (`httptest`): shadow, canary sticky (distribución ~30%), fallback, backend caído, cabeceras y la demo completa de punta a punta.

## Despliegue (costo cero)

Cloud Run `us-central1`, una instancia como máximo (las métricas viven en memoria) y escala a cero. Imagen `distroless`, deploy con GitHub Actions + Workload Identity Federation, sin claves. Setup: [`deploy/setup-gcp.sh`](deploy/setup-gcp.sh).

## Cómo levantarlo

Requisito: [Go](https://go.dev/dl/) 1.25 o superior.

```bash
git clone https://github.com/facundogirardi/strangler-proxy && cd strangler-proxy
go run ./cmd/strangler-proxy -demo                          # backends simulados → http://localhost:8080/_strangler/
go run ./cmd/strangler-proxy -config examples/strangler.yaml # con tus backends
go test ./...
```

Con Docker: `docker build -t strangler-proxy . && docker run -p 8080:8080 strangler-proxy -demo`.

## Flujo de trabajo con Git

- `main` es la rama estable: siempre compila y pasa los tests.
- Cada cambio se hace en una rama corta que sale de `main`, con un prefijo según el tipo: `feat/`, `fix/`, `docs/` o `chore/`.
- Los commits son chicos y describen qué cambia y por qué (por ejemplo, `fix: redondeo de importes negativos`).
- Se abre un Pull Request contra `main`. GitHub Actions corre `gofmt`, `go vet`, los tests con `-race` y cobertura, el build de la imagen y una prueba de humo del contenedor. Se mergea solo con el CI en verde.

```bash
git switch main && git pull
git switch -c feat/mi-cambio
# cambios + tests; antes de subir, lo mismo que corre el CI:
gofmt -l .          # no tiene que listar nada
go vet ./...
go test -race ./...
git add -A && git commit -m "feat: descripción del cambio"
git push -u origin feat/mi-cambio
gh pr create --fill
```

Cuando el CI de `main` termina en verde, el workflow `deploy` construye la imagen y la publica en **Cloud Run** (servicio `strangler-proxy`) sin pasos manuales. También se puede lanzar a mano desde *Actions → deploy → Run workflow*. Para volver atrás, se revierte el commit (`git revert`) y el pipeline despliega la versión anterior.

## Licencia

MIT

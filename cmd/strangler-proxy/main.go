// Comando strangler-proxy: proxy reverso para migrar sistemas legacy de forma incremental.
//
//	strangler-proxy -config strangler.yaml   # con tu configuración
//	strangler-proxy -demo                    # con backends de ejemplo (legacy y nuevo) embebidos
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/facundogirardi/strangler-proxy/internal/admin"
	"github.com/facundogirardi/strangler-proxy/internal/config"
	"github.com/facundogirardi/strangler-proxy/internal/demo"
	"github.com/facundogirardi/strangler-proxy/internal/proxy"
	"github.com/facundogirardi/strangler-proxy/internal/stats"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", os.Getenv("STRANGLER_CONFIG"), "archivo YAML de configuración")
	demoMode := flag.Bool("demo", os.Getenv("STRANGLER_DEMO") == "true", "levantar backends de ejemplo")
	addr := flag.String("addr", ":"+envOr("PORT", "8080"), "dirección HTTP")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(*cfgPath, *demoMode, *addr, log); err != nil {
		log.Error("fin", "err", err)
		os.Exit(1)
	}
}

func run(cfgPath string, demoMode bool, addr string, log *slog.Logger) error {
	var cfg *config.Config
	var err error
	var backends *demo.Backends
	switch {
	case demoMode:
		backends, err = demo.Start()
		if err != nil {
			return err
		}
		defer backends.Close()
		cfg, err = config.Parse([]byte(backends.YAML()))
	case cfgPath != "":
		cfg, err = config.Load(cfgPath)
	default:
		return fmt.Errorf("indicá -config archivo.yaml o -demo")
	}
	if err != nil {
		return err
	}

	reg := stats.New(50)
	p := proxy.New(cfg, reg, log)
	opt := admin.Options{Token: os.Getenv("ADMIN_TOKEN"), Demo: demoMode, Version: version}
	if demoMode {
		self := "http://127.0.0.1" + addr
		if addr[0] != ':' {
			self = "http://" + addr
		}
		opt.Simulate = func(ctx context.Context, n int) (int, int) { return demo.Simulate(ctx, self, n) }
	}
	srv := &http.Server{Addr: addr, Handler: admin.Handler(p, reg, opt), ReadHeaderTimeout: 10 * time.Second}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sh)
	}()
	log.Info("escuchando", "addr", addr, "demo", demoMode, "rutas", len(cfg.Routes), "version", version)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

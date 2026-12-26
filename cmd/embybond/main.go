package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"embybond/internal/admin"
	"embybond/internal/config"
	"embybond/internal/proxy"
)

func main() {
	var (
		configPath = flag.String("config", "", "path to config JSON")
		listen     = flag.String("listen", "", "override listen address")
		exitsFlag  = flag.String("exits", "", "comma-separated subset of exit names to enable (e.g. A,B or A)")
		aggregate  = flag.Bool("aggregate", true, "enable dual-exit range aggregation")
		checkOnly  = flag.Bool("check", false, "validate config and exit")
		version    = flag.Bool("version", false, "print version")
		adminMode  = flag.Bool("admin", false, "run the local web management server")
		adminListen = flag.String("admin-listen", "", "admin listen address (default 127.0.0.1:8099)")
	)
	flag.Parse()
	if *version {
		fmt.Println("embybond", proxy.Version)
		return
	}
	if *adminMode {
		deps := admin.DefaultDeps()
		if *adminListen != "" {
			deps.AdminListen = *adminListen
		}
		ad := admin.New(deps)
		hs := &http.Server{
			Addr: deps.AdminListen, Handler: ad.Handler(),
			ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 120 * time.Second,
		}
		go func() {
			log.Printf("embybond-admin %s listening on %s", admin.Version, deps.AdminListen)
			if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Fatalf("embybond-admin: %v", err)
			}
		}()
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		_ = hs.Close()
		return
	}
	cfgPath := *configPath
	if cfgPath == "" {
		cfgPath = os.Getenv("EMBYBOND_CONFIG")
	}
	if cfgPath == "" {
		log.Fatalf("embybond: --config or EMBYBOND_CONFIG is required")
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalf("embybond: %v", err)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if !*aggregate {
		cfg.Aggregate = false
	}
	if *exitsFlag != "" {
		want := map[string]bool{}
		for _, n := range strings.Split(*exitsFlag, ",") {
			if n = strings.TrimSpace(n); n != "" {
				want[n] = true
			}
		}
		var kept []config.ExitConfig
		for _, e := range cfg.Exits {
			if want[e.Name] {
				kept = append(kept, e)
			}
		}
		if len(kept) == 0 {
			log.Fatalf("embybond: --exits matched no configured exits")
		}
		cfg.Exits = kept
	}
	if err := cfg.Finalize(); err != nil {
		log.Fatalf("embybond: %v", err)
	}
	if *checkOnly {
		fmt.Printf("config ok: listen=%s origin=%s exits=%d aggregate=%v chunk=%dKiB window=%dMiB\n",
			cfg.Listen, cfg.OriginURL.Host, len(cfg.Exits), cfg.Aggregate, cfg.ChunkSizeKB, cfg.WindowMB)
		return
	}

	// Soft memory ceiling keeps the router safe when many buffers are churning.
	if cfg.WindowMB > 0 {
		softLimit := int64(cfg.WindowMB)*1024*1024*3 + 16*1024*1024
		debug.SetMemoryLimit(softLimit)
	}

	srv, err := proxy.NewServer(cfg)
	if err != nil {
		log.Fatalf("embybond: %v", err)
	}
	defer srv.Close()

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	// A deliberate http.ErrAbortHandler panic aborts a broken mid-stream
	// response cleanly; suppress the noisy default stack dump for it.
	httpSrv.ErrorLog = log.New(filterAbortWriter{os.Stderr}, "", log.LstdFlags)

	go func() {
		log.Printf("embybond %s listening on %s (origin=%s exits=%d aggregate=%v chunk=%dKiB window=%dMiB)",
			proxy.Version, cfg.Listen, cfg.OriginURL.Host, len(cfg.Exits), cfg.Aggregate, cfg.ChunkSizeKB, cfg.WindowMB)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("embybond: listen: %v", err)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	log.Printf("embybond: shutting down")
	_ = httpSrv.Close()
}

// filterAbortWriter drops log lines caused by intentional ErrAbortHandler panics.
type filterAbortWriter struct{ w *os.File }

func (f filterAbortWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "http: panic serving") && strings.Contains(string(p), "ErrAbortHandler") {
		return len(p), nil
	}
	return f.w.Write(p)
}

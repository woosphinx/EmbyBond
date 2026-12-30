package main

import (
	"flag"
	"fmt"
	"io"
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
	"embybond/internal/version"
)

func main() {
	var (
		configPath    = flag.String("config", "", "path to config JSON")
		listen        = flag.String("listen", "", "override listen address")
		exitsFlag     = flag.String("exits", "", "comma-separated subset of exit names to enable (1-4 exits, e.g. A,B or A)")
		aggregate     = flag.Bool("aggregate", true, "enable range aggregation (legacy compatibility flag)")
		checkOnly     = flag.Bool("check", false, "validate config and exit")
		showVersion   = flag.Bool("version", false, "print version")
		adminMode     = flag.Bool("admin", false, "run the local web management server")
		adminListen   = flag.String("admin-listen", "", "admin listen address (default 127.0.0.1:8099)")
		setAdminPW    = flag.Bool("set-admin-password", false, "read a new admin password from stdin and store only its salted hash (keeps existing recovery question)")
		resetAdminPW  = flag.Bool("reset-admin-password", false, "remove saved admin password and recovery question so the web panel returns to first-time setup")
		adminAuthFile = flag.String("admin-auth-file", "", "path to admin auth file (default /etc/embybond/admin-auth.json)")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println("embybond", version.String())
		return
	}
	if *setAdminPW && *resetAdminPW {
		log.Fatalf("embybond: --set-admin-password and --reset-admin-password cannot be used together")
	}
	adminAuthPath := func() string {
		path := *adminAuthFile
		if path == "" {
			path = os.Getenv("EMBYBOND_ADMIN_AUTH_FILE")
		}
		if path == "" {
			path = "/etc/embybond/admin-auth.json"
		}
		return path
	}
	if *resetAdminPW {
		if err := admin.ResetAdminAuth(adminAuthPath()); err != nil {
			log.Fatalf("embybond: reset admin password: %v", err)
		}
		fmt.Println("admin password and recovery question cleared; open the web panel to set a new password (or run --set-admin-password)")
		return
	}
	if *setAdminPW {
		path := adminAuthPath()
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 512))
		if err != nil {
			log.Fatalf("embybond: read password: %v", err)
		}
		pw := strings.TrimRight(string(b), "\r\n")
		if err := admin.SetAdminPassword(path, pw); err != nil {
			log.Fatalf("embybond: %v", err)
		}
		fmt.Println("admin password updated (only salted hash stored; recovery question kept if present)")
		return
	}
	if *adminMode {
		deps := admin.DefaultDeps()
		if *adminListen != "" {
			deps.AdminListen = *adminListen
		}
		if *adminAuthFile != "" {
			deps.AdminAuthPath = *adminAuthFile
		}
		if *configPath != "" {
			deps.ConfigPath = *configPath
		}
		ad := admin.New(deps)
		hs := &http.Server{
			Addr: deps.AdminListen, Handler: ad.Handler(),
			ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
			WriteTimeout: 5 * time.Minute, IdleTimeout: 60 * time.Second,
			MaxHeaderBytes: 1 << 20,
		}
		go func() {
			log.Printf("embybond-admin %s listening on %s", version.String(), deps.AdminListen)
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
		fmt.Printf("config ok: listen=%s origin=%s mode=%s exits=%d aggregate=%v chunk=%dKiB window=%dMiB\n",
			cfg.Listen, cfg.OriginURL.Host, cfg.Mode, len(cfg.Exits), cfg.Aggregate, cfg.ChunkSizeKB, cfg.WindowMB)
		return
	}

	// Soft memory ceiling keeps the router safe when many buffers are churning.
	if cfg.GlobalBufferMB > 0 {
		softLimit := cfg.GlobalBufferBytes()*3 + 16*1024*1024
		debug.SetMemoryLimit(softLimit)
	}

	srv, err := proxy.NewServer(cfg)
	if err != nil {
		log.Fatalf("embybond: %v", err)
	}
	defer srv.Close()
	if cfg.CacheFeedbackServerEnabled {
		if err := srv.StartCacheFeedbackListener(); err != nil {
			log.Fatalf("embybond: cache feedback v1: %v", err)
		}
		log.Printf("cache feedback v1 HTTPS listening on https://%s%s cert_sha256=%s (pair=%s)",
			srv.FeedbackListenAddress(), proxy.CacheFeedbackPath, srv.FeedbackCertificateFingerprint(), proxy.CachePairPath)
		if cfg.CacheFeedbackLanHTTPCompat {
			log.Printf("cache feedback v1 EBCache LAN HTTP compatibility enabled on main listener %s (pair=%s feedback=%s)",
				cfg.Listen, proxy.CachePairPath, proxy.CacheFeedbackPath)
		}
	}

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
		log.Printf("embybond %s listening on %s (origin=%s exits=%d aggregate=%v chunk=%dKiB window=%dMiB global_buffer=%dMiB)",
			version.String(), cfg.Listen, cfg.OriginURL.Host, len(cfg.Exits), cfg.Aggregate, cfg.ChunkSizeKB, cfg.WindowMB, cfg.GlobalBufferMB)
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

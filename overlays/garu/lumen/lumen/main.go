package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/playwright-community/playwright-go"
)

func main() {
	addr := flag.String("addr", "0.0.0.0:8080", "listen address")
	dataPath := flag.String("data-path", envOr("DATA_PATH", "data"), "library directory where documents are stored (env DATA_PATH)")
	opdsUser := flag.String("opds-username", envOr("OPDS_USERNAME", "opds"), "basic auth username for /opds and /upload (env OPDS_USERNAME)")
	opdsPass := flag.String("opds-password", envOr("OPDS_PASSWORD", ""), "basic auth password for /opds and /upload; empty disables auth (env OPDS_PASSWORD)")
	authRate := flag.Int("auth-rate", envInt("AUTH_RATE", 60), "per-IP rate limit in requests/minute for /opds, /upload and /article; 0 disables (env AUTH_RATE)")
	pageSize := flag.Int("page-size", envInt("PAGE_SIZE", 25), "OPDS catalog page size (env PAGE_SIZE)")
	flag.Parse()

	if err := os.MkdirAll(*dataPath, 0o755); err != nil {
		log.Fatalf("could not create data dir: %v", err)
	}
	lib := newLibrary(*dataPath, *opdsUser, *opdsPass, *pageSize, *authRate)
	if lib.authOn {
		log.Printf("library auth enabled for /opds, /upload and /article (user %q)", lib.username)
	} else {
		log.Printf("WARNING: no OPDS_PASSWORD set — /opds, /upload and /article are UNPROTECTED")
	}

	// Point Playwright at the vendored driver (see README) unless the
	// environment already provides one.
	if os.Getenv("PLAYWRIGHT_DRIVER_PATH") == "" {
		wd, err := os.Getwd()
		if err == nil {
			os.Setenv("PLAYWRIGHT_DRIVER_PATH", filepath.Join(wd, ".playwright", "driver"))
		}
	}
	if os.Getenv("PLAYWRIGHT_NODEJS_PATH") == "" {
		os.Setenv("PLAYWRIGHT_NODEJS_PATH", "node")
	}

	pw, err := playwright.Run(&playwright.RunOptions{SkipInstallBrowsers: true})
	if err != nil {
		log.Fatalf("could not start playwright: %v", err)
	}

	browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{
		Headless: playwright.Bool(true),
		Args: []string{
			"--no-sandbox",
			"--disable-dev-shm-usage",
			"--disable-gpu",
		},
	})
	if err != nil {
		log.Fatalf("could not launch chromium: %v", err)
	}

	srv := &service{
		browser: browser,
		saveTo:  lib.save,
	}

	mux := http.NewServeMux()
	// mux.HandleFunc("/", srv.handleSaveArticle)
	mux.HandleFunc("/healthz", srv.handleHealth)
	mux.HandleFunc("/article", lib.requireAuth(srv.handleArticleUI))
	mux.HandleFunc("/opds", lib.requireAuth(lib.handleFeed))
	mux.HandleFunc("/opds/", lib.requireAuth(lib.handleGet))
	mux.HandleFunc("/upload", lib.requireAuth(lib.handleUpload))
	mux.HandleFunc("/upload/files", lib.requireAuth(lib.handleListFiles))

	server := &http.Server{
		Addr:              *addr,
		Handler:           logRequests(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("lumen listening on %s", *addr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server: %v", err)
		}
	}()

	// Graceful shutdown: stop HTTP, then close the browser + driver.
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	log.Println("shutting down...")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
	_ = browser.Close()
	_ = pw.Stop()
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s %s", r.Method, r.URL.Path, r.URL.RawQuery, time.Since(start))
	})
}

// envOr returns the environment variable value or a default.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envInt returns the environment variable parsed as int or a default.
func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

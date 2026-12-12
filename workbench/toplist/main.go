package main

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/urfave/cli/v3"
)

//go:embed web/dist
var distFS embed.FS

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var (
		port  string
		db    string
		token string
	)

	cmd := &cli.Command{
		Name:    "toplist",
		Usage:   "Rank your favorite songs into a top-N list",
		Version: "dev",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:        "port",
				Usage:       "HTTP listen port",
				Value:       "8080",
				Sources:     cli.NewValueSourceChain(cli.EnvVar("PORT")),
				Destination: &port,
			},
			&cli.StringFlag{
				Name:        "db",
				Usage:       "path to the SQLite database",
				Value:       "/data/toplist.db",
				Sources:     cli.NewValueSourceChain(cli.EnvVar("TOPLIST_DB")),
				Destination: &db,
			},
			&cli.StringFlag{
				Name:        "token",
				Usage:       "single-user login token",
				Sources:     cli.NewValueSourceChain(cli.EnvVar("TOPLIST_TOKEN")),
				Destination: &token,
			},
		},
		Action: func(ctx context.Context, _ *cli.Command) error {
			return serve(ctx, port, db, token)
		},
	}

	if err := cmd.Run(ctx, os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "toplist:", err)
		os.Exit(1)
	}
}

func serve(ctx context.Context, port, dbPath, token string) error {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))

	if token == "" {
		return errors.New("a login token is required: set TOPLIST_TOKEN or pass --token")
	}

	store, err := openStore(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	srv := &server{
		store: store,
		hc:    &http.Client{Timeout: 30 * time.Second},
		token: token,
	}

	static, err := fs.Sub(distFS, "web/dist")
	if err != nil {
		return err
	}

	mux := srv.routes()
	mux.Handle("/", noCache(http.FileServerFS(static)))

	httpSrv := &http.Server{
		Addr:              ":" + port,
		Handler:           logRequests(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      0, // media streams take as long as they take
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() { errCh <- httpSrv.ListenAndServe() }()

	slog.Info("listening", "addr", httpSrv.Addr, "db", dbPath)

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		return httpSrv.Shutdown(shutdownCtx)
	}
}

// noCache keeps long-lived tabs from serving a stale UI after a redeploy:
// embedded files have no mod time, so the browser gets no validators.
func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// probes would drown the log: kubelet hits these every few seconds
		if r.URL.Path == "/health" {
			next.ServeHTTP(w, r)

			return
		}

		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		slog.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status)
	})
}

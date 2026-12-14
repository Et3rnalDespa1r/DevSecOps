package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type config struct {
	address  string
	database *pgxpool.Config
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--healthcheck" {
		if err := checkLocalHealth(); err != nil {
			log.Print(err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Print(err)
		os.Exit(1)
	}
}

func checkLocalHealth() error {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}
	response, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return fmt.Errorf("health check request failed: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("health check returned %d", response.StatusCode)
	}
	return nil
}

func readConfig() (config, error) {
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return config{}, errors.New("DATABASE_URL is required")
	}
	database, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return config{}, errors.New("DATABASE_URL is invalid")
	}
	database.MaxConns = 4
	database.ConnConfig.ConnectTimeout = time.Second

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return config{}, errors.New("PORT must be between 1 and 65535")
	}
	host := os.Getenv("LISTEN_HOST")
	switch host {
	case "":
		host = "127.0.0.1"
	case "127.0.0.1", "0.0.0.0":
	default:
		return config{}, errors.New("LISTEN_HOST must be 127.0.0.1 or 0.0.0.0")
	}
	return config{address: net.JoinHostPort(host, strconv.Itoa(number)), database: database}, nil
}

func run(ctx context.Context) error {
	cfg, err := readConfig()
	if err != nil {
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg.database)
	if err != nil {
		return errors.New("could not initialize database pool")
	}
	defer pool.Close()
	handler, err := newApplicationHandler(pool)
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", cfg.address)
	if err != nil {
		return fmt.Errorf("could not listen on %s: %w", cfg.address, err)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	serverErrors := make(chan error, 1)
	go func() { serverErrors <- server.Serve(listener) }()
	log.Printf("listening on http://%s", cfg.address)

	select {
	case err := <-serverErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("HTTP server stopped: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			server.Close()
			return fmt.Errorf("could not finish HTTP requests: %w", err)
		}
		return nil
	}
}

func newApplicationHandler(pool *pgxpool.Pool) (http.Handler, error) {
	auth, err := newAuth(pool)
	if err != nil {
		return nil, err
	}
	mux := newMux(pool.Ping)
	auth.register(mux)
	registerInventoryRoutes(mux, pool, auth.require)
	return mux, nil
}

func newHandler(ping func(context.Context) error) http.Handler {
	return newMux(ping)
}

func newMux(ping func(context.Context) error) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		status, body := http.StatusOK, "{\"status\":\"ok\"}\n"
		if err := ping(ctx); err != nil {
			status, body = http.StatusServiceUnavailable, "{\"status\":\"unavailable\"}\n"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(status)
		io.WriteString(w, body)
	})
	return mux
}

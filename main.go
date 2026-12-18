// etsy-to-bambuddy puts paid Etsy orders on the Bambuddy print queue.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print the version and exit")
	healthcheck := flag.Bool("healthcheck", false, "ask the running bridge whether it is healthy and exit")
	flag.Parse()
	var err error
	switch {
	case *showVersion:
		fmt.Println(version)
	case *healthcheck:
		err = checkHealth(env("LISTEN_ADDR", "127.0.0.1:8080"))
	default:
		err = run()
	}
	if err != nil {
		slog.Error("etsy-to-bambuddy stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel})))
	store, err := openStore(cfg.StateDir)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	etsy := newEtsy(cfg, store)
	bridge := newBridge(cfg, etsy, newBambuddy(cfg), newNotifier(cfg.HAWebhookURL))
	wake := make(chan struct{}, 1)
	srv := &http.Server{Handler: newHandler(bridge, etsy, wake), ReadTimeout: 10 * time.Second, WriteTimeout: time.Minute}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return err
	}
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("web server stopped", "error", err)
			stop()
		}
	}()
	slog.Info("started", "version", version, "poll_interval", cfg.PollInterval.String(), "manual_start", cfg.ManualStart)
	bridge.Run(ctx, wake)

	slog.Info("stopping")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(sctx)
}

func checkHealth(addr string) error {
	hc := http.Client{Timeout: 3 * time.Second}
	resp, err := hc.Get("http://" + addr + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unhealthy: HTTP %d", resp.StatusCode)
	}
	return nil
}

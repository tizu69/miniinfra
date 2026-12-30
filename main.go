package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/moby/moby/client"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	moby, err := client.New(client.FromEnv)
	if err != nil {
		panic(err)
	}
	defer moby.Close()

	cwd, err := filepath.Abs(".")
	if err != nil {
		panic(err)
	}

	cfgPath := filepath.Join(cwd, "miniinfra.toml")
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		panic(err)
	}

	daemon := NewDaemon(moby, cfg, cfgPath)
	daemonDone := make(chan struct{})
	if err := daemon.EnsureNetwork(ctx); err != nil {
		panic(err)
	}

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				if err := daemon.Reload(ctx); err != nil {
					slog.Error("reload failed", "err", err)
				} else {
					slog.Info("config reloaded")
				}
			}
		}
	}()

	go func() {
		server := &http.Server{
			Addr: ":8080", Handler: daemon,
			BaseContext: func(_ net.Listener) context.Context { return ctx },
		}
		go func() {
			<-ctx.Done()
			<-daemonDone // we wait for it to close
			server.Close()
		}()
		slog.Info("listening", "addr", server.Addr)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			panic(err)
		}
	}()

	if err := daemon.Run(ctx); err != nil {
		panic(err)
	}
	close(daemonDone)
}

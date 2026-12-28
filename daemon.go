package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type Daemon struct {
	moby *client.Client

	mu     sync.RWMutex
	apps   []*App
	states map[string]AppState
}

func NewDaemon(moby *client.Client) *Daemon {
	return &Daemon{
		moby: moby,

		apps:   []*App{},
		states: map[string]AppState{},
	}
}

func (d *Daemon) EnsureNetwork(ctx context.Context) error {
	if _, err := d.moby.NetworkInspect(ctx, "miniinfra", client.NetworkInspectOptions{}); err == nil {
		return nil
	}
	_, err := d.moby.NetworkCreate(ctx, "miniinfra", client.NetworkCreateOptions{})
	return err
}

// Run may block up to 30 seconds after the context is canceled.
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.reconcileAll(ctx); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			slog.Info("shutting down containers, please wait up to 30 seconds")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			var errs []error
			for _, app := range d.apps {
				errs = append(errs, d.stop(ctx, app))
			}
			return errors.Join(errs...)
		case <-time.After(10 * time.Second):
			if err := d.reconcileAll(ctx); err != nil {
				slog.Error("reconciliation failed", "error", err)
			}
		}
	}
}

func (d *Daemon) stop(ctx context.Context, app *App) error {
	if _, err := d.moby.ContainerStop(ctx, app.Name, client.ContainerStopOptions{}); err != nil {
		return err
	}
	_, err := d.moby.ContainerRemove(ctx, app.Name, client.ContainerRemoveOptions{})
	return err
}

func (d *Daemon) reconcileAll(ctx context.Context) error {
	var errs []error
	for _, app := range d.apps {
		errs = append(errs, d.reconcile(ctx, app))
	}
	return errors.Join(errs...)
}

func (d *Daemon) reconcile(ctx context.Context, app *App) error {
	res, err := d.moby.ContainerInspect(ctx, app.Name, client.ContainerInspectOptions{})
	switch {
	case err != nil && err.Error() == "Error response from daemon: No such container: "+app.Name:
		slog.Info("reconciling", "app", app.Name, "action", "not found, build")
		return d.launch(ctx, app)
	case err != nil:
		slog.Info("reconciling", "app", app.Name, "action", "inspect failed", "err", err)
		return fmt.Errorf("inspect: %w", err)
	case res.Container.State.Running:
		return nil
	}
	slog.Info("reconciling", "app", app.Name, "action", "start")
	_, err = d.moby.ContainerStart(ctx, res.Container.ID, client.ContainerStartOptions{})
	return err
}

func (d *Daemon) launch(ctx context.Context, a *App) error {
	d.setState(a.Name, AppState{Launching: true})
	if err := d.build(ctx, a); err != nil {
		return err
	}
	if err := d.deploy(ctx, a); err != nil {
		return err
	}

	res, err := d.moby.ContainerInspect(ctx, a.Name, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(res.Container.NetworkSettings.Networks["miniinfra"].IPAddress.String(),
		strconv.Itoa(a.Port))
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			d.setState(a.Name, AppState{Addr: addr})
			return c.Close()
		}
		select {
		case <-ctx.Done():
			slog.Info("app startup timed out", "app", a.Name)
			d.setState(a.Name, AppState{})
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

type AppState struct {
	Addr      string
	Launching bool
}

func (d *Daemon) state(app string) AppState {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.states[app]
}

func (d *Daemon) setState(app string, state AppState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.states[app] = state
}

type App struct {
	Name, Dir             string
	Port                  int
	BaseImage, Build, Run string
	MaxMB, MaxCPU         int
}

func (a *App) Tag() string { return "miniinfra/" + a.Name + ":dev" }
func (a *App) Dockerfile() string {
	return dedent(`
		FROM %s
		WORKDIR /app
		COPY . .
		RUN %s
		CMD %s
	`, a.BaseImage, a.Build, a.Run)
}

func (d *Daemon) build(ctx context.Context, a *App) error {
	cmd := exec.CommandContext(ctx, "docker", "build", "-t", a.Tag(), "-f", "-", a.Dir)
	cmd.Stdin = strings.NewReader(a.Dockerfile())
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build %s: %v", a.Tag(), err)
	}
	return nil
}

func (d *Daemon) deploy(ctx context.Context, a *App) error {
	_, _ = d.moby.ContainerRemove(ctx, a.Name, client.ContainerRemoveOptions{Force: true})
	res, err := d.moby.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:  a.Name,
		Image: a.Tag(),
		HostConfig: &container.HostConfig{
			NetworkMode: "miniinfra",

			Memory:     int64(a.MaxMB) * 1024 * 1024,
			MemorySwap: int64(a.MaxMB) * 1024 * 1024,
			CPUQuota:   int64(a.MaxCPU) * 1000,
			CPUPeriod:  100000,
		},
	})
	if err != nil {
		return fmt.Errorf("create %s: %v", a.Name, err)
	}
	if _, err := d.moby.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start %s: %v", a.Name, err)
	}
	return nil
}

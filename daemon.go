package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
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

func (d *Daemon) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, app := range d.apps {
		wg.Go(func() { d.supervise(ctx, app) })
	}
	<-ctx.Done()
	wg.Wait()

	slog.Info("shutting down containers, please wait up to 30 seconds")
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	errs := make([]error, len(d.apps))
	for i, app := range d.apps {
		wg.Go(func() {
			if err := d.stop(stopCtx, app); !cerrdefs.IsNotFound(err) {
				errs[i] = err
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (d *Daemon) stop(ctx context.Context, app *App) error {
	if _, err := d.moby.ContainerStop(ctx, app.Name, client.ContainerStopOptions{}); err != nil {
		return err
	}
	_, err := d.moby.ContainerRemove(ctx, app.Name, client.ContainerRemoveOptions{})
	return err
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

	MaxMB    int
	MaxCores float64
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
			CPUQuota:   int64(a.MaxCores * 100000),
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

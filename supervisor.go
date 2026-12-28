package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

const (
	checkEvery      = 5 * time.Second
	checkTimeout    = 3 * time.Second
	startTimeout    = 30 * time.Second
	stableAfter     = time.Minute
	maxHealthChecks = 3
	maxRunAttempts  = 5
)

var healthClient = &http.Client{
	Timeout:       checkTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func ping(ctx context.Context, addr string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/", nil)
	if err != nil {
		return err
	}
	res, err := healthClient.Do(req)
	if err != nil {
		return err
	}
	return res.Body.Close()
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (d *Daemon) supervise(ctx context.Context, a *App) {
	attempts := 0
	for ctx.Err() == nil {
		d.setState(a.Name, AppState{Launching: true})
		addr, err := d.start(ctx, a)
		if err == nil {
			d.setState(a.Name, AppState{Addr: addr})
			since := time.Now()
			err = d.watch(ctx, a, addr)
			if time.Since(since) >= stableAfter {
				attempts = 0
			}
		}
		if ctx.Err() != nil {
			return
		}

		attempts++
		slog.Error("app failed", "app", a.Name, "attempt", attempts, "err", err)
		// a hung container still counts as running, stop it explicitly
		if _, err := d.moby.ContainerStop(ctx, a.Name, client.ContainerStopOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
			slog.Error("stop failed", "app", a.Name, "err", err)
		}
		if attempts >= maxRunAttempts {
			break
		}
		if sleep(ctx, time.Second<<attempts) != nil {
			return
		}
	}
	d.setState(a.Name, AppState{})
}

func (d *Daemon) start(ctx context.Context, a *App) (string, error) {
	res, err := d.moby.ContainerInspect(ctx, a.Name, client.ContainerInspectOptions{})
	switch {
	case cerrdefs.IsNotFound(err):
		if err := d.build(ctx, a); err != nil {
			return "", err
		}
		if err := d.deploy(ctx, a); err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	case !res.Container.State.Running:
		if _, err := d.moby.ContainerStart(ctx, res.Container.ID, client.ContainerStartOptions{}); err != nil {
			return "", err
		}
	}

	res, err = d.moby.ContainerInspect(ctx, a.Name, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	ep, ok := res.Container.NetworkSettings.Networks["miniinfra"]
	if !ok || !ep.IPAddress.IsValid() {
		return "", errors.New("container has no address on miniinfra")
	}
	addr := net.JoinHostPort(ep.IPAddress.String(), strconv.Itoa(a.Port))

	ctx, cancel := context.WithTimeoutCause(ctx, startTimeout,
		fmt.Errorf("startup timed out after %s", startTimeout))
	defer cancel()
	for {
		err := ping(ctx, addr)
		if err == nil {
			return addr, nil
		}
		if sleep(ctx, 500*time.Millisecond) != nil {
			return "", fmt.Errorf("startup timed out: %w", err)
		}
	}
}

func (d *Daemon) watch(ctx context.Context, a *App, addr string) error {
	failures := 0
	for {
		if err := sleep(ctx, checkEvery); err != nil {
			return err
		}
		res, err := d.moby.ContainerInspect(ctx, a.Name, client.ContainerInspectOptions{})
		switch {
		case cerrdefs.IsNotFound(err):
			return err
		case err != nil: // docker skill issues aren't the apps fault
			slog.Warn("inspect failed", "app", a.Name, "err", err)
			continue
		case !res.Container.State.Running:
			return fmt.Errorf("exited: code %d, OOM killed: %t",
				res.Container.State.ExitCode, res.Container.State.OOMKilled)
		}
		if err := ping(ctx, addr); err == nil {
			failures = 0
		} else if failures++; failures >= maxHealthChecks {
			return fmt.Errorf("unresponsive: %w", err)
		}
	}
}

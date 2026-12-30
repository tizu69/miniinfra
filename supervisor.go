package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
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

func (d *Daemon) supervise(ctx context.Context, cfg *Config, a *App, ready <-chan string) {
	d.mu.RLock()
	good := a.RuntimeState.GoodCommit
	d.mu.RUnlock()
	var commit string
	select {
	case commit = <-ready:
	case <-ctx.Done():
		return
	}

	attempts := 0
	for ctx.Err() == nil {
		addr, name, err := d.start(ctx, a, commit) // build + deploy + wait for ping
		if err == nil {
			old := d.state(a.Name).container
			d.setState(a.Name, AppState{Addr: addr, Commit: commit, container: name})
			if a.UpdateStop == AppUpdateStopZeroDownTime && old != "" && old != name {
				if err := d.stopContainer(ctx, old); err != nil {
					slog.Warn("stop old container failed", "app", a.Name, "container", old, "err", err)
				}
			}
			wctx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- d.watch(wctx, a, name, addr) }()

			stable := time.After(stableAfter)
			next := ""
			for next == "" && err == nil {
				select {
				case <-stable:
					good, attempts = commit, 0
					d.saveGoodCommit(cfg, a, commit)
				case next = <-ready:
					cancel()
					<-done
				case err = <-done:
					if ctx.Err() == nil {
						if stopErr := d.stopContainer(ctx, name); stopErr != nil {
							slog.Error("stop failed", "app", a.Name, "container", name, "err", stopErr)
						}
						d.setState(a.Name, AppState{})
					}
				}
			}
			cancel()
			if next != "" {
				commit, attempts = next, 0
				continue
			}
		}
		if ctx.Err() != nil {
			return
		}

		attempts++
		slog.Error("app failed", "app", a.Name, "commit", commit, "err", err)

		var retry <-chan time.Time // nil = only a new release wakes us
		if attempts < maxRunAttempts {
			retry = time.After(time.Second << attempts)
		} else if good != "" && commit != good {
			commit, attempts = good, 0 // automatic rollback
			continue
		} else {
			d.setState(a.Name, AppState{})
		}
		select {
		case commit = <-ready:
			attempts = 0
		case <-retry:
		case <-ctx.Done():
			return
		}
	}
}

func (d *Daemon) watch(ctx context.Context, a *App, name, addr string) error {
	failures := 0
	for {
		if err := sleep(ctx, checkEvery); err != nil {
			return err
		}
		res, err := d.moby.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
		switch {
		case cerrdefs.IsNotFound(err):
			return err
		case err != nil: // docker skill issues aren't the apps fault
			slog.Warn("inspect failed", "app", a.Name, "container", name, "err", err)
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

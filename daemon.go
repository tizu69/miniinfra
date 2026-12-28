package main

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/go-archive"
	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/moby/patternmatcher/ignorefile"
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

	MaxMB, MaxBuildMB int
	MaxCores          float64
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

func collectIgnorePatterns(dir string, ignorefiles ...string) ([]string, error) {
	var excludes []string
	for _, path := range ignorefiles {
		f, err := os.Open(filepath.Join(dir, path))
		switch {
		case err == nil:
			patterns, err := ignorefile.ReadAll(f)
			f.Close()
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", path, err)
			}
			excludes = append(excludes, patterns...)
		case !errors.Is(err, os.ErrNotExist):
			return nil, err
		}
	}
	return excludes, nil
}

func (d *Daemon) build(ctx context.Context, a *App) error {
	excludes, err := collectIgnorePatterns(a.Dir, ".dockerignore", ".miniinfraignore", ".infraignore")
	if err != nil {
		return fmt.Errorf("collect ignore patterns: %w", err)
	}

	src, err := archive.TarWithOptions(a.Dir, &archive.TarOptions{ExcludePatterns: excludes})
	if err != nil {
		return fmt.Errorf("archive %s: %w", a.Dir, err)
	}

	const dockerfile = ".miniinfra.Dockerfile"
	body := archive.ReplaceFileTarWrapper(src, map[string]archive.TarModifierFunc{
		dockerfile: func(string, *tar.Header, io.Reader) (*tar.Header, []byte, error) {
			return &tar.Header{Typeflag: tar.TypeReg, Mode: 0o600}, []byte(a.Dockerfile()), nil
		},
	})
	defer body.Close()

	res, err := d.moby.ImageBuild(ctx, body, client.ImageBuildOptions{
		Tags:        []string{a.Tag()},
		Dockerfile:  dockerfile,
		Version:     build.BuilderV1,
		Remove:      true,
		ForceRemove: true,
		Memory:      int64(a.MaxBuildMB) * 1024 * 1024,
		MemorySwap:  int64(a.MaxBuildMB) * 1024 * 1024,
		CPUQuota:    int64(a.MaxCores * 100000),
		CPUPeriod:   100000,
	})
	if err != nil {
		return fmt.Errorf("build %s: %w", a.Tag(), err)
	}
	defer res.Body.Close()

	// build failures arrive in the stream as json?? who designed this api guh
	dec := json.NewDecoder(res.Body)
	for {
		var msg struct {
			Stream      string `json:"stream"`
			ErrorDetail *struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&msg); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("build %s: %w", a.Tag(), err)
		}
		if msg.ErrorDetail != nil {
			return fmt.Errorf("build %s: %s", a.Tag(), msg.ErrorDetail.Message)
		}
		slog.Info("build", "msg", msg.Stream)
	}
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

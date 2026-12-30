package main

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/go-archive"
	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
)

type Daemon struct {
	moby    *client.Client
	cfgPath string

	cfgMu     sync.RWMutex
	cfg       *Config
	reloadMu  sync.Mutex
	rootCtx   context.Context
	cancelRun context.CancelFunc
	runDone   chan struct{}

	mu     sync.RWMutex
	states map[string]AppState
}

func NewDaemon(moby *client.Client, cfg *Config, cfgPath string) *Daemon {
	return &Daemon{
		moby:    moby,
		cfg:     cfg,
		cfgPath: cfgPath,
		states:  map[string]AppState{},
	}
}

func (d *Daemon) config() *Config {
	d.cfgMu.RLock()
	defer d.cfgMu.RUnlock()
	return d.cfg
}

func (d *Daemon) saveGoodCommit(cfg *Config, a *App, commit string) {
	d.cfgMu.Lock()
	defer d.cfgMu.Unlock()
	if d.cfg != cfg || a.RuntimeState.GoodCommit == commit {
		return
	}
	updated := cfg.withGoodCommit(a.Name, commit)
	if err := SaveConfig(d.cfgPath, updated); err != nil {
		slog.Error("save config failed", "app", a.Name, "commit", commit, "err", err)
		return
	}
	d.cfg = updated
	slog.Info("saved good commit", "app", a.Name, "commit", commit)
}

// Reload reads miniinfra.toml from disk and applies it without restarting
// the containers it manages
func (d *Daemon) Reload(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()

	d.cfgMu.RLock()
	b, err := os.ReadFile(d.cfgPath)
	d.cfgMu.RUnlock()
	if err != nil {
		return err
	}
	cfg, err := ParseConfig(b)
	if err != nil {
		return err
	}
	d.cfgMu.Lock()
	old := d.cfg
	d.cfg = cfg
	d.cfgMu.Unlock()
	d.applyConfigLocked(ctx, old, cfg)
	return nil
}

func (d *Daemon) SaveConfigObj(ctx context.Context, cfg *Config) error {
	ctx = context.WithoutCancel(ctx)
	if err := cfg.Validate(); err != nil {
		return err
	}
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()

	d.cfgMu.Lock()
	old := d.cfg
	err := SaveConfig(d.cfgPath, cfg)
	if err == nil {
		d.cfg = cfg
	}
	d.cfgMu.Unlock()
	if err != nil {
		return err
	}
	d.applyConfigLocked(ctx, old, cfg)
	return nil
}

func (d *Daemon) applyConfigLocked(ctx context.Context, old, cfg *Config) {
	if d.rootCtx != nil {
		ctx = d.rootCtx
	}
	if d.cancelRun != nil {
		d.cancelRun()
	}
	if d.runDone != nil {
		<-d.runDone
	}
	if old != nil {
		stopCtx, stopCancel := context.WithTimeoutCause(ctx, 30*time.Second,
			errors.New("timed out stopping obsolete containers"))
		d.reconcile(stopCtx, old, cfg)
		stopCancel()
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	wg := d.startApps(runCtx, cfg)
	go func() { wg.Wait(); close(done) }()
	d.cancelRun, d.runDone = cancel, done
}

func (d *Daemon) startConfig(ctx context.Context) {
	d.reloadMu.Lock()
	defer d.reloadMu.Unlock()
	d.rootCtx = ctx
	d.applyConfigLocked(ctx, nil, d.config())
}

// reconcile stops containers that the new config no longer owns
func (d *Daemon) reconcile(ctx context.Context, old, new *Config) {
	keep := map[string]bool{}
	for _, a := range new.Apps {
		if a.RuntimeState.Disabled {
			continue
		}
		for _, name := range a.containers() {
			keep[name] = true
		}
	}
	var wg sync.WaitGroup
	for _, a := range old.Apps {
		for _, name := range a.containers() {
			if keep[name] {
				continue
			}
			wg.Go(func() {
				if err := d.stopContainer(ctx, name); err != nil && !cerrdefs.IsNotFound(err) {
					slog.Warn("stop obsolete container failed", "app", a.Name, "container", name, "err", err)
				}
			})
		}
	}
	wg.Wait()
}

func (d *Daemon) EnsureNetwork(ctx context.Context) error {
	if _, err := d.moby.NetworkInspect(ctx, "miniinfra", client.NetworkInspectOptions{}); err == nil {
		return nil
	}
	_, err := d.moby.NetworkCreate(ctx, "miniinfra", client.NetworkCreateOptions{})
	return err
}

func (d *Daemon) Run(ctx context.Context) error {
	d.startConfig(ctx)
	<-ctx.Done()

	d.reloadMu.Lock()
	cancelRun, runDone := d.cancelRun, d.runDone
	d.reloadMu.Unlock()
	cancelRun()
	<-runDone

	slog.Info("shutting down containers, please wait up to 30 seconds")
	stopCtx, cancel := context.WithTimeoutCause(context.Background(), 30*time.Second,
		errors.New("timed out waiting for containers to stop"))
	defer cancel()
	cfg := d.config()
	errs := make([]error, len(cfg.Apps))
	var wg sync.WaitGroup
	for i, app := range cfg.Apps {
		wg.Go(func() { errs[i] = d.stop(stopCtx, app) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (d *Daemon) startApps(ctx context.Context, cfg *Config) *sync.WaitGroup {
	var wg sync.WaitGroup
	for _, app := range cfg.Apps {
		if app.RuntimeState.Disabled {
			slog.Info("app disabled", "app", app.Name)
			sctx, scancel := context.WithTimeoutCause(ctx, 30*time.Second,
				errors.New("timed out stopping disabled app"))
			err := d.stop(sctx, app)
			scancel()
			if err != nil {
				slog.Warn("stop disabled app failed", "app", app.Name, "err", err)
			}
			d.setState(app.Name, AppState{})
			continue
		}
		if s := d.state(app.Name); s.container != "" && !slices.Contains(app.containers(), s.container) {
			d.setState(app.Name, AppState{})
		}
		ready := make(chan string, 1)
		wg.Go(func() { d.poll(ctx, app, ready) })
		wg.Go(func() { d.supervise(ctx, cfg, app, ready) })
	}
	return &wg
}

// containers lists every container name the app may own.
func (a *App) containers() []string {
	base := a.DockerName("")
	if a.UpdateStop == AppUpdateStopZeroDownTime {
		return []string{base, a.DockerName(base)}
	}
	return []string{base}
}

func (d *Daemon) stop(ctx context.Context, app *App) error {
	var errs []error
	for _, name := range app.containers() {
		if err := d.stopContainer(ctx, name); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (d *Daemon) stopContainer(ctx context.Context, name string) error {
	if name == "" {
		return nil
	}
	if _, err := d.moby.ContainerStop(ctx, name, client.ContainerStopOptions{}); err != nil && !cerrdefs.IsNotFound(err) {
		return err
	}
	_, err := d.moby.ContainerRemove(ctx, name, client.ContainerRemoveOptions{})
	if cerrdefs.IsNotFound(err) {
		return nil
	}
	return err
}

type AppState struct {
	Addr      string
	Launching bool
	Commit    string // commit being deployed, or the one currently running
	container string // name of the container currently owned by the app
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

func (d *Daemon) setLaunching(app, commit string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.states[app]
	s.Addr = ""
	s.Launching = true
	s.Commit = commit
	d.states[app] = s
}

func (d *Daemon) build(ctx context.Context, a *App, commit string) error {
	ctx, cancel := context.WithTimeoutCause(ctx, time.Duration(a.Build.MaxSecs)*time.Second,
		fmt.Errorf("build timeout expired after %d seconds", a.Build.MaxSecs))
	defer cancel()

	src, err := gitContext(ctx, a, commit)
	if err != nil {
		return fmt.Errorf("git context %s: %w", commit, err)
	}

	const dockerfile = ".miniinfra.Dockerfile"
	body := archive.ReplaceFileTarWrapper(src, map[string]archive.TarModifierFunc{
		dockerfile: func(string, *tar.Header, io.Reader) (*tar.Header, []byte, error) {
			return &tar.Header{Typeflag: tar.TypeReg, Mode: 0o600}, []byte(a.Dockerfile()), nil
		},
	})
	defer body.Close()

	res, err := d.moby.ImageBuild(ctx, body, client.ImageBuildOptions{
		Tags:        []string{a.Tag(commit)},
		Dockerfile:  dockerfile,
		Version:     build.BuilderV1,
		Remove:      true,
		ForceRemove: true,
		Memory:      int64(a.Build.MaxMB) * 1024 * 1024,
		MemorySwap:  int64(a.Build.MaxMB) * 1024 * 1024,
		CPUQuota:    int64(a.Run.MaxCores * 100000),
		CPUPeriod:   100000,
	})
	if err != nil {
		return fmt.Errorf("build %s: %w", a.Tag(commit), err)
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
			return fmt.Errorf("build %s: %w", a.Tag(commit), err)
		}
		if msg.ErrorDetail != nil {
			return fmt.Errorf("build %s: %s", a.Tag(commit), msg.ErrorDetail.Message)
		}
		slog.Info("build", "msg", msg.Stream)
	}
}

func (d *Daemon) start(ctx context.Context, a *App, commit string) (string, string, error) {
	old := d.state(a.Name).container

	// zerodowntime may still have downtime if the container is stopped alr
	if a.UpdateStop == AppUpdateStopZeroDownTime && old == "" {
		d.setLaunching(a.Name, commit)
	}

	if a.UpdateStop == AppUpdateStopBeforeBuilding {
		d.setLaunching(a.Name, commit)
		if err := d.stopContainer(ctx, old); err != nil {
			return "", "", err
		}
	}

	if err := d.ensureImage(ctx, a, commit); err != nil {
		return "", "", err
	}

	name := a.DockerName(old)
	if a.UpdateStop != AppUpdateStopZeroDownTime {
		d.setLaunching(a.Name, commit)
	}
	if err := d.stopContainer(ctx, name); err != nil {
		return "", "", err
	}

	addr, err := d.deploy(ctx, a, commit, name)
	if err != nil {
		_ = d.stopContainer(ctx, name)
		if a.UpdateStop != AppUpdateStopZeroDownTime {
			d.setState(a.Name, AppState{})
		}
		return "", "", err
	}
	return addr, name, nil
}

func (d *Daemon) persistMounts(a *App) ([]mount.Mount, error) {
	base := filepath.Join(filepath.Dir(d.cfgPath), "miniinfra-data", a.Name)
	var mounts []mount.Mount
	for _, p := range a.Persist {
		host := filepath.Join(base, filepath.FromSlash(strings.TrimPrefix(p, "/")))
		if err := os.MkdirAll(host, 0o755); err != nil {
			return nil, fmt.Errorf("persist dir %s: %w", host, err)
		}
		slog.Info("persist", "app", a.Name, "container", p, "host", host)
		mounts = append(mounts, mount.Mount{
			Type:        mount.TypeBind,
			Source:      host,
			Target:      p,
			BindOptions: &mount.BindOptions{CreateMountpoint: true},
		})
	}
	return mounts, nil
}

func (d *Daemon) deploy(ctx context.Context, a *App, commit, name string) (string, error) {
	mounts, err := d.persistMounts(a)
	if err != nil {
		return "", err
	}
	res, err := d.moby.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:  name,
		Image: a.Tag(commit),
		HostConfig: &container.HostConfig{
			NetworkMode: "miniinfra",
			Mounts:      mounts,

			Memory:     int64(a.Run.MaxMB) * 1024 * 1024,
			MemorySwap: int64(a.Run.MaxMB) * 1024 * 1024,
			CPUQuota:   int64(a.Run.MaxCores * 100000),
			CPUPeriod:  100000,
		},
	})
	if err != nil {
		return "", fmt.Errorf("create %s: %w", name, err)
	}
	if _, err := d.moby.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return "", fmt.Errorf("start %s: %w", name, err)
	}

	insp, err := d.moby.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	ep, ok := insp.Container.NetworkSettings.Networks["miniinfra"]
	if !ok || !ep.IPAddress.IsValid() {
		return "", errors.New("container has no address on miniinfra")
	}
	addr := net.JoinHostPort(ep.IPAddress.String(), strconv.Itoa(a.Port))

	ctx, cancel := context.WithTimeout(ctx, startTimeout)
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

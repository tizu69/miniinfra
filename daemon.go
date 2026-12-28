package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

type Daemon struct {
	db   *sql.DB
	moby *client.Client

	apps []*App
}

func NewDaemon(db *sql.DB, moby *client.Client) *Daemon {
	return &Daemon{
		db:   db,
		moby: moby,

		apps: []*App{},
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
	for _, app := range d.apps {
		tag := app.Tag()
		if err := d.build(ctx, app, tag); err != nil {
			return err
		}
		if err := d.deploy(ctx, d.moby, app, tag); err != nil {
			return err
		}
	}
	return nil
}

type App struct {
	Name, Dir string

	BaseImage, Build, Run string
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

func (d *Daemon) build(ctx context.Context, a *App, tag string) error {
	cmd := exec.CommandContext(ctx, "docker", "build", "-t", tag, "-f", "-", a.Dir)
	cmd.Stdin = strings.NewReader(a.Dockerfile())
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build %s: %v", tag, err)
	}
	return nil
}

func (d *Daemon) deploy(ctx context.Context, moby *client.Client, a *App, tag string) error {
	_, _ = moby.ContainerRemove(ctx, a.Name, client.ContainerRemoveOptions{Force: true})
	res, err := moby.ContainerCreate(ctx, client.ContainerCreateOptions{
		Name:  a.Name,
		Image: tag,
		HostConfig: &container.HostConfig{
			NetworkMode:   "miniinfra",
			RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped},
		},
	})
	if err != nil {
		return fmt.Errorf("create %s: %v", a.Name, err)
	}
	if _, err := moby.ContainerStart(ctx, res.ID, client.ContainerStartOptions{}); err != nil {
		return fmt.Errorf("start %s: %v", a.Name, err)
	}
	return nil
}

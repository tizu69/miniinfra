package main

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/go-git/go-git/v6/plumbing"
)

type Config struct {
	Apps []*App `toml:"app"`
}

func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		c := &Config{
			Apps: []*App{
				{
					Name: "testing", Port: 80,
					UpdateStop: AppUpdateStopBeforeStarting,
					Git: AppGit{
						Remote: "git@github.com:tizu69/miniinfra",
						Dir:    "./testing",
					},
					Build: AppBuild{
						Image: "golang:1", Command: "go build -o /bin/app .",
						MaxMB: 512, MaxSecs: 30,
					},
					Run: AppRun{
						Command: "/bin/app", MaxMB: 1024, MaxCores: 1.25,
					},
					Env: map[string]string{
						"FOO": "bar",
					},
					Persist: []string{},
				},
			},
		}
		if err := c.Validate(); err != nil {
			return nil, err
		}
		return c, SaveConfig(path, c)
	}
	if err != nil {
		return nil, err
	}
	return ParseConfig(b)
}

func ParseConfig(b []byte) (*Config, error) {
	var c Config
	if err := toml.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func SaveConfig(path string, c *Config) error {
	var b strings.Builder
	if err := toml.NewEncoder(&b).Encode(c); err != nil {
		return err
	}
	return writeFileAtomic(path, []byte(b.String()))
}

func writeFileAtomic(path string, b []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), "miniinfra-*.toml")
	if err != nil {
		return err
	}
	name := f.Name()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

func (c *Config) withGoodCommit(name, commit string) *Config {
	clone := *c
	clone.Apps = slices.Clone(c.Apps)
	for i, a := range clone.Apps {
		if a.Name == name {
			ac := *a
			ac.RuntimeState.GoodCommit = commit
			clone.Apps[i] = &ac
			break
		}
	}
	return &clone
}

func (c *Config) Validate() error {
	var errs []error
	for _, a := range c.Apps {
		if a.Name == "" || strings.ContainsAny(a.Name, "/\\. ") {
			errs = append(errs, fmt.Errorf("%s: invalid name", a.Name))
		}
		switch a.UpdateStop {
		case "":
			a.UpdateStop = AppUpdateStopBeforeStarting
		case AppUpdateStopBeforeBuilding, AppUpdateStopBeforeStarting, AppUpdateStopZeroDownTime:
		default:
			errs = append(errs, fmt.Errorf("%s: invalid update-stop %q (must be one of %q, %q, %q)", a.Name, a.UpdateStop,
				AppUpdateStopBeforeBuilding, AppUpdateStopBeforeStarting, AppUpdateStopZeroDownTime))
		}
		if v, err := normalizeCommit("commit", a.Git.Commit); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Name, err))
		} else {
			a.Git.Commit = v
		}
		if v, err := normalizeCommit("good-commit", a.RuntimeState.GoodCommit); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", a.Name, err))
		} else {
			a.RuntimeState.GoodCommit = v
		}
		var persist []string
		for _, p := range a.Persist {
			if !path.IsAbs(p) {
				errs = append(errs, fmt.Errorf("%s: persist path must be absolute: %q", a.Name, p))
				continue
			}
			p = path.Clean(p)
			if p == "/" {
				errs = append(errs, fmt.Errorf("%s: cannot persist root path", a.Name))
				continue
			}
			if !slices.Contains(persist, p) {
				persist = append(persist, p)
			}
		}
		a.Persist = persist
	}
	return errors.Join(errs...)
}

func normalizeCommit(field, v string) (string, error) {
	if v == "" {
		return "", nil
	}
	if !plumbing.IsHash(v) {
		return "", fmt.Errorf("%s must be a full hash: %q", field, v)
	}
	return strings.ToLower(v), nil
}

type App struct {
	Name string `toml:"name"`
	Port int    `toml:"port"`

	UpdateStop AppUpdateStop `toml:"update-stop"`

	Git          AppGit            `toml:"git"`
	Build        AppBuild          `toml:"build"`
	Run          AppRun            `toml:"run"`
	Env          map[string]string `toml:"env"`
	Persist      []string          `toml:"persist"` // list of paths to persist
	RuntimeState AppRuntimeState   `toml:"runtime-state"`
}

type AppGit struct {
	Remote string `toml:"remote"`
	Branch string `toml:"branch"` // empty = default branch
	Commit string `toml:"commit"` // empty = latest commit
	Dir    string `toml:"dir"`    // empty = root
}
type AppBuild struct {
	Image   string `toml:"image"`
	Command string `toml:"cmd"`
	MaxMB   int    `toml:"mb"`
	MaxSecs int    `toml:"secs"`
}
type AppRun struct {
	Command  string  `toml:"cmd"`
	MaxMB    int     `toml:"mb"`
	MaxCores float64 `toml:"cores"`
}
type AppRuntimeState struct {
	GoodCommit string `toml:"good-commit"`
	Disabled   bool   `toml:"disabled"`
}

type AppUpdateStop string

const (
	// stop the running container before building the new one
	AppUpdateStopBeforeBuilding AppUpdateStop = "before-building"
	// stop the running container before starting the new one
	AppUpdateStopBeforeStarting AppUpdateStop = "before-starting"
	// stop the running container after starting the new one.
	// proxy will switch to the new one once it's ready
	AppUpdateStopZeroDownTime AppUpdateStop = "zero-downtime"
)

func (a *App) DockerName(old string) string {
	base := "miniinfra-" + a.Name
	if a.UpdateStop != AppUpdateStopZeroDownTime {
		return base
	}
	if old == base+"-a" {
		return base + "-b"
	}
	return base + "-a"
}
func (a *App) Tag(commit string) string { return "miniinfra/" + a.Name + ":" + commit }
func (a *App) Dockerfile() string {
	var env strings.Builder
	for k, v := range a.Env {
		env.WriteString("ENV ")
		env.WriteString(k)
		env.WriteString("=")
		env.WriteString(v)
		env.WriteString("\n")
	}
	return dedent(`
		FROM %s
		WORKDIR /app
		COPY . .
		RUN %s
		%s
		CMD %s
	`, a.Build.Image, a.Build.Command, env.String(), a.Run.Command)
}

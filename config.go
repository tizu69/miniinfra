package main

import (
	"os"
	"path/filepath"

	"github.com/BurntSushi/toml"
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
					Name: "testing", Dir: "./testing",
					Port: 80,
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
				},
			},
		}
		return c, SaveConfig(path, c)
	}
	if err != nil {
		return nil, err
	}
	var c Config
	if err := toml.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func SaveConfig(path string, c *Config) error {
	f, err := os.CreateTemp(filepath.Dir(path), "miniinfra-*.toml")
	if err != nil {
		return err
	}
	if err := toml.NewEncoder(f).Encode(c); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

type App struct {
	Name string `toml:"name"`
	Dir  string `toml:"dir"`
	Port int    `toml:"port"`

	Build AppBuild          `toml:"build"`
	Run   AppRun            `toml:"run"`
	Env   map[string]string `toml:"env"`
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

func (a *App) Tag() string { return "miniinfra/" + a.Name + ":dev" }
func (a *App) Dockerfile() string {
	env := ""
	for k, v := range a.Env {
		env += "ENV " + k + "=" + v + "\n"
	}
	return dedent(`
		FROM %s
		WORKDIR /app
		COPY . .
		RUN %s
		%s
		CMD %s
	`, a.Build.Image, a.Build.Command, env, a.Run.Command)
}

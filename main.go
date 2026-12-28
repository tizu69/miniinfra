package main

import (
	"context"
	"database/sql"
	"os/signal"
	"syscall"

	"github.com/moby/moby/client"
	_ "modernc.org/sqlite"
)

func main() {
	db, err := sql.Open("sqlite", "miniinfra.db")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	if err := db.Ping(); err != nil {
		panic(err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	moby, err := client.New(client.FromEnv)
	if err != nil {
		panic(err)
	}
	defer moby.Close()

	daemon := NewDaemon(db, moby)
	if err := daemon.EnsureNetwork(ctx); err != nil {
		panic(err)
	}

	daemon.apps = append(daemon.apps, &App{
		Name: "testing", Dir: "./testing",
		BaseImage: "golang:1", Build: "go build -o /bin/app .", Run: "/bin/app",
	})

	if err := daemon.Run(ctx); err != nil {
		panic(err)
	}
}

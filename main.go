package main

import (
	"context"
	"database/sql"
	"os/signal"
	"syscall"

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

	if err := NewDaemon(db).Run(ctx); err != nil {
		panic(err)
	}
}

package main

import (
	"context"
	"database/sql"
)

type Daemon struct {
	db *sql.DB
}

func NewDaemon(db *sql.DB) *Daemon {
	return &Daemon{
		db: db,
	}
}

func (d *Daemon) Run(ctx context.Context) error {
	return nil
}

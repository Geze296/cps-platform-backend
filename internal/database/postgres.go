package database

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

func NewPGPool(ctx context.Context, pgAddr string) (*pgxpool.Pool, error) {
	client, err := pgxpool.New(ctx, pgAddr)
	if err != nil {
		return nil, fmt.Errorf(err.Error())
	}

	if e := client.Ping(ctx); e != nil {
		return nil, err
	}
	return client, nil
}							
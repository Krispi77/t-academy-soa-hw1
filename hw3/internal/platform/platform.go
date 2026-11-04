package platform

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/jackc/pgx/v5/pgxpool"
)

func GetEnv(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func OpenDatabase(ctx context.Context, url, migrationsPath string) (*pgxpool.Pool, error) {
	if err := applyMigrations(migrationsPath, url); err != nil {
		return nil, err
	}
	pool, err := createPool(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := pingDatabase(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func applyMigrations(migrationsPath, databaseURL string) error {
	migration, err := migrate.New("file://"+migrationsPath, databaseURL)
	if err != nil {
		return fmt.Errorf("open migrations: %w", err)
	}
	migrationErr := migration.Up()
	sourceErr, databaseErr := migration.Close()
	if migrationErr != nil && migrationErr != migrate.ErrNoChange {
		return fmt.Errorf("migrate: %w", migrationErr)
	}
	if sourceErr != nil {
		return sourceErr
	}
	return databaseErr
}

func createPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	config.MaxConns = 10
	config.ConnConfig.RuntimeParams["timezone"] = "UTC"
	return pgxpool.NewWithConfig(ctx, config)
}

func pingDatabase(ctx context.Context, pool *pgxpool.Pool) error {
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return pool.Ping(pingCtx)
}

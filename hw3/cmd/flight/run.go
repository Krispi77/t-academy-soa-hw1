package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	pb "flightbooking/api/flightv1"
	"flightbooking/internal/flight"
	"flightbooking/internal/platform"
	"flightbooking/internal/rpc"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"
)

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	apiKey, err := getAPIKey()
	if err != nil {
		return err
	}

	database, err := openFlightDatabase(ctx)
	if err != nil {
		return err
	}
	defer database.Close()

	cache := createRedisClient()
	defer cache.Close()

	listener, err := listenForGRPC()
	if err != nil {
		return err
	}
	defer listener.Close()

	server := newFlightGRPCServer(apiKey, database, cache)
	go stopGRPCServer(ctx, server)

	slog.Info("Flight Service started", "address", listener.Addr().String())
	return server.Serve(listener)
}

func runMain() {
	if err := run(); err != nil {
		slog.Error("Flight Service stopped", "error", err)
		os.Exit(1)
	}
}

func getAPIKey() (string, error) {
	apiKey := os.Getenv("GRPC_API_KEY")
	if apiKey == "" {
		return "", errors.New("GRPC_API_KEY is required")
	}
	return apiKey, nil
}

func openFlightDatabase(ctx context.Context) (*pgxpool.Pool, error) {
	return platform.OpenDatabase(ctx, os.Getenv("DATABASE_URL"), platform.GetEnv("MIGRATIONS_DIR", "migrations/flight"))
}

func createRedisClient() *redis.Client {
	return redis.NewFailoverClient(&redis.FailoverOptions{
		MasterName:    platform.GetEnv("REDIS_MASTER_NAME", "mymaster"),
		SentinelAddrs: strings.Split(platform.GetEnv("REDIS_SENTINELS", "localhost:26379"), ","),
		DialTimeout:   time.Second,
		ReadTimeout:   time.Second,
		WriteTimeout:  time.Second,
		MaxRetries:    1,
	})
}

func listenForGRPC() (net.Listener, error) {
	return net.Listen("tcp", platform.GetEnv("GRPC_ADDR", ":50051"))
}

func newFlightGRPCServer(apiKey string, database *pgxpool.Pool, cacheClient *redis.Client) *grpc.Server {
	server := grpc.NewServer(grpc.UnaryInterceptor(rpc.ServerAuthentication(apiKey)))
	pb.RegisterFlightServiceServer(server, flight.NewServer(database, flight.NewCache(cacheClient)))
	return server
}

func stopGRPCServer(ctx context.Context, server *grpc.Server) {
	<-ctx.Done()
	server.Stop()
}

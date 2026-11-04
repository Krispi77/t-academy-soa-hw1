package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	pb "flightbooking/api/flightv1"
	"flightbooking/internal/booking"
	"flightbooking/internal/platform"
	"flightbooking/internal/rpc"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	apiKey, err := loadAPIKey()
	if err != nil {
		return err
	}

	database, err := openBookingDatabase(ctx)
	if err != nil {
		return err
	}
	defer database.Close()

	flightConnection, err := connectToFlightService(apiKey)
	if err != nil {
		return err
	}
	defer flightConnection.Close()

	server := newBookingHTTPServer(database, flightConnection)
	return serveBookingHTTP(ctx, stop, server)
}

func runMain() {
	if err := run(); err != nil {
		slog.Error("Booking Service stopped", "error", err)
		os.Exit(1)
	}
}

func loadAPIKey() (string, error) {
	apiKey := os.Getenv("GRPC_API_KEY")
	if apiKey == "" {
		return "", fmt.Errorf("GRPC_API_KEY is required")
	}
	return apiKey, nil
}

func openBookingDatabase(ctx context.Context) (*pgxpool.Pool, error) {
	return platform.OpenDatabase(ctx, os.Getenv("DATABASE_URL"), platform.GetEnv("MIGRATIONS_DIR", "migrations/booking"))
}

func connectToFlightService(apiKey string) (*grpc.ClientConn, error) {
	return grpc.NewClient(
		platform.GetEnv("FLIGHT_GRPC_ADDR", "localhost:50051"),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithChainUnaryInterceptor(rpc.RetryInterceptor(2*time.Second), rpc.ClientAuthentication(apiKey)),
	)
}

func newBookingHTTPServer(database *pgxpool.Pool, connection *grpc.ClientConn) *http.Server {
	bookingServer := booking.NewServer(database, pb.NewFlightServiceClient(connection))
	return &http.Server{
		Addr:              platform.GetEnv("HTTP_ADDR", ":8080"),
		Handler:           bookingServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      25 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
}

func serveBookingHTTP(ctx context.Context, stop context.CancelFunc, server *http.Server) error {
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			slog.Warn("HTTP shutdown", "error", err)
		}
	}()

	slog.Info("Booking Service started", "address", server.Addr)
	err := server.ListenAndServe()
	stop()
	<-shutdownDone
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

package rpc

import (
	"context"
	"log/slog"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const maxAttempts = 3

func RetryInterceptor(attemptTimeout time.Duration) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			if err := waitBeforeRetry(ctx, attempt); err != nil {
				return err
			}
			if ctx.Err() != nil {
				return status.FromContextError(ctx.Err()).Err()
			}

			err := invokeWithTimeout(ctx, attemptTimeout, method, req, reply, cc, invoker, opts...)
			if !shouldRetry(err) {
				return err
			}
			slog.Warn("gRPC attempt failed", "method", method, "attempt", attempt, "error", err)
			if attempt == maxAttempts {
				return err
			}
		}
		panic("unreachable")
	}
}

func waitBeforeRetry(ctx context.Context, attempt int) error {
	if attempt == 1 {
		return nil
	}

	timer := time.NewTimer(100 * time.Millisecond * time.Duration(1<<(attempt-2)))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return status.FromContextError(ctx.Err()).Err()
	case <-timer.C:
		return nil
	}
}

func invokeWithTimeout(
	ctx context.Context,
	timeout time.Duration,
	method string,
	req, reply any,
	cc *grpc.ClientConn,
	invoker grpc.UnaryInvoker,
	opts ...grpc.CallOption,
) error {
	attemptCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return invoker(attemptCtx, method, req, reply, cc, opts...)
}

func shouldRetry(err error) bool {
	code := status.Code(err)
	return code == codes.Unavailable || code == codes.DeadlineExceeded
}

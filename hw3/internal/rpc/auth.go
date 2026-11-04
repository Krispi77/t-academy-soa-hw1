package rpc

import (
	"context"
	"crypto/subtle"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func ServerAuthentication(apiKey string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !hasValidAPIKey(ctx, apiKey) {
			return nil, status.Error(codes.Unauthenticated, "invalid API key")
		}
		return handler(ctx, req)
	}
}

func hasValidAPIKey(ctx context.Context, expectedKey string) bool {
	if expectedKey == "" {
		return false
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	values := md.Get("x-api-key")
	return len(values) == 1 &&
		subtle.ConstantTimeCompare([]byte(values[0]), []byte(expectedKey)) == 1
}

func ClientAuthentication(apiKey string) grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		authenticatedContext := metadata.AppendToOutgoingContext(ctx, "x-api-key", apiKey)
		return invoker(authenticatedContext, method, req, reply, cc, opts...)
	}
}

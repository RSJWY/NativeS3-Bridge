package auth

import (
	"context"
	"net/http"
)

// StreamingAuth carries the SigV4 material needed to verify the chained
// chunk signatures of a signed aws-chunked request. It is produced only after
// the seed request signature has been verified.
type StreamingAuth struct {
	SigningKey    []byte
	SeedSignature string
	AmzDate       string
	Scope         string
}

type streamingAuthContextKey struct{}

func WithStreamingAuth(ctx context.Context, streaming *StreamingAuth) context.Context {
	if streaming == nil {
		return ctx
	}
	return context.WithValue(ctx, streamingAuthContextKey{}, streaming)
}

func StreamingAuthFromContext(ctx context.Context) (*StreamingAuth, bool) {
	streaming, ok := ctx.Value(streamingAuthContextKey{}).(*StreamingAuth)
	return streaming, ok && streaming != nil
}

// StreamingAuthenticator is implemented by authenticators that can expose the
// verified SigV4 signing material for signed aws-chunked payloads.
type StreamingAuthenticator interface {
	Authenticator
	VerifyStreaming(r *http.Request) (*Identity, *StreamingAuth, error)
}

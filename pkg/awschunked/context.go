package awschunked

import "context"

type decodedBodyKey struct{}

// WithDecodedBody records that the request body has been wrapped in the
// aws-chunked decoder, even if later middleware replaces the body reader.
func WithDecodedBody(ctx context.Context) context.Context {
	return context.WithValue(ctx, decodedBodyKey{}, true)
}

// HasDecodedBody reports whether the request body went through the decoder.
func HasDecodedBody(ctx context.Context) bool {
	decoded, _ := ctx.Value(decodedBodyKey{}).(bool)
	return decoded
}

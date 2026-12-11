package graphql

import (
	"context"
	"io"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// This file only exists in our fork and contains our tracing additions. They
// live here so that the files shared with upstream only change in the lines
// that call into this one.
//
// The spans cover the work the queryers do on a response once it starts to
// arrive. That work is invisible to the downstream service, and without spans
// it is an unexplained remainder in whatever span the caller wraps around
// Query.
//
// A MultiOpQueryer sends the queries of a batch in one request and gets one
// response that answers all of them. It reads and parses that response once,
// so those two spans can only belong to one query: the one that opened the
// batch, because that is the context the dataloader hands loadQuery. The other
// queries wait for the same work, but only get spans for handling their own
// part of the response. For a batch of three queries A, B and C:
//
//	Query(ctxA, A) ──┐
//	Query(ctxB, B) ──┼──► one request ──► one response: [ A, B, C ]
//	Query(ctxC, C) ──┘
//
//	A's span (opened the batch)   B's span              C's span
//	├─ queryer.read_body          │                     │
//	├─ queryer.unmarshal          │ (waits, no spans)   │ (waits, no spans)
//	└─ queryer.decode             └─ queryer.decode     └─ queryer.decode
//
// With response middlewares, each query also gets its own
// queryer.response_middlewares span before queryer.decode. The time A spends
// in read_body and unmarshal passes in B and C without a span, so look at A to
// explain that part of their wait.

const tracerName = "github.com/nautilus/graphql"

// Uncompressed size. Deliberately not http.response.body.size, which is
// defined as the size on the wire.
const bodySizeKey = attribute.Key("queryer.response.body.size")

// traced runs work in a span of the given name and marks the span as failed if
// work returns an error. work gets the span's context, so that spans it starts
// itself show up underneath it.
func traced(ctx context.Context, name string, work func(context.Context) error) error {
	ctx, span := otel.Tracer(tracerName).Start(ctx, name)
	defer span.End()

	err := work(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

// readBodyTraced reads the whole body in a span that carries the number of
// bytes read. The client returns as soon as the headers have arrived, so this
// is where the body is transferred and, if the transport asked for
// compression, unpacked.
func readBodyTraced(ctx context.Context, body io.Reader) (read []byte, err error) {
	err = traced(ctx, "queryer.read_body", func(ctx context.Context) error {
		read, err = io.ReadAll(body)
		trace.SpanFromContext(ctx).SetAttributes(bodySizeKey.Int(len(read)))
		return err
	})
	return read, err
}

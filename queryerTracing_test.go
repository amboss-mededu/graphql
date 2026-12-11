package graphql

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// TestMain installs a global tracer provider before any test runs. The code
// under test finds its tracer through that global, the way it does in a
// service that sets its provider at startup, so it is set once here and never
// swapped out while tests run.
func TestMain(m *testing.M) {
	otel.SetTracerProvider(sdktrace.NewTracerProvider())
	os.Exit(m.Run())
}

// recordedSpan is a finished span together with its place underneath the span
// of the test that caused it.
type recordedSpan struct {
	sdktrace.ReadOnlySpan
	// path is the name of the span, preceded by the names of the spans it is
	// nested in: "outer > inner"
	path string
}

// recordSpans returns a context holding a new root span, together with a
// function that lists the spans finished underneath it, in the order they
// finished. The recorder hears about the spans of every test that runs at the
// same time, so only those of the test's own trace are listed, which is what
// makes it safe for tests to run in parallel.
func recordSpans(t *testing.T) (context.Context, func() []recordedSpan) {
	t.Helper()

	provider, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	require.True(t, ok, "TestMain installs the tracer provider")
	recorder := tracetest.NewSpanRecorder()
	provider.RegisterSpanProcessor(recorder)
	t.Cleanup(func() { provider.UnregisterSpanProcessor(recorder) })

	ctx, root := otel.Tracer("test").Start(context.Background(), "caller")
	rootContext := root.SpanContext()

	return ctx, func() []recordedSpan {
		names := map[trace.SpanID]string{}
		parents := map[trace.SpanID]trace.SpanID{}
		finished := []sdktrace.ReadOnlySpan{}
		for _, span := range recorder.Ended() {
			if span.SpanContext().TraceID() != rootContext.TraceID() {
				continue
			}
			names[span.SpanContext().SpanID()] = span.Name()
			parents[span.SpanContext().SpanID()] = span.Parent().SpanID()
			finished = append(finished, span)
		}

		spans := []recordedSpan{}
		for _, span := range finished {
			path := span.Name()
			for id := span.Parent().SpanID(); id != rootContext.SpanID(); id = parents[id] {
				name, ok := names[id]
				require.True(t, ok, "%s is nested in a span that has not finished", path)
				path = name + " > " + path
			}
			spans = append(spans, recordedSpan{ReadOnlySpan: span, path: path})
		}
		return spans
	}
}

// networkQueryer is what the queryers that talk to a remote service have in
// common.
type networkQueryer interface {
	Queryer
	HTTPQueryer
	QueryerWithResponseMiddlewares
}

func TestNetworkQueryers_spans(t *testing.T) {
	t.Parallel()
	const single = `{ "data": { "foo": "bar" } }`
	const batch = `[{ "data": { "foo": "bar" } }]`

	// a middleware that does traced work of its own
	tracedMiddleware := func(ctx context.Context, _ map[string]any) error {
		_, span := otel.Tracer("test").Start(ctx, "middleware")
		span.End()
		return nil
	}
	rejectingMiddleware := func(context.Context, map[string]any) error {
		return errors.New("rejected")
	}

	table := []struct {
		name        string
		queryer     networkQueryer
		body        string
		middlewares []ResponseMiddleware
		receiver    any
		wantErr     bool
		wantSpans   []string
		wantFailed  string
	}{
		{
			name:      "covers reading, parsing and decoding the response, in that order",
			queryer:   NewSingleRequestQueryer("someURL"),
			body:      single,
			receiver:  &map[string]any{},
			wantSpans: []string{"queryer.read_body", "queryer.unmarshal", "queryer.decode"},
		},
		{
			name:        "covers the response middlewares, which nest their own spans underneath",
			queryer:     NewSingleRequestQueryer("someURL"),
			body:        single,
			middlewares: []ResponseMiddleware{tracedMiddleware},
			receiver:    &map[string]any{},
			wantSpans: []string{
				"queryer.read_body",
				"queryer.unmarshal",
				"queryer.response_middlewares > middleware",
				"queryer.response_middlewares",
				"queryer.decode",
			},
		},
		{
			name:       "marks the parse as failed when the body is not JSON",
			queryer:    NewSingleRequestQueryer("someURL"),
			body:       `not json`,
			receiver:   &map[string]any{},
			wantErr:    true,
			wantSpans:  []string{"queryer.read_body", "queryer.unmarshal"},
			wantFailed: "queryer.unmarshal",
		},
		{
			name:        "marks the middlewares as failed when one rejects the response",
			queryer:     NewSingleRequestQueryer("someURL"),
			body:        single,
			middlewares: []ResponseMiddleware{rejectingMiddleware},
			receiver:    &map[string]any{},
			wantErr:     true,
			wantSpans:   []string{"queryer.read_body", "queryer.unmarshal", "queryer.response_middlewares"},
			wantFailed:  "queryer.response_middlewares",
		},
		{
			name:       "marks the decode as failed when the data does not fit the receiver",
			queryer:    NewSingleRequestQueryer("someURL"),
			body:       single,
			receiver:   &[]string{},
			wantErr:    true,
			wantSpans:  []string{"queryer.read_body", "queryer.unmarshal", "queryer.decode"},
			wantFailed: "queryer.decode",
		},
		{
			name:      "gives the query that opens a batch the spans for the response the batch shares",
			queryer:   NewMultiOpQueryer("someURL", time.Millisecond, 10),
			body:      batch,
			receiver:  &map[string]any{},
			wantSpans: []string{"queryer.read_body", "queryer.unmarshal", "queryer.decode"},
		},
	}

	for _, row := range table {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			ctx, recorded := recordSpans(t)

			row.queryer.WithHTTPClient(respondWith(t, row.body))
			row.queryer.WithResponseMiddlewares(row.middlewares)

			err := row.queryer.Query(ctx, &QueryInput{Query: "{ foo }"}, row.receiver)
			if row.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			spans := recorded()
			paths := []string{}
			for _, span := range spans {
				paths = append(paths, span.path)
			}
			require.Equal(t, row.wantSpans, paths,
				"the spans sit underneath the caller's span and finish in the order the work happens")

			for _, span := range spans {
				wantCode := codes.Unset
				if span.path == row.wantFailed {
					wantCode = codes.Error
				}
				assert.Equal(t, wantCode, span.Status().Code, "status of %s", span.path)
			}

			// reading the body is always the first thing to finish
			assert.Contains(t, spans[0].Attributes(),
				attribute.Int("queryer.response.body.size", len(row.body)),
				"the size of the body explains how long reading and parsing it took")
		})
	}
}

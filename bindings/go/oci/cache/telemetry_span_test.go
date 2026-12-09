package cache

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// newTestTracer returns a provider with an in-memory tracetest.SpanRecorder.
func newTestTracer(t *testing.T) (trace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return tp, rec
}

// endedSpans returns the ended spans with the given name.
func endedSpans(rec *tracetest.SpanRecorder, name string) []sdktrace.ReadOnlySpan {
	var spans []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == name {
			spans = append(spans, s)
		}
	}
	return spans
}

// spanAttr returns the value of key on span and whether it is set.
func spanAttr(span sdktrace.ReadOnlySpan, key string) (attribute.Value, bool) {
	for _, kv := range span.Attributes() {
		if string(kv.Key) == key {
			return kv.Value, true
		}
	}
	return attribute.Value{}, false
}

func requireSpanAttr(t *testing.T, span sdktrace.ReadOnlySpan, key, want string) {
	t.Helper()
	v, ok := spanAttr(span, key)
	require.True(t, ok, "span %s has no attribute %s", span.Name(), key)
	require.Equal(t, want, v.AsString(), "attribute %s", key)
}

// requireFailedSpan checks that span is marked as failed, holds one exception
// event, and has no cache result.
func requireFailedSpan(t *testing.T, span sdktrace.ReadOnlySpan) {
	t.Helper()
	r := require.New(t)
	r.Equal(codes.Error, span.Status().Code)
	var exceptions int
	for _, ev := range span.Events() {
		if ev.Name == "exception" {
			exceptions++
		}
	}
	r.Equal(1, exceptions)
	_, ok := spanAttr(span, AttrCacheResult)
	r.False(ok, "a failed span has no %s", AttrCacheResult)
}

// traceRecordingReadOnly records the span context and the context of each
// upstream Fetch, and blocks until release is closed when release is set.
type traceRecordingReadOnly struct {
	*fakeReadOnly
	blocked chan struct{}
	release chan struct{}

	mu   sync.Mutex
	sc   trace.SpanContext
	ctxs []context.Context
}

func (s *traceRecordingReadOnly) Fetch(ctx context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
	s.mu.Lock()
	s.sc = trace.SpanContextFromContext(ctx)
	s.ctxs = append(s.ctxs, ctx)
	s.mu.Unlock()
	if s.release != nil {
		s.blocked <- struct{}{}
		<-s.release
	}
	return s.fakeReadOnly.Fetch(ctx, target)
}

func TestBlobCache_Span_Attributes(t *testing.T) {
	r := require.New(t)
	tp, rec := newTestTracer(t)
	c := newTestCache(t, Options{TracerProvider: tp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))

	for range 2 {
		rc, err := c.Fetch(t.Context(), base, desc)
		r.NoError(err)
		_ = readAllAndClose(t, rc)
	}

	spans := endedSpans(rec, SpanBlobFetch)
	r.Len(spans, 2)
	for i, want := range []string{ResultMiss, ResultHit} {
		requireSpanAttr(t, spans[i], AttrCacheResult, want)
		requireSpanAttr(t, spans[i], AttrOCIDigest, desc.Digest.String())
		requireSpanAttr(t, spans[i], AttrOCIMediaType, desc.MediaType)
	}
}

func TestBlobCache_Span_Bypass(t *testing.T) {
	r := require.New(t)
	tp, rec := newTestTracer(t)
	c := newTestCache(t, Options{TracerProvider: tp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageLayerGzip, []byte("layer"))

	rc, err := c.Fetch(t.Context(), base, desc)
	r.NoError(err)
	_ = readAllAndClose(t, rc)

	spans := endedSpans(rec, SpanBlobFetch)
	r.Len(spans, 1)
	requireSpanAttr(t, spans[0], AttrCacheResult, ResultBypass)
}

func TestBlobCache_Span_Error(t *testing.T) {
	r := require.New(t)
	tp, rec := newTestTracer(t)
	c := newTestCache(t, Options{TracerProvider: tp})
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromString("absent"),
		Size:      6,
	}

	_, err := c.Fetch(t.Context(), newFakeReadOnly(), desc)
	r.Error(err)

	spans := endedSpans(rec, SpanBlobFetch)
	r.Len(spans, 1)
	requireFailedSpan(t, spans[0])
}

func TestBlobCache_Span_MissKeepsCallerTrace(t *testing.T) {
	r := require.New(t)
	tp, rec := newTestTracer(t)
	c := newTestCache(t, Options{TracerProvider: tp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))
	upstream := &traceRecordingReadOnly{fakeReadOnly: base}

	ctx, caller := tp.Tracer("test").Start(t.Context(), "caller")
	rc, err := c.Fetch(ctx, upstream, desc)
	r.NoError(err)
	_ = readAllAndClose(t, rc)
	caller.End()

	spans := endedSpans(rec, SpanBlobFetch)
	r.Len(spans, 1)
	r.True(upstream.sc.IsValid(), "the upstream fetch has a span context")
	r.Equal(caller.SpanContext().TraceID(), upstream.sc.TraceID())
	r.Equal(spans[0].SpanContext().SpanID(), upstream.sc.SpanID())
}

func TestBlobCache_Span_MissSurvivesCallerCancel(t *testing.T) {
	r := require.New(t)
	tp, _ := newTestTracer(t)
	c := newTestCache(t, Options{TracerProvider: tp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))
	upstream := &traceRecordingReadOnly{
		fakeReadOnly: base,
		blocked:      make(chan struct{}, 1),
		release:      make(chan struct{}),
	}

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Fetch(ctx, upstream, desc)
		errCh <- err
	}()
	<-upstream.blocked
	cancel()
	r.ErrorIs(<-errCh, context.Canceled)

	close(upstream.release)
	// A second Fetch joins the flight still in progress or hits the blob it
	// wrote, so the upstream fetch has finished once it returns.
	rc, err := c.Fetch(t.Context(), upstream, desc)
	r.NoError(err)
	_ = readAllAndClose(t, rc)

	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	r.Len(upstream.ctxs, 1, "one upstream fetch")
	r.NoError(upstream.ctxs[0].Err(), "the upstream fetch ignores the caller's cancellation")
	r.True(c.Has(desc.Digest))
}

func TestReferenceCache_Span_Attributes(t *testing.T) {
	r := require.New(t)
	tp, rec := newTestTracer(t)
	c := newTestRefCache(t, Options{TracerProvider: tp})
	manifest := []byte(`{"schemaVersion":2}`)
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}
	upstream := resolverFn(func(context.Context, string) (ociImageSpecV1.Descriptor, error) {
		return desc, nil
	})
	ref, err := properties.NewReference("ghcr.io/owner/repo@" + desc.Digest.String())
	r.NoError(err)

	for range 2 {
		_, err := c.Resolve(t.Context(), upstream, ref)
		r.NoError(err)
	}

	spans := endedSpans(rec, SpanReferenceResolve)
	r.Len(spans, 2)
	for i, want := range []string{ResultMiss, ResultHit} {
		requireSpanAttr(t, spans[i], AttrCacheResult, want)
		requireSpanAttr(t, spans[i], AttrOCIDigest, desc.Digest.String())
		requireSpanAttr(t, spans[i], AttrOCIMediaType, desc.MediaType)
	}
}

func TestReferenceCache_Span_Error(t *testing.T) {
	tests := []struct {
		name   string
		policy RemotePolicy
	}{
		{name: "IfNotPresent", policy: RemotePolicyIfNotPresent},
		{name: "Always", policy: RemotePolicyAlways},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			tp, rec := newTestTracer(t)
			c := newTestRefCache(t, Options{RemotePolicy: tt.policy, TracerProvider: tp})
			errUpstream := errors.New("upstream down")
			upstream := resolverFn(func(context.Context, string) (ociImageSpecV1.Descriptor, error) {
				return ociImageSpecV1.Descriptor{}, errUpstream
			})
			ref, err := properties.NewReference("ghcr.io/owner/repo:v1")
			r.NoError(err)

			_, err = c.Resolve(t.Context(), upstream, ref)
			r.ErrorIs(err, errUpstream)

			spans := endedSpans(rec, SpanReferenceResolve)
			r.Len(spans, 1)
			requireFailedSpan(t, spans[0])
		})
	}
}

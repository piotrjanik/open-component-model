package oci_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"testing"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	"ocm.software/open-component-model/bindings/go/ctf"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/oci"
	ocictf "ocm.software/open-component-model/bindings/go/oci/ctf"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	spanTestComponent = "ocm.software/span-test"
	spanTestVersion   = "1.0.0"
	spanTestContent   = "span test content"
)

// newSpanTestTracer returns a provider with an in-memory tracetest.SpanRecorder.
func newSpanTestTracer(t *testing.T) (trace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return tp, rec
}

// endedRepoSpans returns the ended spans with the given name.
func endedRepoSpans(rec *tracetest.SpanRecorder, name string) []sdktrace.ReadOnlySpan {
	var spans []sdktrace.ReadOnlySpan
	for _, s := range rec.Ended() {
		if s.Name() == name {
			spans = append(spans, s)
		}
	}
	return spans
}

// requireRepoSpanAttr checks that span carries key with the value want.
func requireRepoSpanAttr(t *testing.T, span sdktrace.ReadOnlySpan, key, want string) {
	t.Helper()
	for _, kv := range span.Attributes() {
		if kv.Key == attribute.Key(key) {
			require.Equal(t, want, kv.Value.AsString(), "attribute %s", key)
			return
		}
	}
	require.Failf(t, "missing attribute", "span %s has no attribute %s", span.Name(), key)
}

// newSpanTestRepository returns a CTF-backed repository that holds one
// component version with one local resource.
func newSpanTestRepository(t *testing.T, opts ...oci.RepositoryOption) *oci.Repository {
	t.Helper()
	r := require.New(t)
	ctx := t.Context()

	fs, err := filesystem.NewFS(t.TempDir(), os.O_RDWR)
	r.NoError(err)
	store := ocictf.NewFromCTF(ctf.NewFileSystemCTF(fs))
	repo := Repository(t, append([]oci.RepositoryOption{ocictf.WithCTF(store)}, opts...)...)

	res := &descriptor.Resource{
		Relation: descriptor.LocalRelation,
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta: descriptor.ObjectMeta{Name: "span-resource", Version: spanTestVersion},
		},
		Type:   "test-type",
		Access: &v2.LocalBlob{MediaType: "application/octet-stream"},
	}
	newRes, err := repo.AddLocalResource(ctx, spanTestComponent, spanTestVersion, res,
		inmemory.New(bytes.NewReader([]byte(spanTestContent))))
	r.NoError(err)

	desc := &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			Provider: descriptor.Provider{Name: "test-provider"},
			ComponentMeta: descriptor.ComponentMeta{
				ObjectMeta: descriptor.ObjectMeta{Name: spanTestComponent, Version: spanTestVersion},
			},
			Resources: []descriptor.Resource{*newRes},
		},
	}
	r.NoError(repo.AddComponentVersion(ctx, desc))
	return repo
}

func TestRepository_Spans_GetComponentVersion(t *testing.T) {
	r := require.New(t)
	tp, rec := newSpanTestTracer(t)
	repo := newSpanTestRepository(t, oci.WithTracerProvider(tp))

	desc, err := repo.GetComponentVersion(t.Context(), spanTestComponent, spanTestVersion)
	r.NoError(err)
	r.Equal(spanTestVersion, desc.Component.Version)

	get := endedRepoSpans(rec, oci.SpanGetComponentVersion)
	r.Len(get, 1)
	requireRepoSpanAttr(t, get[0], oci.AttrComponentName, spanTestComponent)
	requireRepoSpanAttr(t, get[0], oci.AttrComponentVersion, spanTestVersion)
	r.Equal(codes.Unset, get[0].Status().Code)

	read := endedRepoSpans(rec, oci.SpanReadDescriptor)
	r.Len(read, 1)
	r.Equal(get[0].SpanContext().SpanID(), read[0].Parent().SpanID(), "read span is a child of the get span")
	r.Equal(get[0].SpanContext().TraceID(), read[0].SpanContext().TraceID())
	requireRepoSpanAttr(t, read[0], "oci.media_type", ociImageSpecV1.MediaTypeImageManifest)
	requireRepoSpanAttr(t, read[0], "oci.digest", repoDigest(t, repo))
}

// repoDigest returns the digest of the artifact the test component version is
// stored as.
func repoDigest(t *testing.T, repo *oci.Repository) string {
	t.Helper()
	dig, err := repo.ResolveComponentVersionDigest(t.Context(), spanTestComponent, spanTestVersion)
	require.NoError(t, err)
	return dig
}

func TestRepository_Spans_GetLocalResource(t *testing.T) {
	r := require.New(t)
	tp, rec := newSpanTestTracer(t)
	repo := newSpanTestRepository(t, oci.WithTracerProvider(tp))

	b, _, err := repo.GetLocalResource(t.Context(), spanTestComponent, spanTestVersion,
		runtime.Identity{"name": "span-resource", "version": spanTestVersion})
	r.NoError(err)

	// The span ends when the method returns, before the blob is read.
	spans := endedRepoSpans(rec, oci.SpanGetLocalResource)
	r.Len(spans, 1)
	requireRepoSpanAttr(t, spans[0], oci.AttrComponentName, spanTestComponent)
	requireRepoSpanAttr(t, spans[0], oci.AttrComponentVersion, spanTestVersion)
	r.Len(endedRepoSpans(rec, oci.SpanReadDescriptor), 1)

	rc, err := b.ReadCloser()
	r.NoError(err)
	t.Cleanup(func() { _ = rc.Close() })
	data, err := io.ReadAll(rc)
	r.NoError(err)
	r.Equal(spanTestContent, string(data))
	r.Len(endedRepoSpans(rec, oci.SpanGetLocalResource), 1, "reading the blob starts no new span")
}

func TestRepository_Spans_Error(t *testing.T) {
	r := require.New(t)
	tp, rec := newSpanTestTracer(t)
	repo := newSpanTestRepository(t, oci.WithTracerProvider(tp))

	_, err := repo.GetComponentVersion(t.Context(), spanTestComponent, "9.9.9")
	r.Error(err)

	spans := endedRepoSpans(rec, oci.SpanGetComponentVersion)
	r.Len(spans, 1)
	r.Equal(codes.Error, spans[0].Status().Code)
	var exceptions int
	for _, ev := range spans[0].Events() {
		if ev.Name == "exception" {
			exceptions++
		}
	}
	r.Equal(1, exceptions)
	requireRepoSpanAttr(t, spans[0], oci.AttrComponentVersion, "9.9.9")
}

func TestRepository_Spans_NoProvider(t *testing.T) {
	r := require.New(t)
	// A global provider must not be picked up: without the option the
	// repository records nothing.
	tp, rec := newSpanTestTracer(t)
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	repo := newSpanTestRepository(t)

	_, err := repo.GetComponentVersion(t.Context(), spanTestComponent, spanTestVersion)
	r.NoError(err)
	_, _, err = repo.GetLocalResource(t.Context(), spanTestComponent, spanTestVersion,
		runtime.Identity{"name": "span-resource", "version": spanTestVersion})
	r.NoError(err)
	r.Empty(rec.Ended())
}

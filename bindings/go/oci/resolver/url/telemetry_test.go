package url_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/internal/remotestore"
	"ocm.software/open-component-model/bindings/go/oci/resolver/url"
	"ocm.software/open-component-model/bindings/go/oci/spec"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

const (
	testRepository = "repo"
	testTag        = "v1"
)

// testRegistry serves /v2/, one image manifest by tag and by digest, and the
// one layer it references.
type testRegistry struct {
	server   *httptest.Server
	manifest []byte
	manDesc  ociImageSpecV1.Descriptor
	blob     []byte
	blobDesc ociImageSpecV1.Descriptor
}

// newTestRegistry starts the registry. A non-nil blobHandler answers the blob
// GET in place of the default handler.
func newTestRegistry(t *testing.T, blobHandler http.HandlerFunc) *testRegistry {
	t.Helper()
	reg := &testRegistry{blob: []byte("layer content")}
	reg.blobDesc = ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageLayer,
		Digest:    digest.FromBytes(reg.blob),
		Size:      int64(len(reg.blob)),
	}
	manifest, err := json.Marshal(ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    ociImageSpecV1.DescriptorEmptyJSON,
		Layers:    []ociImageSpecV1.Descriptor{reg.blobDesc},
	}, ocmruntime.JSONOptions)
	require.NoError(t, err)
	reg.manifest = manifest
	reg.manDesc = ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/":
			w.WriteHeader(http.StatusOK)
		case "/v2/" + testRepository + "/manifests/" + testTag,
			"/v2/" + testRepository + "/manifests/" + reg.manDesc.Digest.String():
			serveContent(w, r, reg.manDesc, reg.manifest)
		case "/v2/" + testRepository + "/blobs/" + reg.blobDesc.Digest.String():
			if blobHandler != nil {
				blobHandler(w, r)
				return
			}
			serveContent(w, r, reg.blobDesc, reg.blob)
		default:
			http.NotFound(w, r)
		}
	})
	reg.server = httptest.NewServer(mux)
	t.Cleanup(reg.server.Close)
	return reg
}

func serveContent(w http.ResponseWriter, r *http.Request, desc ociImageSpecV1.Descriptor, content []byte) {
	w.Header().Set("Content-Type", desc.MediaType)
	w.Header().Set("Docker-Content-Digest", desc.Digest.String())
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(content)
	}
}

func (reg *testRegistry) host() string {
	return reg.server.Listener.Addr().String()
}

func (reg *testRegistry) hostname() string {
	u, _ := neturl.Parse(reg.server.URL)
	return u.Hostname()
}

// newTestMeter returns a provider backed by a manual reader and a func that
// collects what the provider recorded so far.
func newTestMeter(t *testing.T) (metric.MeterProvider, func() metricdata.ResourceMetrics) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	return mp, func() metricdata.ResourceMetrics {
		t.Helper()
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &rm))
		return rm
	}
}

// newTestTracer returns a provider with an in-memory span recorder.
func newTestTracer(t *testing.T) (trace.TracerProvider, *tracetest.SpanRecorder) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })
	return tp, rec
}

// requestPoints returns the data points of the registry request counter
// whose attributes contain all of attrs.
func requestPoints(rm metricdata.ResourceMetrics, attrs ...attribute.KeyValue) []metricdata.DataPoint[int64] {
	var points []metricdata.DataPoint[int64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != url.MetricRegistryRequests {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				if hasAll(dp.Attributes, attrs) {
					points = append(points, dp)
				}
			}
		}
	}
	return points
}

func requestCount(rm metricdata.ResourceMetrics, attrs ...attribute.KeyValue) int64 {
	var total int64
	for _, dp := range requestPoints(rm, attrs...) {
		total += dp.Value
	}
	return total
}

func hasAll(set attribute.Set, attrs []attribute.KeyValue) bool {
	for _, kv := range attrs {
		v, ok := set.Value(kv.Key)
		if !ok || v != kv.Value {
			return false
		}
	}
	return true
}

func opTarget(operation, target string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String(url.AttrOperation, operation),
		attribute.String(url.AttrTarget, target),
	}
}

func newResolver(t *testing.T, reg *testRegistry, opts ...url.Option) *url.CachingResolver {
	t.Helper()
	opts = append([]url.Option{url.WithBaseURL(reg.host()), url.WithPlainHTTP(true)}, opts...)
	resolver, err := url.New(opts...)
	require.NoError(t, err)
	return resolver
}

func storeFor(t *testing.T, resolver *url.CachingResolver, reg *testRegistry) spec.Store {
	t.Helper()
	store, err := resolver.StoreForReference(t.Context(), reg.host()+"/"+testRepository+":"+testTag)
	require.NoError(t, err)
	return store
}

func fetchAll(t *testing.T, store spec.Store, desc ociImageSpecV1.Descriptor) []byte {
	t.Helper()
	rc, err := store.Fetch(t.Context(), desc)
	require.NoError(t, err)
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	return data
}

// readAll resolves the tag and fetches the manifest and the layer.
func readAll(t *testing.T, store spec.Store, reg *testRegistry) {
	t.Helper()
	r := require.New(t)
	desc, err := store.Resolve(t.Context(), testTag)
	r.NoError(err)
	r.Equal(reg.manDesc.Digest, desc.Digest)
	r.Equal(reg.manifest, fetchAll(t, store, desc))
	r.Equal(reg.blob, fetchAll(t, store, reg.blobDesc))
}

func storeClient(t *testing.T, store spec.Store) remote.Client {
	t.Helper()
	remoteStore, ok := store.(*remotestore.RemoteStore)
	require.True(t, ok, "expected a bare RemoteStore, got %T", store)
	return remoteStore.Registry.Client
}

func TestResolver_RegistryRequestCounter(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	mp, collect := newTestMeter(t)
	resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithBaseClient(&auth.Client{Client: &http.Client{}}))

	readAll(t, storeFor(t, resolver, reg), reg)

	rm := collect()
	for _, ot := range [][2]string{{"resolve", "manifest"}, {"fetch", "manifest"}, {"fetch", "blob"}} {
		attrs := append(opTarget(ot[0], ot[1]),
			attribute.Int("http.response.status_code", http.StatusOK),
			attribute.String("server.address", reg.hostname()))
		r.Equal(int64(1), requestCount(rm, attrs...), "%s/%s", ot[0], ot[1])
	}
	r.Equal(int64(3), requestCount(rm), "total requests")
}

func TestResolver_DurationHistogramHasOperationAndTarget(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	mp, collect := newTestMeter(t)
	resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithBaseClient(&auth.Client{Client: &http.Client{}}))

	readAll(t, storeFor(t, resolver, reg), reg)

	var found bool
	for _, sm := range collect().ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "http.client.request.duration" {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			r.True(ok, "unexpected data type %T", m.Data)
			for _, dp := range hist.DataPoints {
				if hasAll(dp.Attributes, opTarget("fetch", "blob")) {
					found = true
				}
			}
		}
	}
	r.True(found, "no duration point with operation and target")
}

func TestResolver_HTTPSpans(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	tp, rec := newTestTracer(t)
	resolver := newResolver(t, reg, url.WithTracerProvider(tp), url.WithBaseClient(&auth.Client{Client: &http.Client{}}))

	readAll(t, storeFor(t, resolver, reg), reg)

	var heads, gets int
	for _, s := range rec.Ended() {
		if s.SpanKind() != trace.SpanKindClient {
			continue
		}
		switch s.Name() {
		case "HTTP HEAD":
			heads++
		case "HTTP GET":
			gets++
		}
	}
	r.Equal(1, heads, "manifest resolve")
	r.Equal(2, gets, "manifest and blob fetch")
}

func TestResolver_RedirectCountsBothHops(t *testing.T) {
	r := require.New(t)
	blob := []byte("layer content")
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(blob)
	}))
	t.Cleanup(storage.Close)
	reg := newTestRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/some/storage/object", http.StatusTemporaryRedirect)
	})
	mp, collect := newTestMeter(t)
	client := &auth.Client{Client: &http.Client{}}
	resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithBaseClient(client))
	store := storeFor(t, resolver, reg)

	r.Equal(blob, fetchAll(t, store, reg.blobDesc))
	r.IsType(&auth.Client{}, storeClient(t, store))

	storageURL, err := neturl.Parse(storage.URL)
	r.NoError(err)
	rm := collect()
	r.Equal(int64(1), requestCount(rm, append(opTarget("fetch", "blob"),
		attribute.Int("http.response.status_code", http.StatusTemporaryRedirect),
		attribute.String("server.address", reg.hostname()))...))
	r.Equal(int64(1), requestCount(rm, append(opTarget("other", "other"),
		attribute.Int("http.response.status_code", http.StatusOK),
		attribute.String("server.address", storageURL.Hostname()))...))
}

// TestResolver_RetriedRequestCountsOnce pins that the counter sits outside the
// retry transport of the OCM HTTP client: a fetch that the client retries
// after a 503 counts once, with the final status.
func TestResolver_RetriedRequestCountsOnce(t *testing.T) {
	r := require.New(t)
	var attempts atomic.Int32
	var reg *testRegistry
	reg = newTestRegistry(t, func(w http.ResponseWriter, req *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		serveContent(w, req, reg.blobDesc, reg.blob)
	})
	mp, collect := newTestMeter(t)
	retries := 2
	hc := ocmhttp.New(ocmhttp.WithConfig(&httpv1alpha1.Config{
		Retry: &httpv1alpha1.RetryConfig{
			MaxRetries: &retries,
			MinWait:    typesv1.NewDuration(time.Millisecond),
			MaxWait:    typesv1.NewDuration(5 * time.Millisecond),
		},
	}))
	resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithBaseClient(&auth.Client{Client: hc}))

	r.Equal(reg.blob, fetchAll(t, storeFor(t, resolver, reg), reg.blobDesc))

	r.Equal(int32(2), attempts.Load(), "server attempts")
	rm := collect()
	r.Equal(int64(1), requestCount(rm, opTarget("fetch", "blob")...), "fetch/blob requests")
	r.Equal(int64(1), requestCount(rm, append(opTarget("fetch", "blob"),
		attribute.Int("http.response.status_code", http.StatusOK))...))
	r.Zero(requestCount(rm, attribute.Int("http.response.status_code", http.StatusServiceUnavailable)))
}

func TestResolver_TransportError(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	reg.server.Close()
	mp, collect := newTestMeter(t)
	resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithBaseClient(&auth.Client{Client: &http.Client{}}))

	_, err := storeFor(t, resolver, reg).Resolve(t.Context(), testTag)
	r.Error(err)

	points := requestPoints(collect(), opTarget("resolve", "manifest")...)
	r.Len(points, 1)
	errType, ok := points[0].Attributes.Value("error.type")
	r.True(ok, "error.type missing")
	r.NotEmpty(errType.AsString())
	_, ok = points[0].Attributes.Value("http.response.status_code")
	r.False(ok, "status code set without a response")
}

func TestResolver_ClientTypePreserved(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	mp, _ := newTestMeter(t)
	tp, _ := newTestTracer(t)
	transport := &http.Transport{}
	hc := &http.Client{Transport: transport}
	client := &auth.Client{Client: hc}
	resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithTracerProvider(tp), url.WithBaseClient(client))

	got := storeClient(t, storeFor(t, resolver, reg))
	authClient, ok := got.(*auth.Client)
	r.True(ok, "expected *auth.Client, got %T", got)
	r.NotSame(client, authClient)
	r.NotSame(hc, authClient.Client)
	r.Same(hc, client.Client, "the caller's auth client changed")
	r.Same(transport, hc.Transport, "the caller's transport changed")
}

func TestResolver_PlainHTTPClientWrapped(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	mp, collect := newTestMeter(t)
	transport := &http.Transport{}
	hc := &http.Client{Transport: transport}
	resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithBaseClient(hc))
	store := storeFor(t, resolver, reg)

	readAll(t, store, reg)

	r.IsType(&http.Client{}, storeClient(t, store))
	r.Same(transport, hc.Transport, "the caller's transport changed")
	rm := collect()
	r.Equal(int64(1), requestCount(rm, opTarget("fetch", "blob")...))
	r.Equal(int64(3), requestCount(rm), "total requests")
}

func TestResolver_NoProviders_ClientUntouched(t *testing.T) {
	reg := newTestRegistry(t, nil)
	client := &auth.Client{Client: &http.Client{}}
	resolver := newResolver(t, reg, url.WithBaseClient(client))

	require.Same(t, client, storeClient(t, storeFor(t, resolver, reg)))
}

func TestResolver_OnlyTracerProvider(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	tp, rec := newTestTracer(t)
	resolver := newResolver(t, reg, url.WithTracerProvider(tp), url.WithBaseClient(&http.Client{}))

	readAll(t, storeFor(t, resolver, reg), reg)

	r.NotEmpty(rec.Ended())
}

func TestResolver_SetClientInstruments(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	mp, collect := newTestMeter(t)
	resolver := newResolver(t, reg, url.WithMeterProvider(mp))
	client := &auth.Client{Client: &http.Client{}}
	resolver.SetClient(client)
	store := storeFor(t, resolver, reg)

	readAll(t, store, reg)

	r.NotSame(client, storeClient(t, store))
	rm := collect()
	r.Equal(int64(1), requestCount(rm, opTarget("fetch", "blob")...))
	r.Equal(int64(3), requestCount(rm), "total requests")
}

// TestResolver_NilInnerClient pins that a client without an *http.Client to
// wrap is passed through as is instead of making New panic. oras falls back
// to http.DefaultClient for an auth.Client without Client, so such a client
// stays valid but is not instrumented.
func TestResolver_NilInnerClient(t *testing.T) {
	tests := []struct {
		name   string
		client remote.Client
	}{
		{name: "auth client without http client", client: &auth.Client{}},
		{name: "nil http client", client: (*http.Client)(nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			reg := newTestRegistry(t, nil)
			mp, _ := newTestMeter(t)

			resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithBaseClient(tt.client))

			r.Same(tt.client, storeClient(t, storeFor(t, resolver, reg)))
		})
	}
}

// customClient is a remote.Client whose transport the resolver cannot reach.
type customClient struct{ hc *http.Client }

func (c *customClient) Do(req *http.Request) (*http.Response, error) { return c.hc.Do(req) }

func TestResolver_UnknownClientTypeLeftAlone(t *testing.T) {
	r := require.New(t)
	reg := newTestRegistry(t, nil)
	mp, collect := newTestMeter(t)
	client := &customClient{hc: &http.Client{}}
	resolver := newResolver(t, reg, url.WithMeterProvider(mp), url.WithBaseClient(client))
	store := storeFor(t, resolver, reg)

	readAll(t, store, reg)

	r.Same(client, storeClient(t, store))
	r.Zero(requestCount(collect()))
}

var errBoom = errors.New("boom")

// failingMeterProvider hands out a meter that rejects every counter. A custom
// provider may reject an instrument, and New must then fail instead of
// returning a resolver whose nil counter panics on the first round trip.
type failingMeterProvider struct{ metricnoop.MeterProvider }

func (failingMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return failingMeter{}
}

type failingMeter struct{ metricnoop.Meter }

func (failingMeter) Int64Counter(string, ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	return nil, errBoom
}

func TestNew_MeterProviderError(t *testing.T) {
	r := require.New(t)

	resolver, err := url.New(url.WithBaseURL("localhost:5000"), url.WithMeterProvider(failingMeterProvider{}))

	r.ErrorIs(err, errBoom)
	r.ErrorContains(err, url.MetricRegistryRequests)
	r.Nil(resolver)
}

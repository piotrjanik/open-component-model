package url

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// ScopeName is the instrumentation scope of the meter and the tracer of this
// package.
const ScopeName = "ocm.software/open-component-model/bindings/go/oci/resolver/url"

// MetricRegistryRequests counts the HTTP requests the resolver's client sends
// to a registry, with the attributes [AttrOperation], [AttrTarget],
// http.response.status_code and server.address, or error.type when the
// request got no response.
const MetricRegistryRequests = "ocm.oci.registry.requests"

// Metric attribute keys set from the request method and path. They are also
// added to the http.client.request.duration histogram of otelhttp.
const (
	// AttrOperation is resolve, fetch, push, tags or other.
	AttrOperation = "operation"
	// AttrTarget is manifest, blob or other.
	AttrTarget = "target"
)

// Semantic convention keys, spelled out to keep the semconv package out of
// the import list.
const (
	attrStatusCode    = "http.response.status_code"
	attrServerAddress = "server.address"
	attrErrorType     = "error.type"
)

const (
	operationResolve = "resolve"
	operationFetch   = "fetch"
	operationPush    = "push"
	operationTags    = "tags"
	operationOther   = "other"

	targetManifest = "manifest"
	targetBlob     = "blob"
	targetOther    = "other"
)

// newRequestCounter creates the [MetricRegistryRequests] counter on mp, or a
// no-op counter when mp is nil.
func newRequestCounter(mp metric.MeterProvider) (metric.Int64Counter, error) {
	if mp == nil {
		return metricnoop.Int64Counter{}, nil
	}
	counter, err := mp.Meter(ScopeName).Int64Counter(MetricRegistryRequests,
		metric.WithUnit("{request}"),
		metric.WithDescription("HTTP requests sent to OCI registries, by operation, target, status code and server."))
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricRegistryRequests, err)
	}
	return counter, nil
}

// instrumentBaseClient creates the request counter and instruments the base
// client set by the options of [New].
func (resolver *CachingResolver) instrumentBaseClient() error {
	requests, err := newRequestCounter(resolver.meterProvider)
	if err != nil {
		return err
	}
	resolver.requests = requests
	resolver.baseClient = resolver.instrument(resolver.baseClient)
	return nil
}

// instrument returns client with its transport wrapped for spans, the duration
// histogram and the request counter. It works on a copy, so the caller's
// client and its transport stay as they were, and the copy keeps the concrete
// type, which remotestore switches on for chunked pushes. Without providers,
// or for a client type whose transport is out of reach, client is returned
// as passed.
func (resolver *CachingResolver) instrument(client remote.Client) remote.Client {
	if resolver.meterProvider == nil && resolver.tracerProvider == nil {
		return client
	}
	switch c := client.(type) {
	case *auth.Client:
		if c == nil || c.Client == nil {
			return client
		}
		copyClient := c.Clone()
		copyClient.Client = resolver.instrumentHTTP(c.Client)
		return copyClient
	case *http.Client:
		if c == nil {
			return client
		}
		return resolver.instrumentHTTP(c)
	default:
		return client
	}
}

// instrumentHTTP returns a copy of base whose transport is, from outside to
// inside, otelhttp, the request counter, and the original transport.
func (resolver *CachingResolver) instrumentHTTP(base *http.Client) *http.Client {
	mp := resolver.meterProvider
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}
	tp := resolver.tracerProvider
	if tp == nil {
		tp = tracenoop.NewTracerProvider()
	}
	requests := resolver.requests
	if requests == nil {
		requests = metricnoop.Int64Counter{}
	}
	inner := base.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	copyClient := *base
	copyClient.Transport = otelhttp.NewTransport(
		countingTransport{base: inner, requests: requests},
		otelhttp.WithMeterProvider(mp),
		otelhttp.WithTracerProvider(tp),
	)
	return &copyClient
}

// countingTransport adds one point to [MetricRegistryRequests] per round
// trip. It sits inside http.Client, so each redirect hop counts on its own.
// It also hands [AttrOperation] and [AttrTarget] to the otelhttp transport
// around it, through the client labeler that transport puts on the request
// context, so the duration histogram carries them too.
type countingTransport struct {
	base     http.RoundTripper
	requests metric.Int64Counter
}

func (t countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	operation, target := classify(req.Method, req.URL.Path)
	classAttrs := []attribute.KeyValue{
		attribute.String(AttrOperation, operation),
		attribute.String(AttrTarget, target),
	}
	if labeler, ok := otelhttp.ClientLabelerFromContext(req.Context()); ok {
		labeler.Add(classAttrs...)
	}

	resp, err := t.base.RoundTrip(req)
	attrs := make([]attribute.KeyValue, 0, len(classAttrs)+2)
	attrs = append(attrs, classAttrs...)
	attrs = append(attrs, attribute.String(attrServerAddress, req.URL.Hostname()))
	if err != nil {
		// The Go type name keeps the attribute bounded; the message may hold
		// a URL with a signed query.
		attrs = append(attrs, attribute.String(attrErrorType, fmt.Sprintf("%T", err)))
	} else {
		attrs = append(attrs, attribute.Int(attrStatusCode, resp.StatusCode))
	}
	t.requests.Add(req.Context(), 1, metric.WithAttributes(attrs...))
	return resp, err
}

// classify maps a request to the operation and target of the OCI
// distribution API from its method and path. It matches the tail of the
// path, because a repository name may itself contain "manifests" or "blobs".
func classify(method, path string) (operation, target string) {
	rest, ok := strings.CutPrefix(path, "/v2/")
	if !ok {
		return operationOther, targetOther
	}
	segs := strings.Split(strings.TrimSuffix(rest, "/"), "/")
	n := len(segs)
	// Every API path below has a repository name of at least one segment
	// before its kind segment.
	switch {
	case n >= 3 && segs[n-2] == "tags" && segs[n-1] == "list":
		if method == http.MethodGet {
			return operationTags, targetManifest
		}
	case n >= 3 && segs[n-2] == "blobs" && segs[n-1] == "uploads",
		n >= 4 && segs[n-3] == "blobs" && segs[n-2] == "uploads":
		switch method {
		case http.MethodPost, http.MethodPatch, http.MethodPut:
			return operationPush, targetBlob
		}
	case n >= 3 && segs[n-2] == "manifests":
		switch method {
		case http.MethodHead:
			return operationResolve, targetManifest
		case http.MethodGet:
			return operationFetch, targetManifest
		case http.MethodPut:
			return operationPush, targetManifest
		}
	case n >= 3 && segs[n-2] == "blobs":
		switch method {
		case http.MethodHead:
			return operationResolve, targetBlob
		case http.MethodGet:
			return operationFetch, targetBlob
		}
	}
	return operationOther, targetOther
}

package setup

import (
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/oci"
	urlresolver "ocm.software/open-component-model/bindings/go/oci/resolver/url"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
)

// TestNewPluginManager_PassesTelemetryProviders pins that the OCI repository
// provider gets the process's meter and tracer providers. The registry has no
// component version, so the read fails, but the request is still counted and
// the repository span still ends.
func TestNewPluginManager_PassesTelemetryProviders(t *testing.T) {
	r := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/v2/" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	var cfg genericv1.Config
	r.NoError(json.Unmarshal([]byte(`{
		"type": "generic.config.ocm.software/v1",
		"configurations": [{"type": "http.config.ocm.software", "plainHTTP": true}]
	}`), &cfg))

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))

	pm, err := NewPluginManager(t.Context(), &cfg, slog.New(slog.DiscardHandler),
		WithTempDir(t.TempDir()), WithMeterProvider(mp), WithTracerProvider(tp))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(pm.Shutdown(t.Context())) })

	spec := &ociv1.Repository{BaseUrl: strings.TrimPrefix(srv.URL, "http://"), SubPath: "test"}
	repo, err := pm.ComponentVersionRepositoryRegistry.GetComponentVersionRepository(t.Context(), spec, nil)
	r.NoError(err)
	_, err = repo.GetComponentVersion(t.Context(), "ocm.software/test-component", "v1.0.0")
	r.Error(err)

	var rm metricdata.ResourceMetrics
	r.NoError(reader.Collect(t.Context(), &rm))
	var points int
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != urlresolver.MetricRegistryRequests {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			r.True(ok, "metric %s is not an int64 sum", m.Name)
			points += len(sum.DataPoints)
		}
	}
	r.Positive(points, "no %s points recorded", urlresolver.MetricRegistryRequests)

	var spans []string
	for _, s := range rec.Ended() {
		spans = append(spans, s.Name())
	}
	r.Contains(spans, oci.SpanGetComponentVersion)
}

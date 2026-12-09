package setup

import (
	"fmt"
	"os"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/otlptranslator"
	otelprometheus "go.opentelemetry.io/otel/exporters/prometheus"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// MetricsNamespace prefixes every OTEL metric the controller exports, so the
// OCI library metrics sit next to the controller's own ocm_system_* series.
const MetricsNamespace = "ocm_system"

// NewMeterProvider exports OTEL metrics through reg in Prometheus format.
//
// The translation strategy is set explicitly because the exporter's default
// depends on a global name validation scheme, and the series names are a
// contract for dashboards and the benchmark. Scope labels and target_info are
// off: the controller has one meter provider and its resource carries no
// information a scrape does not already have.
//
// Call it once per registry. The exporter registers an unchecked collector, so
// a second call with the same reg does not fail, but two providers that record
// the same metric make the next scrape of reg fail with duplicate series.
func NewMeterProvider(reg prometheus.Registerer) (*sdkmetric.MeterProvider, error) {
	exporter, err := otelprometheus.New(
		otelprometheus.WithRegisterer(reg),
		otelprometheus.WithNamespace(MetricsNamespace),
		otelprometheus.WithTranslationStrategy(otlptranslator.UnderscoreEscapingWithSuffixes),
		otelprometheus.WithoutScopeInfo(),
		otelprometheus.WithoutTargetInfo(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create prometheus exporter: %w", err)
	}
	return sdkmetric.NewMeterProvider(sdkmetric.WithReader(exporter)), nil
}

// MustNewMeterProvider is [NewMeterProvider] for process startup: on failure it
// logs the error to log and exits with status 1.
func MustNewMeterProvider(reg prometheus.Registerer, log logr.Logger) *sdkmetric.MeterProvider {
	mp, err := NewMeterProvider(reg)
	if err != nil {
		log.Error(err, "failed to create meter provider")
		os.Exit(1)
	}
	return mp
}

package provider

import (
	"ocm.software/open-component-model/bindings/go/oci/cache"
)

// applyTelemetry returns a copy of opts with the meter and tracer providers of
// o filled in where opts sets none, so options shared between providers are
// not mutated.
func applyTelemetry(opts *cache.Options, o *Options) *cache.Options {
	mp, tp := o.MeterProvider, o.TracerProvider
	if opts == nil || (mp == nil && tp == nil) {
		return opts
	}
	applied := *opts
	if applied.MeterProvider == nil {
		applied.MeterProvider = mp
	}
	if applied.TracerProvider == nil {
		applied.TracerProvider = tp
	}
	return &applied
}

// Package telemetry holds the span names and the tracer of the controller.
//
// The controller spans wrap the library spans of the OCI read path, so a slow
// reconcile breaks down into resolution, reference walk, registry time and
// cache time. They are no-ops until a tracer provider is set globally.
package telemetry

import (
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// ScopeName is the instrumentation scope of the controller spans.
const ScopeName = "ocm.software/open-component-model/bindings/go/kubernetes/controller"

// Span names of the controller.
const (
	SpanResolveComponentVersion = "Resolver.GetComponentVersion"
	SpanReferencePathStep       = "ResolveReferencePath.Step"
	SpanDownloadResource        = "Deployer.DownloadResource"
)

// Tracer reads the global provider on every call, so a provider set after
// startup is used without rebuilding the controllers.
func Tracer() trace.Tracer {
	return otel.GetTracerProvider().Tracer(ScopeName)
}

// FailSpan records err on span and marks the span as failed. A nil err does
// nothing, so it can run in a defer on every exit.
func FailSpan(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

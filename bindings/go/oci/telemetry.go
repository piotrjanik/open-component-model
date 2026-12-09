package oci

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// ScopeName is the instrumentation scope of the tracer of this package.
const ScopeName = "ocm.software/open-component-model/bindings/go/oci"

// Span names and span attribute keys of the repository reads. A span ends when
// its method returns, so a lazy blob read later is not part of it.
const (
	SpanGetComponentVersion = "Repository.GetComponentVersion"
	SpanReadDescriptor      = "Repository.ReadDescriptor"
	SpanGetLocalResource    = "Repository.GetLocalResource"

	AttrComponentName    = "ocm.component.name"
	AttrComponentVersion = "ocm.component.version"

	attrOCIDigest    = "oci.digest"
	attrOCIMediaType = "oci.media_type"
)

// newTracer returns the tracer of the repository reads on tp. A nil tp
// records nothing.
func newTracer(tp trace.TracerProvider) trace.Tracer {
	if tp == nil {
		tp = tracenoop.NewTracerProvider()
	}
	return tp.Tracer(ScopeName)
}

// componentAttrs returns the span attributes that name a component version.
func componentAttrs(component, version string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String(AttrComponentName, component),
		attribute.String(AttrComponentVersion, version),
	}
}

// failSpan records err on span and marks the span as failed. A nil err does
// nothing, so it can run in a defer on every exit.
func failSpan(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

package cache

import (
	"context"
	"fmt"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// ScopeName is the instrumentation scope of the meter and the tracer of this
// package.
const ScopeName = "ocm.software/open-component-model/bindings/go/oci/cache"

// Metric names recorded by the caches of this package.
const (
	// MetricBlobFetches counts each [BlobCache.Fetch] that returns without
	// error, with the attributes [AttrKind] and [AttrResult].
	MetricBlobFetches = "ocm.oci.cache.blob.fetches"
	// MetricBlobEvictions counts the entries the [BlobCache] dropped.
	MetricBlobEvictions = "ocm.oci.cache.blob.evictions"
	// MetricBlobSize reports the bytes of all [BlobCache] entries.
	MetricBlobSize = "ocm.oci.cache.blob.size"
	// MetricBlobEntries reports the number of [BlobCache] entries.
	MetricBlobEntries = "ocm.oci.cache.blob.entries"
	// MetricReferenceLookups counts each [ReferenceCache.Resolve] with the
	// attribute [AttrResult].
	MetricReferenceLookups = "ocm.oci.cache.reference.lookups"
)

// Metric attribute keys and their values.
const (
	// AttrKind is [KindMetadata] when [DefaultAccept] admits the descriptor,
	// else [KindBlob]. It does not follow a custom [Options.Accept], so the
	// split stays comparable between processes with different filters.
	AttrKind = "kind"
	// AttrResult is [ResultHit], [ResultMiss] or [ResultBypass].
	AttrResult = "result"

	KindMetadata = "metadata"
	KindBlob     = "blob"

	// ResultHit means the blob was served from disk.
	ResultHit = "hit"
	// ResultMiss means the blob was admitted and fetched from upstream.
	ResultMiss = "miss"
	// ResultBypass means the cache did not admit the blob, by
	// [Options.Accept] or by [Options.MaxBlobSize].
	ResultBypass = "bypass"
)

// Span names and span attribute keys. [AttrCacheResult] takes the same values
// as [AttrResult]. The digest and the media type go on spans only, never on a
// metric, because they are unbounded.
const (
	SpanBlobFetch        = "BlobCache.Fetch"
	SpanReferenceResolve = "ReferenceCache.Resolve"

	AttrCacheResult  = "cache.result"
	AttrOCIDigest    = "oci.digest"
	AttrOCIMediaType = "oci.media_type"
)

// telemetry holds the instruments and the tracer of one cache.
type telemetry struct {
	meter         metric.Meter
	tracer        trace.Tracer
	blobFetches   metric.Int64Counter
	blobEvictions metric.Int64Counter
	refLookups    metric.Int64Counter
}

// newTelemetry creates the instruments on mp and the tracer on tp. A nil
// provider becomes the no-op provider, not the global one, so a library user
// who sets nothing pays nothing.
func newTelemetry(mp metric.MeterProvider, tp trace.TracerProvider) (*telemetry, error) {
	if mp == nil {
		mp = metricnoop.NewMeterProvider()
	}
	if tp == nil {
		tp = tracenoop.NewTracerProvider()
	}
	meter := mp.Meter(ScopeName)
	fetches, err := meter.Int64Counter(MetricBlobFetches,
		metric.WithUnit("{fetch}"),
		metric.WithDescription("Blob cache fetches that returned without error, by kind and result."))
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricBlobFetches, err)
	}
	evictions, err := meter.Int64Counter(MetricBlobEvictions,
		metric.WithUnit("{eviction}"),
		metric.WithDescription("Blob cache entries dropped by LRU overflow, expiry, or a missing file."))
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricBlobEvictions, err)
	}
	lookups, err := meter.Int64Counter(MetricReferenceLookups,
		metric.WithUnit("{lookup}"),
		metric.WithDescription("Reference cache resolves that returned without error, by result."))
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", MetricReferenceLookups, err)
	}
	return &telemetry{
		meter:         meter,
		tracer:        tp.Tracer(ScopeName),
		blobFetches:   fetches,
		blobEvictions: evictions,
		refLookups:    lookups,
	}, nil
}

// observeBlobState registers one callback that reports the size and the
// entry count of a [BlobCache]. The callback is never unregistered: a cache
// lives as long as the process.
func (t *telemetry) observeBlobState(size, entries func() int64) error {
	sizeObs, err := t.meter.Int64ObservableUpDownCounter(MetricBlobSize,
		metric.WithUnit("By"),
		metric.WithDescription("Approximate bytes of all blob cache entries."))
	if err != nil {
		return fmt.Errorf("create %s: %w", MetricBlobSize, err)
	}
	entriesObs, err := t.meter.Int64ObservableUpDownCounter(MetricBlobEntries,
		metric.WithUnit("{entry}"),
		metric.WithDescription("Number of blob cache entries."))
	if err != nil {
		return fmt.Errorf("create %s: %w", MetricBlobEntries, err)
	}
	_, err = t.meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(sizeObs, size())
		o.ObserveInt64(entriesObs, entries())
		return nil
	}, sizeObs, entriesObs)
	if err != nil {
		return fmt.Errorf("register blob cache state callback: %w", err)
	}
	return nil
}

// add inserts e into the LRU and adds its size to total when dgst is new.
// [expirable.LRU.Add] replaces a present key without calling onEvict, so
// adding the size again would count it twice. Contains, unlike Peek or Get,
// also reports an expired entry that is not purged yet, which Add replaces
// the same way.
func (c *BlobCache) add(dgst digest.Digest, e blobEntry) {
	c.addMu.Lock()
	defer c.addMu.Unlock()
	if !c.lru.Contains(dgst) {
		c.total.Add(e.size)
	}
	c.lru.Add(dgst, e)
}

// lookup carries a resolved descriptor and its cache result out of the
// singleflight call of [ReferenceCache.resolve].
type lookup struct {
	desc   ociImageSpecV1.Descriptor
	result string
}

// observeState registers the callback of [telemetry.observeBlobState] for c.
// With no meter provider there is nothing to observe, so it registers nothing.
func (c *BlobCache) observeState() error {
	if c.opts.MeterProvider == nil {
		return nil
	}
	entries := func() int64 { return int64(c.lru.Len()) }
	return c.tel.observeBlobState(c.total.Load, entries)
}

// recordFetch counts one fetch of target with its result.
func (t *telemetry) recordFetch(ctx context.Context, target ociImageSpecV1.Descriptor, result string) {
	kind := KindBlob
	if DefaultAccept(target) {
		kind = KindMetadata
	}
	t.blobFetches.Add(ctx, 1, metric.WithAttributes(
		attribute.String(AttrKind, kind),
		attribute.String(AttrResult, result)))
}

// recordEviction counts one eviction. It runs under the LRU lock, so it must
// stay a plain counter add.
func (t *telemetry) recordEviction() {
	t.blobEvictions.Add(context.Background(), 1)
}

// recordLookup counts one reference resolve with its result.
func (t *telemetry) recordLookup(ctx context.Context, result string) {
	t.refLookups.Add(ctx, 1, metric.WithAttributes(attribute.String(AttrResult, result)))
}

// descriptorAttrs returns the span attributes of desc that are set.
func descriptorAttrs(desc ociImageSpecV1.Descriptor) []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if desc.Digest != "" {
		attrs = append(attrs, attribute.String(AttrOCIDigest, desc.Digest.String()))
	}
	if desc.MediaType != "" {
		attrs = append(attrs, attribute.String(AttrOCIMediaType, desc.MediaType))
	}
	return attrs
}

// failSpan records err on span and marks the span as failed.
func failSpan(span trace.Span, err error) {
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}

package cache

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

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

// int64Points returns the int64 sum data points of the named instrument whose
// attributes contain all of attrs.
func int64Points(rm metricdata.ResourceMetrics, name string, attrs ...attribute.KeyValue) []metricdata.DataPoint[int64] {
	var points []metricdata.DataPoint[int64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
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

func hasAll(set attribute.Set, attrs []attribute.KeyValue) bool {
	for _, kv := range attrs {
		v, ok := set.Value(kv.Key)
		if !ok || v != kv.Value {
			return false
		}
	}
	return true
}

// counterValue sums the int64 data points of the named counter whose
// attributes contain all of attrs.
func counterValue(rm metricdata.ResourceMetrics, name string, attrs ...attribute.KeyValue) int64 {
	var total int64
	for _, dp := range int64Points(rm, name, attrs...) {
		total += dp.Value
	}
	return total
}

func fetchResult(kind, result string) []attribute.KeyValue {
	return []attribute.KeyValue{attribute.String(AttrKind, kind), attribute.String(AttrResult, result)}
}

func resultIs(result string) attribute.KeyValue {
	return attribute.String(AttrResult, result)
}

func TestBlobCache_Metrics_MissThenHit(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{MeterProvider: mp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))

	for range 2 {
		rc, err := c.Fetch(t.Context(), base, desc)
		r.NoError(err)
		_ = readAllAndClose(t, rc)
	}

	rm := collect()
	r.EqualValues(1, counterValue(rm, MetricBlobFetches, fetchResult(KindMetadata, ResultMiss)...))
	r.EqualValues(1, counterValue(rm, MetricBlobFetches, fetchResult(KindMetadata, ResultHit)...))
	r.EqualValues(2, counterValue(rm, MetricBlobFetches))
}

func TestBlobCache_Metrics_Bypass(t *testing.T) {
	tests := []struct {
		name      string
		opts      Options
		mediaType string
		kind      string
	}{
		{name: "not admitted", mediaType: ociImageSpecV1.MediaTypeImageLayerGzip, kind: KindBlob},
		{name: "oversized", opts: Options{MaxBlobSize: 1}, mediaType: ociImageSpecV1.MediaTypeImageManifest, kind: KindMetadata},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			mp, collect := newTestMeter(t)
			opts := tt.opts
			opts.MeterProvider = mp
			c := newTestCache(t, opts)
			base := newFakeReadOnly()
			desc := base.put(tt.mediaType, []byte("more than one byte"))

			rc, err := c.Fetch(t.Context(), base, desc)
			r.NoError(err)
			_ = readAllAndClose(t, rc)

			rm := collect()
			r.EqualValues(1, counterValue(rm, MetricBlobFetches, fetchResult(tt.kind, ResultBypass)...))
			r.Len(int64Points(rm, MetricBlobFetches), 1, "a bypass records no other point")
			r.False(c.Has(desc.Digest))
		})
	}
}

func TestBlobCache_Metrics_Always_NoHitWhenExistsDenied(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{RemotePolicy: RemotePolicyAlways, MeterProvider: mp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))

	rc, err := c.Fetch(t.Context(), base, desc)
	r.NoError(err)
	_ = readAllAndClose(t, rc)

	base.remove(desc.Digest)
	_, err = c.Fetch(t.Context(), base, desc)
	r.Error(err)
	r.EqualValues(1, base.exists.Load(), "the second fetch must reach the access check")

	rm := collect()
	r.Zero(counterValue(rm, MetricBlobFetches, resultIs(ResultHit)))
	r.EqualValues(1, counterValue(rm, MetricBlobFetches, resultIs(ResultMiss)))
}

func TestBlobCache_Metrics_Always_HitAfterVerify(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{RemotePolicy: RemotePolicyAlways, MeterProvider: mp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))

	for range 2 {
		rc, err := c.Fetch(t.Context(), base, desc)
		r.NoError(err)
		_ = readAllAndClose(t, rc)
	}

	rm := collect()
	r.EqualValues(1, base.exists.Load())
	r.EqualValues(1, counterValue(rm, MetricBlobFetches, resultIs(ResultMiss)))
	r.EqualValues(1, counterValue(rm, MetricBlobFetches, resultIs(ResultHit)))
}

func TestBlobCache_Metrics_ErrorNotCounted(t *testing.T) {
	tests := []struct {
		name      string
		mediaType string
	}{
		{name: "admitted", mediaType: ociImageSpecV1.MediaTypeImageManifest},
		{name: "bypass", mediaType: ociImageSpecV1.MediaTypeImageLayerGzip},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			mp, collect := newTestMeter(t)
			c := newTestCache(t, Options{MeterProvider: mp})
			base := newFakeReadOnly()
			desc := ociImageSpecV1.Descriptor{MediaType: tt.mediaType, Digest: digest.FromString("absent"), Size: 6}

			_, err := c.Fetch(t.Context(), base, desc)
			r.Error(err)

			r.Empty(int64Points(collect(), MetricBlobFetches))
		})
	}
}

// waitingCtx signals on waiting the first time Done is called. BlobCache.fetch
// first calls Done in the select that waits for the singleflight result, so
// the signal means the caller missed its own lookup and joined the flight.
type waitingCtx struct {
	context.Context
	once    sync.Once
	waiting chan<- struct{}
}

func (c *waitingCtx) Done() <-chan struct{} {
	c.once.Do(func() { c.waiting <- struct{}{} })
	return c.Context.Done()
}

// TestBlobCache_Metrics_ConcurrentCallersEachCount holds the upstream fetch
// until every caller waits on the same flight, so each caller missed its own
// lookup: the leader and every follower count as a miss, none as a hit.
func TestBlobCache_Metrics_ConcurrentCallersEachCount(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{MeterProvider: mp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, bytes.Repeat([]byte("m"), 4096))
	gated := newGated(base, 1)

	const n = 8
	waiting := make(chan struct{}, n)
	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			ctx := &waitingCtx{Context: t.Context(), waiting: waiting}
			rc, err := c.Fetch(ctx, gated, desc)
			if assert.NoError(t, err) {
				_ = readAllAndClose(t, rc)
			}
		})
	}
	gated.waitBlocked(t, 1)
	for i := range n {
		select {
		case <-waiting:
		case <-time.After(5 * time.Second):
			r.Failf("callers did not join the flight", "%d of %d callers wait for the result", i, n)
		}
	}
	close(gated.release)
	wg.Wait()

	rm := collect()
	r.EqualValues(n, counterValue(rm, MetricBlobFetches, resultIs(ResultMiss)))
	r.Zero(counterValue(rm, MetricBlobFetches, resultIs(ResultHit)))
	r.EqualValues(1, base.fetches.Load())
}

func TestBlobCache_Metrics_CanceledCallerNotCounted(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{MeterProvider: mp})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))
	blocking := newBlocking(base)

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Fetch(ctx, blocking, desc)
		errCh <- err
	}()
	blocking.waitBlocked(t)
	cancel()

	r.ErrorIs(<-errCh, context.Canceled)
	r.Empty(int64Points(collect(), MetricBlobFetches))

	// The upstream fetch goes on without the caller. Join it, so it has
	// written the blob before the test removes the cache directory.
	close(blocking.ready)
	rc, err := c.Fetch(t.Context(), blocking, desc)
	r.NoError(err)
	_ = readAllAndClose(t, rc)
	r.EqualValues(1, base.fetches.Load(), "the canceled caller's fetch completes upstream")
}

func TestBlobCache_Metrics_Evictions(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{MaxEntries: 1, MeterProvider: mp})

	for _, data := range []string{"a", "b"} {
		_, err := c.populate(t.Context(), digest.FromString(data), 1, bytes.NewReader([]byte(data)))
		r.NoError(err)
	}

	rm := collect()
	r.EqualValues(1, counterValue(rm, MetricBlobEvictions))
	r.EqualValues(1, counterValue(rm, MetricBlobSize))
	r.EqualValues(1, counterValue(rm, MetricBlobEntries))
}

func TestBlobCache_Metrics_SizeAndEntries(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()
	root := filepath.Join(t.TempDir(), "blobcache")
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{Dir: root, MeterProvider: mp})
	a, b := []byte("aaaa"), []byte("bbbbbbbbb")
	da, db := digest.FromBytes(a), digest.FromBytes(b)

	populate := func(d digest.Digest, data []byte) {
		t.Helper()
		ok, err := c.populate(ctx, d, int64(len(data)), bytes.NewReader(data))
		r.NoError(err)
		r.True(ok)
	}
	state := func() (int64, int64) {
		t.Helper()
		rm := collect()
		return counterValue(rm, MetricBlobSize), counterValue(rm, MetricBlobEntries)
	}

	populate(da, a)
	populate(db, b)
	size, entries := state()
	r.EqualValues(len(a)+len(b), size)
	r.EqualValues(2, entries)

	populate(da, a)
	size, entries = state()
	r.EqualValues(len(a)+len(b), size, "re-populating a present digest must not add its size again")
	r.EqualValues(2, entries)

	r.True(c.lru.Remove(da))
	size, entries = state()
	r.EqualValues(len(b), size)
	r.EqualValues(1, entries)

	mp2, collect2 := newTestMeter(t)
	_ = newTestCache(t, Options{Dir: root, MeterProvider: mp2})
	rm := collect2()
	r.EqualValues(len(b), counterValue(rm, MetricBlobSize), "a reseeded cache reports the bytes on disk")
	r.EqualValues(1, counterValue(rm, MetricBlobEntries))
}

func TestBlobCache_Metrics_Always_ConcurrentSameDigestCountedOnce(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{RemotePolicy: RemotePolicyAlways, MeterProvider: mp})
	base := newFakeReadOnly()
	manifest := bytes.Repeat([]byte("m"), 1024)
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, manifest)
	const n = 8
	gated := newGated(base, n)

	var wg sync.WaitGroup
	for range n {
		wg.Go(func() {
			rc, err := c.Fetch(t.Context(), gated, desc)
			if assert.NoError(t, err) {
				_ = readAllAndClose(t, rc)
			}
		})
	}
	// Under RemotePolicyAlways no fetch is collapsed, so all n park at the gate
	// and then populate the same digest at about the same time.
	gated.waitBlocked(t, n)
	close(gated.release)
	wg.Wait()

	rm := collect()
	r.EqualValues(len(manifest), counterValue(rm, MetricBlobSize))
	r.EqualValues(1, counterValue(rm, MetricBlobEntries))
}

// TestBlobCache_Metrics_ExpiredEntryReAddedOnce re-adds an entry after its TTL.
// The LRU purges an expired entry close to its expiry, so the test cannot
// force the window in which the entry is expired but still present. Either
// way the size must count the blob once.
func TestBlobCache_Metrics_ExpiredEntryReAddedOnce(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)
	c := newTestCache(t, Options{TTL: 20 * time.Millisecond, MeterProvider: mp})
	data := []byte(`{"schemaVersion":2}`)
	dgst := digest.FromBytes(data)

	_, err := c.populate(t.Context(), dgst, int64(len(data)), bytes.NewReader(data))
	r.NoError(err)
	r.Eventually(func() bool { return !c.Has(dgst) }, 5*time.Second, 5*time.Millisecond)

	_, err = c.populate(t.Context(), dgst, int64(len(data)), bytes.NewReader(data))
	r.NoError(err)

	r.EqualValues(len(data), counterValue(collect(), MetricBlobSize))
}

func TestBlobCache_NoProviders(t *testing.T) {
	r := require.New(t)
	c := newTestCache(t, Options{})
	base := newFakeReadOnly()
	desc := base.put(ociImageSpecV1.MediaTypeImageManifest, []byte(`{"schemaVersion":2}`))

	for range 2 {
		rc, err := c.Fetch(t.Context(), base, desc)
		r.NoError(err)
		_ = readAllAndClose(t, rc)
	}
	r.EqualValues(1, base.fetches.Load())

	tel, err := newTelemetry(nil, nil)
	r.NoError(err)
	r.NotNil(tel)
}

func TestBlobCache_TwoCachesOneMeterProvider(t *testing.T) {
	r := require.New(t)
	mp, collect := newTestMeter(t)

	_, err := NewBlobCache(Options{Dir: t.TempDir(), MeterProvider: mp})
	r.NoError(err)
	_, err = NewBlobCache(Options{Dir: t.TempDir(), MeterProvider: mp})
	r.NoError(err)

	r.NotPanics(func() { _ = collect() })
}

func TestReferenceCache_Metrics(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2}`)
	desc := ociImageSpecV1.Descriptor{
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Digest:    digest.FromBytes(manifest),
		Size:      int64(len(manifest)),
	}
	tests := []struct {
		name       string
		policy     RemotePolicy
		reference  string
		wantHits   int64
		wantMisses int64
	}{
		{name: "DigestMissThenHit", policy: RemotePolicyIfNotPresent, reference: "@" + desc.Digest.String(), wantHits: 1, wantMisses: 1},
		{name: "TagAlwaysMiss", policy: RemotePolicyIfNotPresent, reference: ":v1", wantMisses: 2},
		{name: "AlwaysPolicyMiss", policy: RemotePolicyAlways, reference: "@" + desc.Digest.String(), wantMisses: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			mp, collect := newTestMeter(t)
			c := newTestRefCache(t, Options{RemotePolicy: tt.policy, MeterProvider: mp})
			var calls int64
			upstream := resolverFn(func(context.Context, string) (ociImageSpecV1.Descriptor, error) {
				calls++
				return desc, nil
			})
			ref, err := properties.NewReference("ghcr.io/owner/repo" + tt.reference)
			r.NoError(err)

			for range 2 {
				_, err := c.Resolve(t.Context(), upstream, ref)
				r.NoError(err)
			}

			rm := collect()
			r.Equal(tt.wantHits, counterValue(rm, MetricReferenceLookups, resultIs(ResultHit)))
			r.Equal(tt.wantMisses, counterValue(rm, MetricReferenceLookups, resultIs(ResultMiss)))
			r.Equal(tt.wantMisses, calls, "every miss reaches upstream")
		})
	}
}

func TestReferenceCache_Metrics_ErrorNotCounted(t *testing.T) {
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
			mp, collect := newTestMeter(t)
			c := newTestRefCache(t, Options{RemotePolicy: tt.policy, MeterProvider: mp})
			errUpstream := errors.New("upstream down")
			upstream := resolverFn(func(context.Context, string) (ociImageSpecV1.Descriptor, error) {
				return ociImageSpecV1.Descriptor{}, errUpstream
			})
			ref, err := properties.NewReference("ghcr.io/owner/repo@" + digest.FromString("absent").String())
			r.NoError(err)

			_, err = c.Resolve(t.Context(), upstream, ref)
			r.ErrorIs(err, errUpstream)

			r.Empty(int64Points(collect(), MetricReferenceLookups))
		})
	}
}

func TestReferenceCache_Metrics_NilReceiver(t *testing.T) {
	r := require.New(t)
	desc := ociImageSpecV1.Descriptor{Digest: digest.FromString("x")}
	var calls int
	upstream := resolverFn(func(context.Context, string) (ociImageSpecV1.Descriptor, error) {
		calls++
		return desc, nil
	})
	ref, err := properties.NewReference("ghcr.io/owner/repo:v1")
	r.NoError(err)

	var c *ReferenceCache
	got, err := c.Resolve(t.Context(), upstream, ref)
	r.NoError(err)
	r.Equal(desc, got)
	r.Equal(1, calls)
}

var errBoom = errors.New("boom")

// failingMeterProvider hands out a meter that rejects one instrument name, or
// the callback registration when failCallback is set. A custom provider may
// reject an instrument, and the caches must then fail instead of starting
// with a nil instrument.
type failingMeterProvider struct {
	metricnoop.MeterProvider
	failName     string
	failCallback bool
}

func (p failingMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter {
	return failingMeter{failName: p.failName, failCallback: p.failCallback}
}

type failingMeter struct {
	metricnoop.Meter
	failName     string
	failCallback bool
}

func (m failingMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if name == m.failName {
		return nil, errBoom
	}
	return m.Meter.Int64Counter(name, opts...)
}

func (m failingMeter) Int64ObservableUpDownCounter(name string, opts ...metric.Int64ObservableUpDownCounterOption) (metric.Int64ObservableUpDownCounter, error) {
	if name == m.failName {
		return nil, errBoom
	}
	return m.Meter.Int64ObservableUpDownCounter(name, opts...)
}

func (m failingMeter) RegisterCallback(f metric.Callback, instruments ...metric.Observable) (metric.Registration, error) {
	if m.failCallback {
		return nil, errBoom
	}
	return m.Meter.RegisterCallback(f, instruments...)
}

func TestNewCaches_MeterProviderError(t *testing.T) {
	tests := []struct {
		name string
		mp   failingMeterProvider
		// refCache is true when NewReferenceCache creates the failing
		// instrument too; it registers no gauges and no callback.
		refCache bool
	}{
		{name: "blob fetches counter", mp: failingMeterProvider{failName: MetricBlobFetches}, refCache: true},
		{name: "blob evictions counter", mp: failingMeterProvider{failName: MetricBlobEvictions}, refCache: true},
		{name: "reference lookups counter", mp: failingMeterProvider{failName: MetricReferenceLookups}, refCache: true},
		{name: "blob size gauge", mp: failingMeterProvider{failName: MetricBlobSize}},
		{name: "blob entries gauge", mp: failingMeterProvider{failName: MetricBlobEntries}},
		{name: "blob state callback", mp: failingMeterProvider{failCallback: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Run("blob cache", func(t *testing.T) {
				r := require.New(t)
				c, err := NewBlobCache(Options{Dir: t.TempDir(), MeterProvider: tt.mp})
				r.ErrorIs(err, errBoom)
				r.ErrorContains(err, "blobcache:")
				r.Nil(c)
			})
			if !tt.refCache {
				return
			}
			t.Run("reference cache", func(t *testing.T) {
				r := require.New(t)
				c, err := NewReferenceCache(Options{Dir: t.TempDir(), MeterProvider: tt.mp})
				r.ErrorIs(err, errBoom)
				r.ErrorContains(err, "refcache:")
				r.Nil(c)
			})
		})
	}
}

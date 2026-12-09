package setup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/registry/remote/properties"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	ocicache "ocm.software/open-component-model/bindings/go/oci/cache"
	urlresolver "ocm.software/open-component-model/bindings/go/oci/resolver/url"
)

// singleBlob is an upstream that serves one blob.
type singleBlob struct {
	desc ociImageSpecV1.Descriptor
	data []byte
}

func (s *singleBlob) Fetch(_ context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
	if target.Digest != s.desc.Digest {
		return nil, errors.New("not found")
	}
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

func (s *singleBlob) Exists(_ context.Context, target ociImageSpecV1.Descriptor) (bool, error) {
	return target.Digest == s.desc.Digest, nil
}

func (s *singleBlob) ParseReference(reference string) (properties.Reference, error) {
	return properties.Reference{Registry: "registry.example", Repository: "repo", Digest: reference}, nil
}

func gather(t *testing.T, reg *prometheus.Registry) map[string]*dto.MetricFamily {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	byName := make(map[string]*dto.MetricFamily, len(families))
	for _, f := range families {
		byName[f.GetName()] = f
	}
	return byName
}

func TestNewMeterProvider_SeriesNames(t *testing.T) {
	r := require.New(t)
	reg := prometheus.NewRegistry()
	mp, err := NewMeterProvider(reg)
	r.NoError(err)
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	bc, err := NewBlobCache(t.TempDir(), nil, WithMeterProvider(mp))
	r.NoError(err)

	data := []byte(`{"schemaVersion":2}`)
	upstream := &singleBlob{
		desc: ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageManifest, Digest: digest.FromBytes(data), Size: int64(len(data))},
		data: data,
	}
	rc, err := bc.Fetch(t.Context(), upstream, upstream.desc)
	r.NoError(err)
	_, err = io.ReadAll(rc)
	r.NoError(err)
	r.NoError(rc.Close())

	families := gather(t, reg)
	for _, name := range []string{
		"ocm_system_ocm_oci_cache_blob_fetches_total",
		"ocm_system_ocm_oci_cache_blob_size_bytes",
		"ocm_system_ocm_oci_cache_blob_entries",
	} {
		assert.Contains(t, families, name)
	}

	fetches := families["ocm_system_ocm_oci_cache_blob_fetches_total"]
	r.NotNil(fetches)
	r.NotEmpty(fetches.GetMetric())
	labels := map[string]string{}
	for _, l := range fetches.GetMetric()[0].GetLabel() {
		labels[l.GetName()] = l.GetValue()
	}
	assert.Equal(t, map[string]string{
		ocicache.AttrKind:   ocicache.KindMetadata,
		ocicache.AttrResult: ocicache.ResultMiss,
	}, labels)
}

// newManifestUpstream returns an upstream that serves one image manifest
// with the given content.
func newManifestUpstream(data []byte) *singleBlob {
	return &singleBlob{
		desc: ociImageSpecV1.Descriptor{MediaType: ociImageSpecV1.MediaTypeImageManifest, Digest: digest.FromBytes(data), Size: int64(len(data))},
		data: data,
	}
}

// The eviction and request series are recorded through the library's own
// instruments, so a change of their unit or kind shows up as a changed name.
func TestNewMeterProvider_EvictionsAndRequestsNames(t *testing.T) {
	t.Run("evictions", func(t *testing.T) {
		r := require.New(t)
		reg := prometheus.NewRegistry()
		mp, err := NewMeterProvider(reg)
		r.NoError(err)
		t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

		bc, err := ocicache.NewBlobCache(ocicache.Options{Dir: t.TempDir(), MaxEntries: 1, MeterProvider: mp})
		r.NoError(err)

		for _, data := range []string{`{"schemaVersion":2}`, `{"schemaVersion":2,"mediaType":"x"}`} {
			upstream := newManifestUpstream([]byte(data))
			rc, err := bc.Fetch(t.Context(), upstream, upstream.desc)
			r.NoError(err)
			_, err = io.ReadAll(rc)
			r.NoError(err)
			r.NoError(rc.Close())
		}

		assert.Contains(t, gather(t, reg), "ocm_system_ocm_oci_cache_blob_evictions_total")
	})

	t.Run("registry requests", func(t *testing.T) {
		r := require.New(t)
		reg := prometheus.NewRegistry()
		mp, err := NewMeterProvider(reg)
		r.NoError(err)
		t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

		manifest := newManifestUpstream([]byte(`{"schemaVersion":2}`))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path != "/v2/repo/manifests/v1" {
				http.NotFound(w, req)
				return
			}
			w.Header().Set("Content-Type", manifest.desc.MediaType)
			w.Header().Set("Docker-Content-Digest", manifest.desc.Digest.String())
			w.Header().Set("Content-Length", strconv.Itoa(len(manifest.data)))
			if req.Method == http.MethodGet {
				_, _ = w.Write(manifest.data)
			}
		}))
		t.Cleanup(server.Close)
		host := server.Listener.Addr().String()

		resolver, err := urlresolver.New(
			urlresolver.WithBaseURL(host),
			urlresolver.WithPlainHTTP(true),
			urlresolver.WithBaseClient(&http.Client{}),
			urlresolver.WithMeterProvider(mp),
		)
		r.NoError(err)
		store, err := resolver.StoreForReference(t.Context(), host+"/repo:v1")
		r.NoError(err)
		desc, err := store.Resolve(t.Context(), "v1")
		r.NoError(err)
		r.Equal(manifest.desc.Digest, desc.Digest)

		assert.Contains(t, gather(t, reg), "ocm_system_ocm_oci_registry_requests_total")
	})
}

func TestNewMeterProvider_TwiceOnOneRegistry(t *testing.T) {
	r := require.New(t)
	reg := prometheus.NewRegistry()
	mp, err := NewMeterProvider(reg)
	r.NoError(err)
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	// The exporter registers an unchecked collector, so the registry cannot
	// reject the second one. Pin that it neither panics nor fails.
	var second *sdkmetric.MeterProvider
	r.NotPanics(func() {
		second, err = NewMeterProvider(reg)
	})
	r.NoError(err)
	t.Cleanup(func() { _ = second.Shutdown(context.Background()) })
}

func TestNewBlobCache_NilProviders(t *testing.T) {
	r := require.New(t)
	bc, err := NewBlobCache(t.TempDir(), nil)
	r.NoError(err)
	r.NotNil(bc)
}

package resolution_test

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/telemetry"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/verification"
	"ocm.software/open-component-model/bindings/go/oci"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// recordSpans sets a global tracer provider that records every span and restores the previous provider when
// the test ends. Tests that call it read the global provider and must not run in parallel.
func recordSpans(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previous := otel.GetTracerProvider()
	otel.SetTracerProvider(provider)
	t.Cleanup(func() {
		otel.SetTracerProvider(previous)
		// t.Context is already cancelled when cleanup runs.
		require.NoError(t, provider.Shutdown(context.Background()))
	})
	return recorder
}

func TestResolver_GetComponentVersion_Span(t *testing.T) {
	tests := []struct {
		name          string
		pluginManager bool
		undigestible  bool
		wantErr       error
		wantStatus    codes.Code
	}{
		{name: "resolved", pluginManager: true, wantStatus: codes.Unset},
		{name: "resolve error", pluginManager: false, wantErr: assert.AnError, wantStatus: codes.Error},
		// The descriptor comes back and callers go on with it, so the span must not show a failure.
		{
			name: "not safely digestible", pluginManager: true, undigestible: true,
			wantErr: resolution.ErrNotSafelyDigestible, wantStatus: codes.Unset,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			recorder := recordSpans(t)

			logger := logr.Discard()
			opts := &resolution.Options{
				RepositorySpec: &ociv1.Repository{
					Type:    ocmruntime.NewVersionedType(ociv1.Type, ociv1.Version),
					BaseUrl: "localhost:5000/base",
				},
			}
			if tt.pluginManager {
				pm := manager.NewPluginManager(t.Context())
				if tt.undigestible {
					r.NoError(pm.ComponentVersionRepositoryRegistry.RegisterInternalComponentVersionRepositoryPlugin(&undigestiblePlugin{}))
				} else {
					r.NoError(pm.ComponentVersionRepositoryRegistry.RegisterInternalComponentVersionRepositoryPlugin(&routingPlugin{}))
				}
				t.Cleanup(func() { r.NoError(pm.Shutdown(context.Background())) })
				opts.PluginManager = pm
			}

			verify := resolution.Verification{}
			if tt.undigestible {
				verify.Verifications = []verification.Verification{{Signature: "test-signature"}}
			}
			_, err := resolution.NewResolver(&logger).GetComponentVersion(t.Context(), opts,
				verify, "test-component", "v1.0.0")
			switch {
			case tt.wantErr == nil:
				r.NoError(err)
			case errors.Is(tt.wantErr, assert.AnError):
				r.Error(err)
			default:
				r.ErrorIs(err, tt.wantErr)
			}

			spans := recorder.Ended()
			r.Len(spans, 1)
			span := spans[0]
			assert.Equal(t, telemetry.SpanResolveComponentVersion, span.Name())
			assert.Equal(t, telemetry.ScopeName, span.InstrumentationScope().Name)
			assert.ElementsMatch(t, []attribute.KeyValue{
				attribute.String(oci.AttrComponentName, "test-component"),
				attribute.String(oci.AttrComponentVersion, "v1.0.0"),
			}, span.Attributes())
			assert.Equal(t, tt.wantStatus, span.Status().Code)
		})
	}
}

// undigestiblePlugin hands out a repository whose descriptors are not safely digestible.
type undigestiblePlugin struct{ routingPlugin }

func (p *undigestiblePlugin) GetComponentVersionRepository(ctx context.Context, spec, creds ocmruntime.Typed) (repository.ComponentVersionRepository, error) {
	repo, err := p.routingPlugin.GetComponentVersionRepository(ctx, spec, creds)
	if err != nil {
		return nil, err
	}
	return &undigestibleRepo{ComponentVersionRepository: repo}, nil
}

// undigestibleRepo adds a component reference without a digest, which fails signing.IsSafelyDigestible.
type undigestibleRepo struct {
	repository.ComponentVersionRepository
}

func (r *undigestibleRepo) GetComponentVersion(ctx context.Context, component, version string) (*descriptor.Descriptor, error) {
	desc, err := r.ComponentVersionRepository.GetComponentVersion(ctx, component, version)
	if err != nil {
		return nil, err
	}
	desc.Component.References = append(desc.Component.References, descriptor.Reference{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "child", Version: "v1.0.0"}},
		Component:   "child-component",
	})
	return desc, nil
}

package ocm_test

import (
	"context"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/go-logr/logr"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocm"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/resolution"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/telemetry"
	"ocm.software/open-component-model/bindings/go/oci"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/spec/repository"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// Serial: the specs replace the global tracer provider.
var _ = Describe("ResolveReferencePath tracing", Serial, func() {
	var (
		recorder *tracetest.SpanRecorder
		plugin   *staticPlugin
		opts     *resolution.Options
	)

	BeforeEach(func(ctx SpecContext) {
		recorder = tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		previous := otel.GetTracerProvider()
		otel.SetTracerProvider(provider)
		DeferCleanup(func(ctx SpecContext) {
			otel.SetTracerProvider(previous)
			Expect(provider.Shutdown(ctx)).To(Succeed())
		})

		plugin = &staticPlugin{}
		pm := manager.NewPluginManager(ctx)
		DeferCleanup(func(ctx SpecContext) { Expect(pm.Shutdown(ctx)).To(Succeed()) })
		Expect(pm.ComponentVersionRepositoryRegistry.RegisterInternalComponentVersionRepositoryPlugin(plugin)).To(Succeed())

		opts = &resolution.Options{
			RepositorySpec: &ociv1.Repository{
				Type:    runtime.NewVersionedType(ociv1.Type, ociv1.Version),
				BaseUrl: "localhost:5000/base",
			},
			PluginManager: pm,
		}
	})

	It("records one span per reference path step", func(ctx SpecContext) {
		middle := componentWithReference("acme.org/middle", "v2.0.0", "leaf", "acme.org/leaf", "v3.0.0")
		leaf := componentWithReference("acme.org/leaf", "v3.0.0", "", "", "")
		root := componentWithReference("acme.org/root", "v1.0.0", "middle", "acme.org/middle", "v2.0.0")
		plugin.descriptors = map[string]*descriptor.Descriptor{
			"acme.org/middle:v2.0.0": middle,
			"acme.org/leaf:v3.0.0":   leaf,
		}

		logger := logr.Discard()
		got, _, err := ocm.ResolveReferencePath(ctx, resolution.NewResolver(&logger), root,
			[]runtime.Identity{{"name": "middle"}, {"name": "leaf"}}, opts)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Component.Name).To(Equal("acme.org/leaf"))

		var steps []sdktrace.ReadOnlySpan
		resolves := map[string]sdktrace.ReadOnlySpan{}
		for _, span := range recorder.Ended() {
			switch span.Name() {
			case telemetry.SpanReferencePathStep:
				steps = append(steps, span)
			case telemetry.SpanResolveComponentVersion:
				resolves[span.Parent().SpanID().String()] = span
			}
		}
		Expect(steps).To(HaveLen(2))
		for i, want := range [][2]string{{"acme.org/middle", "v2.0.0"}, {"acme.org/leaf", "v3.0.0"}} {
			attrs := []attribute.KeyValue{
				attribute.String(oci.AttrComponentName, want[0]),
				attribute.String(oci.AttrComponentVersion, want[1]),
			}
			Expect(steps[i].Attributes()).To(ConsistOf(attrs))
			Expect(steps[i].Status().Code).To(Equal(codes.Unset))
			child, ok := resolves[steps[i].SpanContext().SpanID().String()]
			Expect(ok).To(BeTrue(), "step %d has no %s child", i+1, telemetry.SpanResolveComponentVersion)
			Expect(child.Attributes()).To(ConsistOf(attrs))
		}
	})

	// A not safely digestible version must leave the step span unset: the walk goes on, and a red span for every
	// legacy component would hide the real failures.
	DescribeTable("sets the step span status",
		func(ctx SpecContext, refName string, repoErr error, wantErr error, wantCode codes.Code) {
			root := componentWithReference("acme.org/root", "v1.0.0", "child", "acme.org/child", "v2.0.0")
			plugin.errs = map[string]error{"acme.org/child:v2.0.0": repoErr}

			logger := logr.Discard()
			_, _, err := ocm.ResolveReferencePath(ctx, resolution.NewResolver(&logger), root,
				[]runtime.Identity{{"name": refName}}, opts)
			Expect(err).To(HaveOccurred())
			if wantErr != nil {
				Expect(err).To(MatchError(wantErr))
			}

			var steps []sdktrace.ReadOnlySpan
			for _, span := range recorder.Ended() {
				if span.Name() == telemetry.SpanReferencePathStep {
					steps = append(steps, span)
				}
			}
			Expect(steps).To(HaveLen(1))
			Expect(steps[0].Status().Code).To(Equal(wantCode))
		},
		Entry("to error when the component has no matching reference",
			"missing", nil, nil, codes.Error),
		Entry("to error when the repository cannot serve the referenced version",
			"child", errors.New("connection refused"), nil, codes.Error),
		Entry("unset when the referenced version is not safely digestible",
			"child", fmt.Errorf("%w: legacy digest", resolution.ErrNotSafelyDigestible), resolution.ErrNotSafelyDigestible, codes.Unset),
	)
})

// componentWithReference builds a descriptor with one reference, or none if refName is empty.
func componentWithReference(name, version, refName, refComponent, refVersion string) *descriptor.Descriptor {
	desc := &descriptor.Descriptor{}
	desc.Component.Name = name
	desc.Component.Version = version
	if refName != "" {
		ref := descriptor.Reference{Component: refComponent}
		ref.Name = refName
		ref.Version = refVersion
		desc.Component.References = []descriptor.Reference{ref}
	}
	return desc
}

// staticPlugin hands out a repository that serves a fixed set of descriptors and errors, whatever the spec.
type staticPlugin struct {
	repository.ComponentVersionRepository
	descriptors map[string]*descriptor.Descriptor
	errs        map[string]error
}

var _ repository.ComponentVersionRepositoryProvider = (*staticPlugin)(nil)

func (p *staticPlugin) GetJSONSchemaForRepositorySpecification(runtime.Type) ([]byte, error) {
	return nil, nil
}

func (p *staticPlugin) GetComponentVersionRepositoryScheme() *runtime.Scheme {
	return ocirepository.Scheme
}

func (p *staticPlugin) GetComponentVersionRepositoryCredentialConsumerIdentity(context.Context, runtime.Typed) (runtime.Identity, error) {
	return runtime.Identity{}, nil
}

func (p *staticPlugin) GetComponentVersionRepository(context.Context, runtime.Typed, runtime.Typed) (repository.ComponentVersionRepository, error) {
	return p, nil
}

func (p *staticPlugin) GetComponentVersion(_ context.Context, component, version string) (*descriptor.Descriptor, error) {
	if err := p.errs[component+":"+version]; err != nil {
		return nil, err
	}
	desc, ok := p.descriptors[component+":"+version]
	if !ok {
		return nil, fmt.Errorf("component version %s:%s not found", component, version)
	}
	return desc, nil
}

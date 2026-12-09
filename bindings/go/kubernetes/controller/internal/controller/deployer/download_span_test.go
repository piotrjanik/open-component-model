package deployer

import (
	"bytes"
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/telemetry"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// Serial: the specs replace the global tracer provider. The suite's controllers may download resources in the
// background, so the specs only look at spans of their own component.
var _ = Describe("DownloadResourceWithOCM tracing", Serial, func() {
	const component, version = "acme.org/download-span", "v1.0.0"

	var recorder *tracetest.SpanRecorder

	BeforeEach(func() {
		recorder = tracetest.NewSpanRecorder()
		provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
		previous := otel.GetTracerProvider()
		otel.SetTracerProvider(provider)
		DeferCleanup(func(ctx SpecContext) {
			otel.SetTracerProvider(previous)
			Expect(provider.Shutdown(ctx)).To(Succeed())
		})
	})

	downloadSpan := func() sdktrace.ReadOnlySpan {
		var found []sdktrace.ReadOnlySpan
		for _, span := range recorder.Ended() {
			if span.Name() != telemetry.SpanDownloadResource {
				continue
			}
			for _, attr := range span.Attributes() {
				if attr == attribute.String(oci.AttrComponentName, component) {
					found = append(found, span)
				}
			}
		}
		Expect(found).To(HaveLen(1))
		Expect(found[0].Attributes()).To(ConsistOf(
			attribute.String(oci.AttrComponentName, component),
			attribute.String(oci.AttrComponentVersion, version),
		))
		return found[0]
	}

	DescribeTable("records one span",
		func(ctx SpecContext, access ocmruntime.Typed, wantErr bool) {
			desc := &descriptor.Descriptor{}
			desc.Component.Name = component
			desc.Component.Version = version
			res := &descriptor.Resource{Access: access}
			res.Name = "manifest"
			res.Version = version
			manifest := []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: span\n")
			repoResolver := &staticRepoResolver{repo: &staticLocalRepo{data: manifest}}

			objs, err := (&Reconciler{}).DownloadResourceWithOCM(ctx, repoResolver, desc, res, nil, nil)

			span := downloadSpan()
			if wantErr {
				Expect(err).To(HaveOccurred())
				Expect(span.Status().Code).To(Equal(codes.Error))
				return
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(objs).To(HaveLen(1))
			Expect(span.Status().Code).To(Equal(codes.Unset))
		},
		Entry("for a local resource", &v2.LocalBlob{
			Type:      ocmruntime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
			MediaType: "application/x-yaml",
		}, false),
		Entry("with an error status when the access type is unknown",
			&ocmruntime.Raw{Type: ocmruntime.NewUnversionedType("unknownAccess")}, true),
	)
})

// staticRepoResolver hands out one repository for every component.
type staticRepoResolver struct {
	resolvers.ComponentVersionRepositoryResolver
	repo repository.ComponentVersionRepository
}

func (r *staticRepoResolver) GetComponentVersionRepositoryForComponent(context.Context, string, string) (repository.ComponentVersionRepository, error) {
	return r.repo, nil
}

// staticLocalRepo serves the same local resource content for every request.
type staticLocalRepo struct {
	repository.ComponentVersionRepository
	data []byte
}

func (r *staticLocalRepo) GetLocalResource(context.Context, string, string, ocmruntime.Identity) (blob.ReadOnlyBlob, *descriptor.Resource, error) {
	return inmemory.New(bytes.NewReader(r.data)), &descriptor.Resource{}, nil
}

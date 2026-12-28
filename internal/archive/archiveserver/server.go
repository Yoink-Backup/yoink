package archiveserver

import (
	"fmt"
	"strings"

	"github.com/Yoink-Backup/yoink/internal/archive"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	openapinamer "k8s.io/apiserver/pkg/endpoints/openapi"
	"k8s.io/apiserver/pkg/registry/rest"
	genericapiserver "k8s.io/apiserver/pkg/server"
	basecompatibility "k8s.io/component-base/compatibility"
	"k8s.io/kube-openapi/pkg/util"
	"k8s.io/kube-openapi/pkg/validation/spec"

	"github.com/Yoink-Backup/yoink/internal/archive/openapi"
)

// The scheme of the archive API and its codecs. The server offers them without protobuf (textOnly): its kinds have no
// protobuf form, so a client that asks for protobuf first, as the namespace controller does, is answered in JSON.
var (
	Scheme = runtime.NewScheme()
	Codecs = serializer.NewCodecFactory(Scheme)
)

// textOnly is a codec factory that offers no protobuf.
type textOnly struct{ serializer.CodecFactory }

// SupportedMediaTypes are the factory's media types but protobuf.
func (t textOnly) SupportedMediaTypes() []runtime.SerializerInfo {
	var out []runtime.SerializerInfo
	for _, info := range t.CodecFactory.SupportedMediaTypes() {
		if info.MediaType != runtime.ContentTypeProtobuf {
			out = append(out, info)
		}
	}
	return out
}

func init() {
	if err := archive.AddToScheme(Scheme); err != nil {
		panic(err)
	}
	// what every API server answers with, unversioned: status, discovery and the group's options
	unversioned := schema.GroupVersion{Version: "v1"}
	metav1.AddToGroupVersion(Scheme, unversioned)
	Scheme.AddUnversionedTypes(unversioned, &metav1.Status{}, &metav1.APIVersions{}, &metav1.APIGroupList{},
		&metav1.APIGroup{}, &metav1.APIResourceList{})
}

// Config is what the archive API server needs beyond its generic configuration: the store of its logs, the cluster's
// recovery points and how it learns and judges its callers. The program delegates the last to the cluster's API server;
// a test supplies its own.
type Config struct {
	Store  archive.Store
	Points *archive.Points
	// Downloads reads points' files for their downloads (download.go); nil serves none.
	Downloads     Downloader
	Authenticator authenticator.Request
	Authorizer    authorizer.Authorizer
}

// NewServer is the archive API server on top of a generic server configuration whose serving the caller has set.
func NewServer(generic *genericapiserver.RecommendedConfig, c Config) (*genericapiserver.GenericAPIServer, error) {
	if c.Authenticator != nil {
		generic.Authentication.Authenticator = c.Authenticator
	}
	if c.Authorizer != nil {
		generic.Authorization.Authorizer = c.Authorizer
	}
	if generic.EffectiveVersion == nil {
		generic.EffectiveVersion = basecompatibility.NewEffectiveVersionFromString("1.0.0", "", "")
	}
	generic.MaxRequestBodyBytes = archive.MaxRequestBytes
	// the kinds' schemas, which server-side apply and kubectl explain read
	namer := openapinamer.NewDefinitionNamer(Scheme)
	generic.OpenAPIConfig = genericapiserver.DefaultOpenAPIConfig(openapi.GetOpenAPIDefinitions, namer)
	generic.OpenAPIConfig.Info.Title, generic.OpenAPIConfig.Info.Version = "Yoink! archive", archive.Version
	generic.OpenAPIV3Config = genericapiserver.DefaultOpenAPIV3Config(openapi.GetOpenAPIDefinitions, namer)
	generic.OpenAPIV3Config.Info.Title, generic.OpenAPIV3Config.Info.Version = "Yoink! archive", archive.Version
	// openapi-gen keys this module's schemas by Go import path, the namer knows kinds by REST-friendly names
	definitionName := func(name string) (string, spec.Extensions) {
		if strings.Contains(name, "/") {
			name = util.ToRESTFriendlyName(name)
		}
		return namer.GetDefinitionName(name)
	}
	generic.OpenAPIConfig.GetDefinitionName, generic.OpenAPIV3Config.GetDefinitionName = definitionName, definitionName
	generic.OpenAPIV3Config.Definitions = nil // built with the namer's names; the builder builds them anew
	generic.Serializer = textOnly{Codecs}
	server, err := generic.Complete().New("yoink-api", genericapiserver.NewEmptyDelegate())
	if err != nil {
		return nil, err
	}
	// the scheme's own parameter codec, which reads a download's query into its options (archive.PointDownloadOptions)
	group := genericapiserver.NewDefaultAPIGroupInfo(archive.Group, Scheme, runtime.NewParameterCodec(Scheme), Codecs)
	group.NegotiatedSerializer = textOnly{Codecs}
	group.VersionedResourcesStorageMap[archive.Version] = map[string]rest.Storage{
		archive.StepLogResource:       &StepLogREST{Store: c.Store},
		archive.RecoveryPointResource: &RecoveryPointREST{Points: c.Points},
		archive.RecoveryPointResource + "/" + archive.DownloadSubresource: &PointDownloadREST{Downloads: c.Downloads},
	}
	if err := server.InstallAPIGroup(&group); err != nil {
		return nil, fmt.Errorf("install the archive API: %w", err)
	}
	return server, nil
}

package frame

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pitabwire/frame/v3/client"
	"github.com/pitabwire/frame/v3/setup"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2/clientcredentials"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

// testAdminService builds, without importing common, a service descriptor that
// carries service_permissions (50000), admin_manifest (50001) and per-method
// method_permissions (50000) exactly as the real extensions are laid out.
func testAdminService(t *testing.T, withAdmin bool) protoreflect.ServiceDescriptor {
	t.Helper()
	return testAdminServiceWith(t, withAdmin, "service_widgets", "service_widgets")
}

// testAdminServiceWith lets callers choose the manifest service and the
// service_permissions namespace (either may be empty).
func testAdminServiceWith(
	t *testing.T, withAdmin bool, manifestService, permNamespace string,
) protoreflect.ServiceDescriptor {
	t.Helper()

	str := descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum()
	msg := descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
	u32 := descriptorpb.FieldDescriptorProto_TYPE_UINT32.Enum()
	opt := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	rep := descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	field := func(name string, n int32, typ *descriptorpb.FieldDescriptorProto_Type,
		lbl *descriptorpb.FieldDescriptorProto_Label, typeName string) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{Name: proto.String(name), Number: proto.Int32(n), Type: typ, Label: lbl}
		if typeName != "" {
			f.TypeName = proto.String(typeName)
		}
		return f
	}
	ext := func(name string, n int32, extendee, typeName string) *descriptorpb.FieldDescriptorProto {
		f := field(name, n, msg, opt, typeName)
		f.Extendee = proto.String(extendee)
		return f
	}

	defs := &descriptorpb.FileDescriptorProto{
		Name:       proto.String("tst/defs.proto"),
		Package:    proto.String("tst"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{"google/protobuf/descriptor.proto"},
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("ServicePermissions"), Field: []*descriptorpb.FieldDescriptorProto{
				field("namespace", 1, str, opt, ""),
			}},
			{Name: proto.String("MethodPermissions"), Field: []*descriptorpb.FieldDescriptorProto{
				field("permissions", 1, str, rep, ""),
			}},
			{Name: proto.String("Wizard"), Field: []*descriptorpb.FieldDescriptorProto{
				field("id", 1, str, opt, ""),
			}},
			{Name: proto.String("AdminManifest"), Field: []*descriptorpb.FieldDescriptorProto{
				field("schema_version", 1, u32, opt, ""),
				field("service", 2, str, opt, ""),
				field("audience_path", 3, str, opt, ""),
				field("wizards", 4, msg, rep, ".tst.Wizard"),
			}},
		},
		Extension: []*descriptorpb.FieldDescriptorProto{
			ext("service_permissions", 50000, ".google.protobuf.ServiceOptions", ".tst.ServicePermissions"),
			ext("admin_manifest", 50001, ".google.protobuf.ServiceOptions", ".tst.AdminManifest"),
			ext("method_permissions", 50000, ".google.protobuf.MethodOptions", ".tst.MethodPermissions"),
		},
	}
	defsFile, err := protodesc.NewFile(defs, protoregistry.GlobalFiles)
	require.NoError(t, err)
	exts := defsFile.Extensions()
	svcPermsExt := dynamicpb.NewExtensionType(exts.ByName("service_permissions"))
	adminExt := dynamicpb.NewExtensionType(exts.ByName("admin_manifest"))
	methodPermsExt := dynamicpb.NewExtensionType(exts.ByName("method_permissions"))
	msgs := defsFile.Messages()

	svcPerms := dynamicpb.NewMessage(msgs.ByName("ServicePermissions"))
	svcPerms.Set(svcPerms.Descriptor().Fields().ByName("namespace"), protoreflect.ValueOfString(permNamespace))

	manifest := dynamicpb.NewMessage(msgs.ByName("AdminManifest"))
	mf := manifest.Descriptor().Fields()
	manifest.Set(mf.ByName("schema_version"), protoreflect.ValueOfUint32(1))
	manifest.Set(mf.ByName("service"), protoreflect.ValueOfString(manifestService))
	manifest.Set(mf.ByName("audience_path"), protoreflect.ValueOfString("/widgets"))
	wiz := dynamicpb.NewMessage(msgs.ByName("Wizard"))
	wiz.Set(wiz.Descriptor().Fields().ByName("id"), protoreflect.ValueOfString("branding"))
	manifest.Mutable(mf.ByName("wizards")).List().Append(protoreflect.ValueOfMessage(wiz))

	svcOpts := &descriptorpb.ServiceOptions{}
	proto.SetExtension(svcOpts, svcPermsExt, svcPerms)
	if withAdmin {
		proto.SetExtension(svcOpts, adminExt, manifest)
	}

	methodOpts := func(perms ...string) *descriptorpb.MethodOptions {
		mp := dynamicpb.NewMessage(msgs.ByName("MethodPermissions"))
		l := mp.Mutable(mp.Descriptor().Fields().ByName("permissions")).List()
		for _, p := range perms {
			l.Append(protoreflect.ValueOfString(p))
		}
		o := &descriptorpb.MethodOptions{}
		proto.SetExtension(o, methodPermsExt, mp)
		return o
	}
	method := func(name string, o *descriptorpb.MethodOptions) *descriptorpb.MethodDescriptorProto {
		return &descriptorpb.MethodDescriptorProto{
			Name:       proto.String(name),
			InputType:  proto.String(".tst.Wizard"),
			OutputType: proto.String(".tst.Wizard"),
			Options:    o,
		}
	}

	svcFile, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name:       proto.String("tst/svc.proto"),
		Package:    proto.String("tst"),
		Syntax:     proto.String("proto3"),
		Dependency: []string{"tst/defs.proto"},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name:    proto.String("WidgetService"),
			Options: svcOpts,
			Method: []*descriptorpb.MethodDescriptorProto{
				method("Save", methodOpts("widget_manage", "widget_audit")),
				method("Load", methodOpts("widget_view")),
				method("Ping", nil),
			},
		}},
	}, &testResolver{defsFile})
	require.NoError(t, err)
	return svcFile.Services().ByName("WidgetService")
}

type testResolver struct{ f protoreflect.FileDescriptor }

func (r *testResolver) FindFileByPath(p string) (protoreflect.FileDescriptor, error) {
	if p == r.f.Path() {
		return r.f, nil
	}
	return protoregistry.GlobalFiles.FindFileByPath(p)
}

func (r *testResolver) FindDescriptorByName(n protoreflect.FullName) (protoreflect.Descriptor, error) {
	if d := r.f.Messages().ByName(n.Name()); d != nil && n.Parent() == r.f.Package() {
		return d, nil
	}
	return protoregistry.GlobalFiles.FindDescriptorByName(n)
}

type recordedReq struct {
	auth string
	body map[string]any
}

// adminTestServer serves a token endpoint and the registration endpoint.
// failFirst makes the first n registration calls return 503.
func adminTestServer(t *testing.T, failFirst int32) (*httptest.Server, func() []recordedReq) {
	t.Helper()
	var (
		mu   sync.Mutex
		reqs []recordedReq
		hits atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"tok-123","token_type":"Bearer","expires_in":3600}`))
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if hits.Add(1) <= failFirst {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		reqs = append(reqs, recordedReq{auth: r.Header.Get("Authorization"), body: body})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []recordedReq {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedReq(nil), reqs...)
	}
}

func adminTestService(t *testing.T, tokenURL string) (context.Context, *Service) {
	t.Helper()
	ctx := context.Background()
	svc := &Service{}
	svc.clientManager = client.NewManager(ctx,
		client.WithHTTPClientCredentials(&clientcredentials.Config{
			ClientID: "service_widgets", ClientSecret: "s", TokenURL: tokenURL,
		}),
	)
	t.Cleanup(svc.clientManager.Close)
	return ctx, svc
}

func shortDelays(t *testing.T) {
	t.Helper()
	old := permissionRegistrationDelays
	permissionRegistrationDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	t.Cleanup(func() { permissionRegistrationDelays = old })
}

func TestWithAdminRegistration_PostsManifestAndProcedures(t *testing.T) {
	srv, got := adminTestServer(t, 0)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/_internal/register/admin")
	t.Setenv(ManifestRegistrationURLEnvVar, "")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	WithAdminRegistration(testAdminService(t, true))(ctx, svc)
	step, ok := svc.Setup().Get(setup.NameAdmin)
	require.True(t, ok, "admin setup step must be registered")
	require.NoError(t, step.Run(ctx))

	reqs := got()
	require.Len(t, reqs, 1)
	require.Equal(t, "Bearer tok-123", reqs[0].auth, "registration must use the authenticated client")
	require.Equal(t, "service_widgets", reqs[0].body["service"])

	manifest, ok := reqs[0].body["manifest"].(map[string]any)
	require.True(t, ok, "manifest must be an embedded JSON object, got %T", reqs[0].body["manifest"])
	require.Equal(t, "service_widgets", manifest["service"])
	require.Equal(t, "/widgets", manifest["audiencePath"])
	require.EqualValues(t, 1, manifest["schemaVersion"])
	require.Len(t, manifest["wizards"], 1)

	require.Equal(t, map[string]any{
		"/tst.WidgetService/Save": []any{"widget_manage", "widget_audit"},
		"/tst.WidgetService/Load": []any{"widget_view"},
	}, reqs[0].body["procedures"], "procedures without method_permissions must be omitted")
}

func TestWithAdminRegistration_DerivesURLFromPermissionsURL(t *testing.T) {
	srv, got := adminTestServer(t, 0)
	t.Setenv(AdminRegistrationURLEnvVar, "")
	t.Setenv(ManifestRegistrationURLEnvVar, srv.URL+"/_internal/register/permissions")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	WithAdminRegistration(testAdminService(t, true))(ctx, svc)
	step, ok := svc.Setup().Get(setup.NameAdmin)
	require.True(t, ok)
	require.NoError(t, step.Run(ctx))
	require.Len(t, got(), 1)
}

func TestAdminRegistrationURL(t *testing.T) {
	tests := []struct {
		name, admin, perms, want string
	}{
		{"explicit wins", "https://t/x/admin", "https://t/_internal/register/permissions", "https://t/x/admin"},
		{"derived", "", "https://t/_internal/register/permissions", "https://t/_internal/register/admin"},
		{
			"derived with query", "",
			"https://t/_internal/register/permissions?x=1", "https://t/_internal/register/admin?x=1",
		},
		{"neither", "", "", ""},
		{"permissions url of unexpected shape", "", "https://t/register", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(AdminRegistrationURLEnvVar, tc.admin)
			t.Setenv(ManifestRegistrationURLEnvVar, tc.perms)
			require.Equal(t, tc.want, adminRegistrationURL())
		})
	}
}

func TestWithAdminRegistration_NoURLRegistersNoStep(t *testing.T) {
	t.Setenv(AdminRegistrationURLEnvVar, "")
	t.Setenv(ManifestRegistrationURLEnvVar, "")
	svc := &Service{}

	WithAdminRegistration(testAdminService(t, true))(context.Background(), svc)

	_, ok := svc.Setup().Get(setup.NameAdmin)
	require.False(t, ok)
}

func TestWithAdminRegistration_DescriptorWithoutExtensionIsSkipped(t *testing.T) {
	srv, got := adminTestServer(t, 0)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/admin")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	WithAdminRegistration(testAdminService(t, false))(ctx, svc)
	step, ok := svc.Setup().Get(setup.NameAdmin)
	require.True(t, ok)
	require.NoError(t, step.Run(ctx), "a descriptor without admin_manifest is skipped, not an error")
	require.Empty(t, got())
}

func TestWithAdminRegistration_RetriesThenSucceeds(t *testing.T) {
	shortDelays(t)
	srv, got := adminTestServer(t, 2)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/admin")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	WithAdminRegistration(testAdminService(t, true))(ctx, svc)
	step, _ := svc.Setup().Get(setup.NameAdmin)
	require.NoError(t, step.Run(ctx))
	require.Len(t, got(), 1, "one accepted request after two 503s")
}

func TestWithAdminRegistration_FailsClosedAfterRetries(t *testing.T) {
	shortDelays(t)
	srv, got := adminTestServer(t, 1000)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/admin")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	WithAdminRegistration(testAdminService(t, true))(ctx, svc)
	step, _ := svc.Setup().Get(setup.NameAdmin)
	err := step.Run(ctx)
	require.Error(t, err)
	require.Contains(t, err.Error(), "admin manifest")
	require.Empty(t, got())
}

func TestWithAdminRegistration_StopsOnCancelledContext(t *testing.T) {
	srv, _ := adminTestServer(t, 1000)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/admin")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	WithAdminRegistration(testAdminService(t, true))(ctx, svc)
	step, _ := svc.Setup().Get(setup.NameAdmin)
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	require.Error(t, step.Run(cctx))
}

func TestWithAdminRegistration_AccumulatesAcrossCalls(t *testing.T) {
	srv, got := adminTestServer(t, 0)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/admin")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	sd := testAdminService(t, true)
	WithAdminRegistration(sd)(ctx, svc)
	WithAdminRegistration(sd)(ctx, svc)
	step, _ := svc.Setup().Get(setup.NameAdmin)
	require.NoError(t, step.Run(ctx))
	require.Len(t, got(), 2)
}

func TestStandardRoleName_Moderator(t *testing.T) {
	require.Equal(t, "moderator", standardRoleName(7))
}

// A descriptor binding ROLE_MODERATOR (7) publishes role_bindings["moderator"].
func TestExtractRoleBindings_PublishesModeratorBinding(t *testing.T) {
	fdp := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("tst/roles.proto"),
		Package: proto.String("tstroles"),
		Syntax:  proto.String("proto3"),
		EnumType: []*descriptorpb.EnumDescriptorProto{{
			Name: proto.String("StandardRole"),
			Value: []*descriptorpb.EnumValueDescriptorProto{
				{Name: proto.String("ROLE_UNSPECIFIED"), Number: proto.Int32(0)},
				{Name: proto.String("ROLE_OWNER"), Number: proto.Int32(1)},
				{Name: proto.String("ROLE_MODERATOR"), Number: proto.Int32(7)},
			},
		}},
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("RoleBinding"),
			Field: []*descriptorpb.FieldDescriptorProto{
				{
					Name: proto.String("role"), Number: proto.Int32(1),
					Type:     descriptorpb.FieldDescriptorProto_TYPE_ENUM.Enum(),
					Label:    descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum(),
					TypeName: proto.String(".tstroles.StandardRole"),
				},
				{
					Name: proto.String("permissions"), Number: proto.Int32(2),
					Type:  descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(),
					Label: descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
				},
			},
		}},
	}
	file, err := protodesc.NewFile(fdp, protoregistry.GlobalFiles)
	require.NoError(t, err)
	rb := dynamicpb.NewMessage(file.Messages().ByName("RoleBinding"))
	fields := rb.Descriptor().Fields()
	rb.Set(fields.ByName("role"), protoreflect.ValueOfEnum(7))
	rb.Mutable(fields.ByName("permissions")).List().Append(protoreflect.ValueOfString("moderation_manage"))
	holder := &roleBindingList{items: []protoreflect.Message{rb}}
	got := extractRoleBindings(holder)
	require.Equal(t, map[string][]string{"moderator": {"moderation_manage"}}, got)
}

type roleBindingList struct{ items []protoreflect.Message }

func (l *roleBindingList) Len() int { return len(l.items) }
func (l *roleBindingList) Get(i int) protoreflect.Value {
	return protoreflect.ValueOfMessage(l.items[i])
}
func (l *roleBindingList) Set(int, protoreflect.Value)       { panic("read only") }
func (l *roleBindingList) Append(protoreflect.Value)         { panic("read only") }
func (l *roleBindingList) AppendMutable() protoreflect.Value { panic("read only") }
func (l *roleBindingList) Truncate(int)                      { panic("read only") }
func (l *roleBindingList) NewElement() protoreflect.Value    { panic("read only") }
func (l *roleBindingList) IsValid() bool                     { return true }

func TestAdminRegistrationURL_TrailingSlash(t *testing.T) {
	t.Setenv(AdminRegistrationURLEnvVar, "")
	t.Setenv(ManifestRegistrationURLEnvVar, "https://t/_internal/register/permissions/")
	require.Equal(t, "https://t/_internal/register/admin", adminRegistrationURL())
}

func TestWithAdminRegistration_RunsAfterPermissionsRegardlessOfOptionOrder(t *testing.T) {
	srv, _ := adminTestServer(t, 0)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/admin")
	t.Setenv(ManifestRegistrationURLEnvVar, srv.URL+"/permissions")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	var order []string
	svc.Setup().RegisterFunc(setup.NameMigrate, func(context.Context) error {
		order = append(order, setup.NameMigrate)
		return nil
	})
	sd := testAdminService(t, true)
	WithAdminRegistration(sd)(ctx, svc)
	WithPermissionRegistration(sd)(ctx, svc)
	// Observe order through the registered step names the registry will run.
	require.Equal(t, []string{setup.NameMigrate, setup.NameAdmin, setup.NamePermissions}, svc.Setup().Names())

	var ran []string
	for _, name := range []string{setup.NameAdmin, setup.NamePermissions} {
		step, _ := svc.Setup().Get(name)
		svc.Setup().RegisterFunc(name, func(c context.Context) error {
			ran = append(ran, name)
			return step.Run(c)
		})
	}
	require.NoError(t, svc.RunSetup(ctx))
	require.Equal(t, []string{setup.NamePermissions, setup.NameAdmin}, ran, "admin must run after permissions")
}

func TestWithAdminRegistration_ErrorsWhenServiceNameUnknown(t *testing.T) {
	srv, got := adminTestServer(t, 0)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/admin")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	WithAdminRegistration(testAdminServiceWith(t, true, "", ""))(ctx, svc)
	step, _ := svc.Setup().Get(setup.NameAdmin)
	require.ErrorIs(t, step.Run(ctx), errAdminServiceUnset)
	require.Empty(t, got(), "nothing may be posted with an empty service")
}

func TestWithAdminRegistration_PublishesOthersThenReturnsFirstError(t *testing.T) {
	srv, got := adminTestServer(t, 0)
	t.Setenv(AdminRegistrationURLEnvVar, srv.URL+"/admin")
	ctx, svc := adminTestService(t, srv.URL+"/token")

	WithAdminRegistration(
		testAdminServiceWith(t, true, "", ""),
		testAdminService(t, true),
	)(ctx, svc)
	step, _ := svc.Setup().Get(setup.NameAdmin)
	require.ErrorIs(t, step.Run(ctx), errAdminServiceUnset)
	require.Len(t, got(), 1, "the valid descriptor is still published")
}

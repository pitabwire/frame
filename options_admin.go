package frame

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/pitabwire/util"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/pitabwire/frame/v3/setup"
)

// AdminRegistrationURLEnvVar is the environment variable that provides the
// full URL for admin manifest registration. When unset the URL is derived from
// PERMISSIONS_REGISTRATION_URL (see WithAdminRegistration).
const AdminRegistrationURLEnvVar = "ADMIN_REGISTRATION_URL"

// AdminRegistrationPath is the default HTTP path for the internal admin
// manifest registration endpoint on the tenancy service.
const AdminRegistrationPath = "/_internal/register/admin"

// adminManifestExtNumber is the proto extension field number of
// AdminManifest on google.protobuf.ServiceOptions, as defined in
// common/v1/admin.proto.
const adminManifestExtNumber protoreflect.FieldNumber = 50001

// methodPermissionsExtNumber is the extension field number of MethodPermissions
// on google.protobuf.MethodOptions, as defined in common/v1/permissions.proto.
const methodPermissionsExtNumber protoreflect.FieldNumber = 50000

// Proto field numbers within AdminManifest and MethodPermissions.
const (
	fieldAdminService       protoreflect.FieldNumber = 2
	fieldMethodPermissions  protoreflect.FieldNumber = 1
	adminRegistrationLabel                           = "admin manifest"
	permissionsPathSuffix                            = "/permissions"
	adminRegistrationSuffix                          = "/admin"
)

var errAdminServiceUnset = errors.New(
	"admin manifest has no service and the descriptor has no service_permissions namespace")

// WithAdminRegistration registers a setup.Step named setup.NameAdmin that
// publishes the admin manifest(s) declared on the given service descriptors via
// the common.v1.admin_manifest service option.
//
// Like WithPermissionRegistration it is a setup-path option only: wire it on
// the setup Job, never on the runtime Init. Descriptors accumulate across
// calls. A descriptor without the extension is skipped with a warning.
//
// The URL is ADMIN_REGISTRATION_URL, or, when that is unset,
// PERMISSIONS_REGISTRATION_URL with its trailing "/permissions" replaced by
// "/admin". With neither, no step is registered.
//
// The body is
//
//	{"service": <manifest.service>,
//	 "manifest": <AdminManifest as protojson>,
//	 "procedures": {<procedure>: [<permission>, ...]}}
//
// where procedures is built from the descriptor's method_permissions, so
// tenancy can verify every manifest procedure has a permission. Publishing
// uses the service's authenticated HTTP client with the same retry schedule
// and fail-closed behaviour as permission manifests.
//
// The admin step always runs after the permissions step, whatever order the
// options are applied in.
func WithAdminRegistration(sds ...protoreflect.ServiceDescriptor) Option {
	return func(_ context.Context, s *Service) {
		registrationURL := adminRegistrationURL()
		if registrationURL == "" {
			if permURL := os.Getenv(ManifestRegistrationURLEnvVar); permURL != "" &&
				os.Getenv(AdminRegistrationURLEnvVar) == "" {
				util.Log(context.Background()).WithField("url_env", ManifestRegistrationURLEnvVar).
					Warn("admin registration skipped: " + ManifestRegistrationURLEnvVar +
						" does not end in /permissions; set " + AdminRegistrationURLEnvVar)
			}
			return
		}
		for _, sd := range sds {
			if sd != nil {
				s.adminManifestSDs = append(s.adminManifestSDs, sd)
			}
		}
		if len(s.adminManifestSDs) == 0 {
			return
		}
		// Tenancy rejects an admin manifest whose namespace has no registered
		// permissions, so admin always runs after permissions.
		s.Setup().RunAfter(setup.NameAdmin, setup.NamePermissions)
		s.Setup().Register(setup.Func{
			StepName: setup.NameAdmin,
			Fn: func(ctx context.Context) error {
				return s.publishAllAdminManifests(ctx, registrationURL)
			},
		})
	}
}

// adminRegistrationURL resolves the admin registration URL, or "" when none
// is configured or derivable.
func adminRegistrationURL() string {
	if u := os.Getenv(AdminRegistrationURLEnvVar); u != "" {
		return u
	}
	permURL := os.Getenv(ManifestRegistrationURLEnvVar)
	if permURL == "" {
		return ""
	}
	parsed, err := url.Parse(permURL)
	if err != nil {
		return ""
	}
	path := strings.TrimRight(parsed.Path, "/")
	if !strings.HasSuffix(path, permissionsPathSuffix) {
		return ""
	}
	parsed.Path = strings.TrimSuffix(path, permissionsPathSuffix) + adminRegistrationSuffix
	if parsed.RawPath != "" {
		raw := strings.TrimRight(parsed.RawPath, "/")
		parsed.RawPath = strings.TrimSuffix(raw, permissionsPathSuffix) + adminRegistrationSuffix
	}
	return parsed.String()
}

func (s *Service) publishAllAdminManifests(ctx context.Context, registrationURL string) error {
	var firstErr error
	published := 0
	for _, sd := range s.adminManifestSDs {
		body, name, err := buildAdminRegistration(sd)
		if err == nil && body != nil {
			err = publishWithRetrySync(ctx, s, registrationURL, adminRegistrationLabel, name, body)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("admin manifest for %s: %w", sd.FullName(), err)
			}
			continue
		}
		if body == nil {
			util.Log(ctx).WithField("service", string(sd.FullName())).
				Warn("setup admin: no admin_manifest extension on descriptor; skipping")
			continue
		}
		published++
	}
	if firstErr != nil {
		return firstErr
	}
	if published == 0 {
		util.Log(ctx).Warn("setup admin: no manifests published (all descriptors lacked admin_manifest)")
		return nil
	}
	util.Log(ctx).WithField("manifests", published).Info("setup admin: manifests registered")
	return nil
}

// buildAdminRegistration builds the registration body for a service descriptor.
// It returns a nil body when the descriptor carries no admin_manifest.
func buildAdminRegistration(sd protoreflect.ServiceDescriptor) (map[string]any, string, error) {
	manifestMsg := findServiceExtension(sd, adminManifestExtNumber)
	if manifestMsg == nil {
		return nil, "", nil
	}

	raw, err := protojson.Marshal(manifestMsg.Interface())
	if err != nil {
		return nil, "", fmt.Errorf("marshal admin manifest: %w", err)
	}

	name := ""
	if f := manifestMsg.Descriptor().Fields().ByNumber(fieldAdminService); f != nil {
		name = manifestMsg.Get(f).String()
	}
	if name == "" {
		if pm := findServiceExtension(sd, servicePermissionsExtNumber); pm != nil {
			if f := pm.Descriptor().Fields().ByNumber(fieldNamespace); f != nil {
				name = pm.Get(f).String()
			}
		}
	}

	if name == "" {
		return nil, "", errAdminServiceUnset
	}

	return map[string]any{
		"service":    name,
		"manifest":   json.RawMessage(raw),
		"procedures": buildProcedurePermissions(sd),
	}, name, nil
}

// findServiceExtension returns the message stored in the service option
// extension with the given field number, or nil.
func findServiceExtension(sd protoreflect.ServiceDescriptor, number protoreflect.FieldNumber) protoreflect.Message {
	opts := sd.Options()
	if opts == nil {
		return nil
	}
	var found protoreflect.Message
	opts.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		if fd.Number() != number || !fd.IsExtension() || fd.Message() == nil {
			return true
		}
		found = v.Message()
		return false
	})
	return found
}

// buildProcedurePermissions maps "/<package.Service>/<Method>" to the
// permissions declared by the method's method_permissions extension. Methods
// without permissions are omitted.
func buildProcedurePermissions(sd protoreflect.ServiceDescriptor) map[string][]string {
	procedures := make(map[string][]string)
	methods := sd.Methods()
	for i := range methods.Len() {
		md := methods.Get(i)
		opts := md.Options()
		if opts == nil {
			continue
		}
		opts.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			if fd.Number() != methodPermissionsExtNumber || !fd.IsExtension() || fd.Message() == nil {
				return true
			}
			mp := v.Message()
			pf := mp.Descriptor().Fields().ByNumber(fieldMethodPermissions)
			if pf == nil {
				return false
			}
			list := mp.Get(pf).List()
			perms := make([]string, 0, list.Len())
			for j := range list.Len() {
				perms = append(perms, list.Get(j).String())
			}
			if len(perms) > 0 {
				procedures[fmt.Sprintf("/%s/%s", sd.FullName(), md.Name())] = perms
			}
			return false
		})
	}
	return procedures
}

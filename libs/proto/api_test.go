package proto_test

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go/buf/validate"
	"buf.build/go/protovalidate"
	"google.golang.org/genproto/googleapis/api/annotations"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	adminv1 "github.com/caredai/gstor/libs/proto/gen/go/gstor/admin/v1"
	storagev1 "github.com/caredai/gstor/libs/proto/gen/go/gstor/storage/v1"
)

// files returns the registered descriptors of the gstor API files.
func files() []protoreflect.FileDescriptor {
	var out []protoreflect.FileDescriptor
	protoregistry.GlobalFiles.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		if strings.HasPrefix(fd.Path(), "gstor/") {
			out = append(out, fd)
		}
		return true
	})
	slices.SortFunc(out, func(a, b protoreflect.FileDescriptor) int { return strings.Compare(a.Path(), b.Path()) })
	return out
}

func methods() []protoreflect.MethodDescriptor {
	var out []protoreflect.MethodDescriptor
	for _, fd := range files() {
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				out = append(out, sd.Methods().Get(j))
			}
		}
	}
	return out
}

func TestEverySourceFileIsRegistered(t *testing.T) {
	var sources []string
	err := filepath.WalkDir("gstor", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".proto") {
			sources = append(sources, filepath.ToSlash(path))
		}
		return err
	})
	if err != nil {
		t.Fatalf("walk gstor: %v", err)
	}
	var registered []string
	for _, fd := range files() {
		registered = append(registered, fd.Path())
	}
	slices.Sort(sources)
	if !slices.Equal(registered, sources) {
		t.Errorf("registered files = %v, want = %v (regenerate, or import the new package)", registered, sources)
	}
}

func TestEveryRPCHasAnHTTPAnnotation(t *testing.T) {
	for _, md := range methods() {
		rule, _ := proto.GetExtension(md.Options(), annotations.E_Http).(*annotations.HttpRule)
		if rule == nil || rule.GetPattern() == nil {
			t.Errorf("%s: google.api.http = none, want = a binding", md.FullName())
		}
	}
}

func TestRequiredFieldsAreValidated(t *testing.T) {
	for _, md := range methods() {
		in := md.Input()
		for i := range in.Fields().Len() {
			fd := in.Fields().Get(i)
			behaviors, _ := proto.GetExtension(fd.Options(), annotations.E_FieldBehavior).([]annotations.FieldBehavior)
			if !slices.Contains(behaviors, annotations.FieldBehavior_REQUIRED) {
				continue
			}
			rules, _ := proto.GetExtension(fd.Options(), validate.E_Field).(*validate.FieldRules)
			if !rules.GetRequired() {
				t.Errorf("%s: buf.validate required = false, want = true", fd.FullName())
			}
		}
	}
}

func TestValidation(t *testing.T) {
	v, err := protovalidate.New()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		msg  proto.Message
		ok   bool
	}{
		{"bucket", storagev1.CreateBucketRequest_builder{Bucket: storagev1.Bucket_builder{Id: proto.String("avatars")}.Build()}.Build(), true},
		{"bucket without ID", storagev1.CreateBucketRequest_builder{Bucket: &storagev1.Bucket{}}.Build(), false},
		{"no bucket", &storagev1.CreateBucketRequest{}, false},
		{"no bucket ID", &storagev1.GetBucketRequest{}, false},
		{"empty delete", storagev1.DeleteObjectsRequest_builder{BucketId: proto.String("b")}.Build(), false},
		{"page size", storagev1.ListObjectsRequest_builder{BucketId: proto.String("b"), PageSize: proto.Int32(1001)}.Build(), false},
		{"sort column", storagev1.ListObjectsRequest_builder{BucketId: proto.String("b"), SortColumn: proto.String("size")}.Build(), false},
		{"tenant ID", adminv1.PutTenantRequest_builder{Tenant: adminv1.Tenant_builder{
			Id: proto.String("Bad_ID"), DatabaseUrl: proto.String("postgres://x"), JwtSecret: proto.String("s"),
			AnonKey: proto.String("a"), ServiceKey: proto.String("s"),
		}.Build()}.Build(), false},
		{"tenant", adminv1.PutTenantRequest_builder{Tenant: adminv1.Tenant_builder{
			Id: proto.String("t1"), DatabaseUrl: proto.String("postgres://x"), JwtSecret: proto.String("s"),
			AnonKey: proto.String("a"), ServiceKey: proto.String("s"),
		}.Build()}.Build(), true},
		{"signing key alg", adminv1.RollSigningKeyRequest_builder{TenantId: proto.String("t"), Alg: proto.String("RS256")}.Build(), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := v.Validate(tc.msg)
			if got := err == nil; got != tc.ok {
				t.Errorf("Validate valid = %v, want = %v (%v)", got, tc.ok, err)
			}
		})
	}
}

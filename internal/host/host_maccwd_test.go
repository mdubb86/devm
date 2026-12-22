package host

import (
	"context"
	"io"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// Every host call that takes a mac_cwd refuses a relative one before
// doing anything with it: found from the proto, so a new call is
// covered without being listed.
func TestEveryMacCwdCallRefusesARelativePath(t *testing.T) {
	client := reflect.ValueOf(freshHost(t))

	svc := hostv1.File_devm_host_v1_host_proto.Services().ByName("HostService")
	methods := svc.Methods()
	checked := 0
	for i := 0; i < methods.Len(); i++ {
		m := methods.Get(i)
		in := m.Input()
		if in.Fields().ByName("mac_cwd") == nil {
			continue
		}
		checked++
		t.Run(string(m.Name()), func(t *testing.T) {
			mt, err := protoregistry.GlobalTypes.FindMessageByName(in.FullName())
			require.NoError(t, err)
			req := mt.New()
			set := func(name, value string) {
				if f := in.Fields().ByName(protoreflect.Name(name)); f != nil {
					req.Set(f, protoreflect.ValueOfString(value))
				}
			}
			set("project", "p")
			set("function", "build")
			set("mac_cwd", "proj")

			out := client.MethodByName(string(m.Name())).Call([]reflect.Value{
				reflect.ValueOf(context.Background()), reflect.ValueOf(req.Interface().(proto.Message)),
			})
			err = callError(out, m.IsStreamingServer())
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
			assert.Equal(t, `mac_cwd "proj" is not an absolute path`, status.Convert(err).Message())
		})
	}
	assert.Equal(t, 10, checked, "the calls that take a mac_cwd")
}

// callError is the error a reflected host client call ended with: its
// own, or for a stream the first receive's.
func callError(out []reflect.Value, streaming bool) error {
	if err, _ := out[1].Interface().(error); err != nil {
		return err
	}
	if !streaming {
		return nil
	}
	recv := out[0].MethodByName("Recv").Call(nil)
	if err, _ := recv[1].Interface().(error); err != nil && err != io.EOF {
		return err
	}
	return nil
}

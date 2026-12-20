package nibexecutorv1

import (
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func TestExecutorDescriptorCompatibility(t *testing.T) {
	const path = "nib/executor/v1/executor.proto"
	if File_nib_executor_v1_executor_proto == nil {
		t.Fatal("baseline descriptor symbol File_nib_executor_v1_executor_proto is nil")
	}
	if got := File_nib_executor_v1_executor_proto.Path(); got != path {
		t.Fatalf("descriptor path = %q, want %q", got, path)
	}
	registered, err := protoregistry.GlobalFiles.FindFileByPath(path)
	if err != nil {
		t.Fatalf("FindFileByPath(%q): %v", path, err)
	}
	if registered != File_nib_executor_v1_executor_proto {
		t.Fatalf("registered descriptor %p != exported descriptor %p", registered, File_nib_executor_v1_executor_proto)
	}
	for name, svc := range map[string]protoreflect.ServiceDescriptor{
		"ExecutorPlugin": File_nib_executor_v1_executor_proto.Services().ByName("ExecutorPlugin"),
		"RuntimeService": File_nib_executor_v1_executor_proto.Services().ByName("RuntimeService"),
	} {
		if svc == nil {
			t.Fatalf("service %s missing from descriptor", name)
		}
	}
	desc, err := protoregistry.GlobalFiles.FindDescriptorByName("nib.executor.v1.ExecutorPlugin")
	if err != nil {
		t.Fatalf("FindDescriptorByName(ExecutorPlugin): %v", err)
	}
	if desc.ParentFile().Path() != path {
		t.Fatalf("ExecutorPlugin parent file = %q, want %q", desc.ParentFile().Path(), path)
	}
	desc, err = protoregistry.GlobalFiles.FindDescriptorByName("nib.executor.v1.RuntimeService")
	if err != nil {
		t.Fatalf("FindDescriptorByName(RuntimeService): %v", err)
	}
	if desc.ParentFile().Path() != path {
		t.Fatalf("RuntimeService parent file = %q, want %q", desc.ParentFile().Path(), path)
	}
	for name, rawMeta := range map[string]any{
		"ExecutorPlugin": ExecutorPlugin_ServiceDesc.Metadata,
		"RuntimeService": RuntimeService_ServiceDesc.Metadata,
	} {
		meta, ok := rawMeta.(string)
		if !ok {
			t.Fatalf("%s ServiceDesc.Metadata type = %T, want string", name, rawMeta)
		}
		if meta != path {
			t.Fatalf("%s ServiceDesc.Metadata = %q, want %q", name, meta, path)
		}
		if _, err := protoregistry.GlobalFiles.FindFileByPath(meta); err != nil {
			t.Fatalf("%s ServiceDesc.Metadata %q not registered: %v", name, meta, err)
		}
	}
}

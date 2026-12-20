package grpcutf8_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

func testRootDescriptor(t *testing.T) protoreflect.MessageDescriptor {
	t.Helper()
	file := &descriptorpb.FileDescriptorProto{
		Syntax:  proto.String("proto3"),
		Name:    proto.String("grpcutf8_test.proto"),
		Package: proto.String("grpcutf8test"),
		MessageType: []*descriptorpb.DescriptorProto{
			{
				Name: proto.String("Child"),
				Field: []*descriptorpb.FieldDescriptorProto{
					scalarField("text", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
					scalarField("raw", 2, descriptorpb.FieldDescriptorProto_TYPE_BYTES, ""),
				},
			},
			{
				Name:      proto.String("Root"),
				OneofDecl: []*descriptorpb.OneofDescriptorProto{{Name: proto.String("choice")}},
				NestedType: []*descriptorpb.DescriptorProto{
					mapEntryType("StrMapEntry", descriptorpb.FieldDescriptorProto_TYPE_STRING),
					mapEntryType("IntStrMapEntry", descriptorpb.FieldDescriptorProto_TYPE_INT32),
				},
				Field: []*descriptorpb.FieldDescriptorProto{
					scalarField("scalar", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
					repeatedField("repeated_text", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
					scalarField("raw", 3, descriptorpb.FieldDescriptorProto_TYPE_BYTES, ""),
					scalarField("child", 4, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".grpcutf8test.Child"),
					repeatedField("children", 5, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".grpcutf8test.Child"),
					repeatedField("str_map", 6, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".grpcutf8test.Root.StrMapEntry"),
					repeatedField("int_str_map", 7, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".grpcutf8test.Root.IntStrMapEntry"),
					oneofField(scalarField("oneof_text", 8, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""), 0),
					oneofField(scalarField("oneof_child", 9, descriptorpb.FieldDescriptorProto_TYPE_MESSAGE, ".grpcutf8test.Child"), 0),
				},
			},
		},
	}
	desc, err := protodesc.NewFile(file, nil)
	require.NoError(t, err)
	root := desc.Messages().ByName("Root")
	require.NotNil(t, root)
	return root
}

func scalarField(name string, number int32, typ descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
	return fieldWithLabel(name, number, descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL, typ, typeName)
}

func repeatedField(name string, number int32, typ descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
	return fieldWithLabel(name, number, descriptorpb.FieldDescriptorProto_LABEL_REPEATED, typ, typeName)
}

func fieldWithLabel(
	name string,
	number int32,
	label descriptorpb.FieldDescriptorProto_Label,
	typ descriptorpb.FieldDescriptorProto_Type,
	typeName string,
) *descriptorpb.FieldDescriptorProto {
	fd := &descriptorpb.FieldDescriptorProto{
		Name:   proto.String(name),
		Number: proto.Int32(number),
		Label:  label.Enum(),
		Type:   typ.Enum(),
	}
	if typeName != "" {
		fd.TypeName = proto.String(typeName)
	}
	return fd
}

func mapEntryType(name string, keyType descriptorpb.FieldDescriptorProto_Type) *descriptorpb.DescriptorProto {
	return &descriptorpb.DescriptorProto{
		Name:    proto.String(name),
		Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
		Field: []*descriptorpb.FieldDescriptorProto{
			scalarField("key", 1, keyType, ""),
			scalarField("value", 2, descriptorpb.FieldDescriptorProto_TYPE_STRING, ""),
		},
	}
}

func oneofField(fd *descriptorpb.FieldDescriptorProto, index int32) *descriptorpb.FieldDescriptorProto {
	fd.OneofIndex = proto.Int32(index)
	return fd
}

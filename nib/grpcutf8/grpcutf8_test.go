package grpcutf8_test

import (
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/lonegunmanb/sofa/nib/grpcutf8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

func fieldByName(t *testing.T, msg protoreflect.Message, name string) protoreflect.FieldDescriptor {
	t.Helper()
	fd := msg.Descriptor().Fields().ByName(protoreflect.Name(name))
	require.NotNil(t, fd, "field %q must exist", name)
	return fd
}

func dirtyRootMessage(t *testing.T) *dynamicpb.Message {
	t.Helper()
	desc := testRootDescriptor(t)
	msg := dynamicpb.NewMessage(desc)
	msg.Set(fieldByName(t, msg, "scalar"), protoreflect.ValueOfString("scalar \xff"))
	repeated := msg.Mutable(fieldByName(t, msg, "repeated_text")).List()
	repeated.Append(protoreflect.ValueOfString("ok"))
	repeated.Append(protoreflect.ValueOfString("bad \xfe"))
	msg.Set(fieldByName(t, msg, "raw"), protoreflect.ValueOfBytes([]byte{0xff, 0xfe}))
	child := msg.Mutable(fieldByName(t, msg, "child")).Message()
	child.Set(fieldByName(t, child, "text"), protoreflect.ValueOfString("child \x80"))
	children := msg.Mutable(fieldByName(t, msg, "children")).List()
	children.AppendMutable().Message().Set(fieldByName(t, child, "text"), protoreflect.ValueOfString("list \x80"))
	msg.Set(fieldByName(t, msg, "oneof_text"), protoreflect.ValueOfString("oneof \x80"))
	strMap := msg.Mutable(fieldByName(t, msg, "str_map")).Map()
	strMap.Set(protoreflect.ValueOfString("valid").MapKey(), protoreflect.ValueOfString("map value \xff"))
	intMap := msg.Mutable(fieldByName(t, msg, "int_str_map")).Map()
	intMap.Set(protoreflect.ValueOfInt32(7).MapKey(), protoreflect.ValueOfString("int map \xff"))
	return msg
}

func TestValidUTF8(t *testing.T) {
	t.Parallel()

	rootDesc := testRootDescriptor(t)
	clean := dynamicpb.NewMessage(rootDesc)
	clean.Set(fieldByName(t, clean, "scalar"), protoreflect.ValueOfString("valid"))
	clean.Set(fieldByName(t, clean, "raw"), protoreflect.ValueOfBytes([]byte{0xff}))
	clean.Mutable(fieldByName(t, clean, "str_map")).Map().Set(
		protoreflect.ValueOfString("key").MapKey(), protoreflect.ValueOfString("value"))

	var typedNil *descriptorpb.FileDescriptorProto
	invalidScalar := &descriptorpb.FileDescriptorProto{Name: proto.String("bad \xff")}
	invalidRepeated := &descriptorpb.FileDescriptorProto{
		Name:       proto.String("valid"),
		Dependency: []string{"dep", "bad \xfe"},
	}
	invalidNested := &descriptorpb.FileDescriptorProto{
		Name: proto.String("valid"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("nested \x80"),
		}},
	}
	cleanStruct := &structpb.Struct{Fields: map[string]*structpb.Value{
		"key": structpb.NewStringValue("value"),
	}}
	dirtyStructKey := &structpb.Struct{Fields: map[string]*structpb.Value{
		"bad \xff": structpb.NewStringValue("value"),
	}}
	dirtyStructValue := &structpb.Struct{Fields: map[string]*structpb.Value{
		"key": structpb.NewStringValue("bad \xfe"),
	}}
	dirtyList := &structpb.ListValue{Values: []*structpb.Value{
		structpb.NewStringValue("bad \x80"),
	}}

	tests := []struct {
		name string
		msg  proto.Message
		want bool
	}{
		{name: "nil interface", msg: nil, want: true},
		{name: "typed nil generated message", msg: typedNil, want: true},
		{name: "clean generated message", msg: &descriptorpb.FileDescriptorProto{Name: proto.String("ok")}, want: true},
		{name: "clean dynamic message with bytes", msg: clean, want: true},
		{name: "invalid scalar generated message", msg: invalidScalar, want: false},
		{name: "invalid repeated string", msg: invalidRepeated, want: false},
		{name: "invalid nested message", msg: invalidNested, want: false},
		{name: "clean generated map and oneof", msg: cleanStruct, want: true},
		{name: "invalid generated map key", msg: dirtyStructKey, want: false},
		{name: "invalid generated map value", msg: dirtyStructValue, want: false},
		{name: "invalid generated repeated message", msg: dirtyList, want: false},
		{name: "invalid dynamic scalar", msg: dirtyRootMessage(t), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, grpcutf8.ValidUTF8(tc.msg))
		})
	}
}

func TestValidUTF8CleanPathDoesNotAllocate(t *testing.T) {
	cleanStruct := &structpb.Struct{Fields: map[string]*structpb.Value{
		"key": structpb.NewStringValue("value"),
	}}
	rootDesc := testRootDescriptor(t)
	cleanDynamic := dynamicpb.NewMessage(rootDesc)
	cleanDynamic.Set(fieldByName(t, cleanDynamic, "scalar"), protoreflect.ValueOfString("valid"))
	cleanDynamic.Mutable(fieldByName(t, cleanDynamic, "str_map")).Map().Set(
		protoreflect.ValueOfString("key").MapKey(),
		protoreflect.ValueOfString("value"),
	)
	cases := []struct {
		name string
		msg  proto.Message
	}{
		{name: "scalar", msg: &wrapperspb.StringValue{Value: "clean"}},
		{name: "repeated strings", msg: &descriptorpb.FileDescriptorProto{Dependency: []string{"a.proto", "b.proto"}}},
		{name: "map with oneof value", msg: cleanStruct},
		{name: "repeated messages", msg: &structpb.ListValue{Values: []*structpb.Value{
			structpb.NewStringValue("one"),
			structpb.NewStringValue("two"),
		}}},
		{name: "dynamic message with map", msg: cleanDynamic},
	}
	for _, tc := range cases {
		require.True(t, grpcutf8.ValidUTF8(tc.msg), tc.name)
		allocs := testing.AllocsPerRun(1000, func() {
			_ = grpcutf8.ValidUTF8(tc.msg)
		})
		assert.Zero(t, allocs, "%s clean path must not allocate", tc.name)
	}
}

func TestSanitizeCloneReturnsCleanMessageUnchanged(t *testing.T) {
	t.Parallel()
	rootDesc := testRootDescriptor(t)
	msg := dynamicpb.NewMessage(rootDesc)
	msg.Set(fieldByName(t, msg, "scalar"), protoreflect.ValueOfString("valid"))

	got := grpcutf8.SanitizeClone(msg)
	require.Same(t, msg, got, "clean messages must not be cloned")
}

func TestSanitizeCloneTypedNilDoesNotPanic(t *testing.T) {
	t.Parallel()
	var typedNil *descriptorpb.FileDescriptorProto

	var got proto.Message
	require.NotPanics(t, func() {
		got = grpcutf8.SanitizeClone(typedNil)
	})
	assert.Equal(t, proto.Message(typedNil), got)
	assert.False(t, got.ProtoReflect().IsValid())
}

func TestSanitizeCloneSanitizesDirtyMessageWithoutMutatingOriginal(t *testing.T) {
	t.Parallel()
	original := dirtyRootMessage(t)
	got := grpcutf8.SanitizeClone(original)
	require.NotSame(t, original, got)
	assert.False(t, grpcutf8.ValidUTF8(original), "the original dirty message must stay untouched")
	assert.True(t, grpcutf8.ValidUTF8(got))

	clean := got.(*dynamicpb.Message)
	assert.Equal(t, "scalar \uFFFD", clean.Get(fieldByName(t, clean, "scalar")).String())
	assert.Equal(t, []byte{0xff, 0xfe}, clean.Get(fieldByName(t, clean, "raw")).Bytes(), "bytes fields are skipped")

	repeated := clean.Get(fieldByName(t, clean, "repeated_text")).List()
	assert.Equal(t, "bad \uFFFD", repeated.Get(1).String())
	child := clean.Get(fieldByName(t, clean, "child")).Message()
	assert.Equal(t, "child \uFFFD", child.Get(fieldByName(t, child, "text")).String())
	children := clean.Get(fieldByName(t, clean, "children")).List()
	assert.Equal(t, "list \uFFFD", children.Get(0).Message().Get(fieldByName(t, child, "text")).String())
	assert.Equal(t, "oneof \uFFFD", clean.Get(fieldByName(t, clean, "oneof_text")).String())
	strMap := clean.Get(fieldByName(t, clean, "str_map")).Map()
	assert.Equal(t, "map value \uFFFD", strMap.Get(protoreflect.ValueOfString("valid").MapKey()).String())
	intMap := clean.Get(fieldByName(t, clean, "int_str_map")).Map()
	assert.Equal(t, "int map \uFFFD", intMap.Get(protoreflect.ValueOfInt32(7).MapKey()).String())
}

func TestSanitizeCloneMapKeyCollisionsAreDeterministicAndPreserveValidKeys(t *testing.T) {
	t.Parallel()
	rootDesc := testRootDescriptor(t)

	preserve := dynamicpb.NewMessage(rootDesc)
	preserveMap := preserve.Mutable(fieldByName(t, preserve, "str_map")).Map()
	preserveMap.Set(protoreflect.ValueOfString("\uFFFD").MapKey(), protoreflect.ValueOfString("pre-existing-valid"))
	preserveMap.Set(protoreflect.ValueOfString("\xff").MapKey(), protoreflect.ValueOfString("dirty"))

	cleanPreserve := grpcutf8.SanitizeClone(preserve).(*dynamicpb.Message)
	cleanPreserveMap := cleanPreserve.Get(fieldByName(t, cleanPreserve, "str_map")).Map()
	require.True(t, cleanPreserveMap.Has(protoreflect.ValueOfString("\uFFFD").MapKey()))
	assert.Equal(t, "pre-existing-valid", cleanPreserveMap.Get(protoreflect.ValueOfString("\uFFFD").MapKey()).String())
	assert.Equal(t, 1, cleanPreserveMap.Len(), "dirty key must not overwrite the pre-existing valid key")

	for i := 0; i < 20; i++ {
		msg := dynamicpb.NewMessage(rootDesc)
		mp := msg.Mutable(fieldByName(t, msg, "str_map")).Map()
		mp.Set(protoreflect.ValueOfString("\xff").MapKey(), protoreflect.ValueOfString("from-ff"))
		mp.Set(protoreflect.ValueOfString("\xfe").MapKey(), protoreflect.ValueOfString("from-fe"))

		clean := grpcutf8.SanitizeClone(msg).(*dynamicpb.Message)
		cleanMap := clean.Get(fieldByName(t, clean, "str_map")).Map()
		require.Equal(t, 1, cleanMap.Len())
		got := cleanMap.Get(protoreflect.ValueOfString("\uFFFD").MapKey()).String()
		assert.Equal(t, "from-fe", got, "raw keys must be sorted before reinsertion")
	}
}

func TestSanitizeCloneConcurrentSharedDirtyMessageIsImmutable(t *testing.T) {
	t.Parallel()
	shared := dirtyRootMessage(t)
	snapshot := proto.Clone(shared)
	require.False(t, grpcutf8.ValidUTF8(shared))

	var wg sync.WaitGroup
	results := make(chan proto.Message, 32*10)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				results <- grpcutf8.SanitizeClone(shared)
			}
		}()
	}
	wg.Wait()
	close(results)

	for result := range results {
		require.NotSame(t, shared, result)
		assert.True(t, grpcutf8.ValidUTF8(result))
	}
	assert.True(t, proto.Equal(shared, snapshot), "concurrent sanitization must never mutate the shared request")
}

func TestSanitizeCloneKeepsReplacementRunesValid(t *testing.T) {
	t.Parallel()
	rootDesc := testRootDescriptor(t)
	msg := dynamicpb.NewMessage(rootDesc)
	msg.Set(fieldByName(t, msg, "scalar"), protoreflect.ValueOfString(strings.Repeat("\xff", 8)))

	clean := grpcutf8.SanitizeClone(msg).(*dynamicpb.Message)
	got := clean.Get(fieldByName(t, clean, "scalar")).String()
	assert.True(t, utf8.ValidString(got))
	assert.Equal(t, strings.ToValidUTF8(strings.Repeat("\xff", 8), "\uFFFD"), got)
}

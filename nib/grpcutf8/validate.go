// Package grpcutf8 provides protobuf UTF-8 validation and outbound gRPC sanitization that is safe
// to share across sofa and external Go plugins.
package grpcutf8

import (
	"reflect"
	"sync"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const replacement = "\uFFFD"

type stringScratch struct {
	key   string
	value string
}

type mapCheckFrame struct {
	keyFD protoreflect.FieldDescriptor
	valFD protoreflect.FieldDescriptor
}

type utf8Checker struct {
	valid      bool
	frames     []mapCheckFrame
	onField    func(protoreflect.FieldDescriptor, protoreflect.Value) bool
	onMapEntry func(protoreflect.MapKey, protoreflect.Value) bool
}

var stringScratchCache = struct {
	mu   sync.Mutex
	free []*stringScratch
}{}

func acquireStringScratch() *stringScratch {
	cache := &stringScratchCache
	cache.mu.Lock()
	if n := len(cache.free); n > 0 {
		scratch := cache.free[n-1]
		cache.free = cache.free[:n-1]
		cache.mu.Unlock()
		return scratch
	}
	cache.mu.Unlock()
	return new(stringScratch)
}

func releaseStringScratch(scratch *stringScratch) {
	scratch.key, scratch.value = "", ""
	cache := &stringScratchCache
	cache.mu.Lock()
	cache.free = append(cache.free, scratch)
	cache.mu.Unlock()
}

var utf8CheckerCache = struct {
	mu   sync.Mutex
	free []*utf8Checker
}{}

func acquireUTF8Checker() *utf8Checker {
	cache := &utf8CheckerCache
	cache.mu.Lock()
	if n := len(cache.free); n > 0 {
		checker := cache.free[n-1]
		cache.free = cache.free[:n-1]
		cache.mu.Unlock()
		return checker
	}
	cache.mu.Unlock()
	checker := &utf8Checker{}
	checker.onField = checker.checkField
	checker.onMapEntry = checker.checkMapEntry
	return checker
}

func releaseUTF8Checker(checker *utf8Checker) {
	checker.frames = checker.frames[:0]
	cache := &utf8CheckerCache
	cache.mu.Lock()
	cache.free = append(cache.free, checker)
	cache.mu.Unlock()
}

var (
	builtinStringType = reflect.TypeOf("")
	protoMessageType  = reflect.TypeOf((*proto.Message)(nil)).Elem()
)

type structShape uint8

const (
	structNotMessage structShape = iota
	structOpenMessage
	structUnsupportedMessage
)

// ValidUTF8 reports whether every string field reachable from msg is valid UTF-8. It is
// read-only and skips bytes fields. Nil messages, typed-nil pointers, and invalid read-only
// protoreflect messages return true.
func ValidUTF8(msg proto.Message) bool {
	if msg == nil {
		return true
	}
	m := msg.ProtoReflect()
	if m == nil || !m.IsValid() {
		return true
	}
	rv := reflect.ValueOf(msg)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return true
	}
	desc := m.Descriptor()
	if desc != nil && desc.ExtensionRanges().Len() == 0 {
		if root, ok := openMessageValue(rv, desc.Fields().Len()); ok {
			return validReflectValue(root)
		}
	}
	return validMessage(m)
}

func validMessage(m protoreflect.Message) bool {
	checker := acquireUTF8Checker()
	checker.valid = true
	checker.frames = checker.frames[:0]
	checker.checkMessage(m)
	valid := checker.valid
	releaseUTF8Checker(checker)
	return valid
}

func (c *utf8Checker) checkMessage(m protoreflect.Message) {
	m.Range(c.onField)
}

func (c *utf8Checker) checkField(fd protoreflect.FieldDescriptor, value protoreflect.Value) bool {
	if c.checkFieldValue(fd, value) {
		return true
	}
	c.valid = false
	return false
}

func (c *utf8Checker) checkFieldValue(fd protoreflect.FieldDescriptor, value protoreflect.Value) bool {
	switch {
	case fd.IsMap():
		return c.checkMap(value.Map(), fd)
	case fd.IsList():
		return c.checkList(value.List(), fd)
	default:
		return c.checkValue(value, fd)
	}
}

func (c *utf8Checker) checkMap(mp protoreflect.Map, fd protoreflect.FieldDescriptor) bool {
	c.frames = append(c.frames, mapCheckFrame{keyFD: fd.MapKey(), valFD: fd.MapValue()})
	mp.Range(c.onMapEntry)
	c.frames = c.frames[:len(c.frames)-1]
	return c.valid
}

func (c *utf8Checker) checkMapEntry(key protoreflect.MapKey, value protoreflect.Value) bool {
	frame := c.frames[len(c.frames)-1]
	if frame.keyFD.Kind() == protoreflect.StringKind && !utf8.ValidString(key.String()) {
		c.valid = false
		return false
	}
	if !c.checkValue(value, frame.valFD) {
		c.valid = false
		return false
	}
	return true
}

func (c *utf8Checker) checkList(list protoreflect.List, fd protoreflect.FieldDescriptor) bool {
	for i := 0; i < list.Len(); i++ {
		if !c.checkValue(list.Get(i), fd) {
			return false
		}
	}
	return true
}

func (c *utf8Checker) checkValue(value protoreflect.Value, fd protoreflect.FieldDescriptor) bool {
	switch fd.Kind() {
	case protoreflect.StringKind:
		return utf8.ValidString(value.String())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if !value.IsValid() {
			return true
		}
		sub := value.Message()
		if !sub.IsValid() {
			return true
		}
		c.checkMessage(sub)
		return c.valid
	default:
		return true
	}
}

func openMessageValue(v reflect.Value, declaredFields int) (reflect.Value, bool) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return reflect.Value{}, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	switch classifyStruct(v.Type()) {
	case structOpenMessage:
		return v, true
	case structNotMessage:
		if declaredFields == 0 {
			return v, true
		}
	}
	return reflect.Value{}, false
}

func classifyStruct(t reflect.Type) structShape {
	hasProtoField := false
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if sf.Tag.Get("protobuf") == "" && sf.Tag.Get("protobuf_oneof") == "" {
			continue
		}
		hasProtoField = true
		if sf.PkgPath != "" {
			return structUnsupportedMessage
		}
	}
	if hasProtoField {
		return structOpenMessage
	}
	return structNotMessage
}

func validReflectValue(v reflect.Value) bool {
	if !v.IsValid() {
		return true
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice:
		if v.IsNil() {
			return true
		}
	}
	switch v.Kind() {
	case reflect.Pointer:
		elem := v.Elem()
		if elem.Kind() != reflect.Struct {
			return validReflectValue(elem)
		}
		switch classifyStruct(elem.Type()) {
		case structOpenMessage:
			return validReflectStruct(elem)
		case structUnsupportedMessage:
			return validProtoReflectValue(v)
		default:
			if v.Type().Implements(protoMessageType) {
				return validProtoReflectValue(v)
			}
			return validReflectStruct(elem)
		}
	case reflect.Interface:
		return validReflectValue(v.Elem())
	case reflect.String:
		return utf8.ValidString(v.String())
	case reflect.Struct:
		if classifyStruct(v.Type()) == structOpenMessage {
			return validReflectStruct(v)
		}
		return true
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return true
		}
		for i := 0; i < v.Len(); i++ {
			if !validReflectValue(v.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Map:
		return validReflectMap(v)
	default:
		return true
	}
}

func validReflectStruct(v reflect.Value) bool {
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if sf.Tag.Get("protobuf") == "" && sf.Tag.Get("protobuf_oneof") == "" {
			continue
		}
		if !validReflectValue(v.Field(i)) {
			return false
		}
	}
	return true
}

func validReflectMap(v reflect.Value) bool {
	keyType := v.Type().Key()
	elemType := v.Type().Elem()
	keyIsString := keyType.Kind() == reflect.String
	elemIsString := elemType.Kind() == reflect.String
	iter := v.MapRange()
	if !keyIsString && !elemIsString {
		for iter.Next() {
			if !validReflectValue(iter.Value()) {
				return false
			}
		}
		return true
	}

	scratch := acquireStringScratch()
	keyValue := reflect.ValueOf(&scratch.key).Elem()
	strValue := reflect.ValueOf(&scratch.value).Elem()
	valid := true
	for iter.Next() {
		if keyIsString {
			if keyType == builtinStringType {
				keyValue.SetIterKey(iter)
			} else {
				scratch.key = iter.Key().String()
			}
			if !utf8.ValidString(scratch.key) {
				valid = false
				break
			}
		}
		if elemIsString {
			if elemType == builtinStringType {
				strValue.SetIterValue(iter)
			} else {
				scratch.value = iter.Value().String()
			}
			if !utf8.ValidString(scratch.value) {
				valid = false
				break
			}
		} else if !validReflectValue(iter.Value()) {
			valid = false
			break
		}
	}
	releaseStringScratch(scratch)
	return valid
}

func validProtoReflectValue(v reflect.Value) bool {
	if !v.CanInterface() {
		return true
	}
	msg, ok := v.Interface().(proto.Message)
	if !ok {
		return true
	}
	m := msg.ProtoReflect()
	if m == nil || !m.IsValid() {
		return true
	}
	return validMessage(m)
}

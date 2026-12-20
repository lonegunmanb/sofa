package grpcutf8

import (
	"sort"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type mapEntry struct {
	key      protoreflect.MapKey
	rawKey   string
	keyDirty bool
	value    protoreflect.Value
	valDirty bool
}

// SanitizeClone returns msg unchanged when it is already valid UTF-8. Otherwise it sanitizes a
// proto.Clone so the caller's message is never mutated.
func SanitizeClone(msg proto.Message) proto.Message {
	if ValidUTF8(msg) {
		return msg
	}
	cloned := proto.Clone(msg)
	if cloned == nil {
		return cloned
	}
	m := cloned.ProtoReflect()
	if m == nil || !m.IsValid() {
		return cloned
	}
	sanitizeMessage(m)
	return cloned
}

func sanitizeMessage(m protoreflect.Message) {
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if !m.Has(fd) {
			continue
		}
		sanitizeField(m, fd)
	}
}

func sanitizeField(m protoreflect.Message, fd protoreflect.FieldDescriptor) {
	switch {
	case fd.IsMap():
		sanitizeMapField(m.Mutable(fd).Map(), fd)
	case fd.IsList():
		sanitizeListField(m.Mutable(fd).List(), fd)
	default:
		sanitizeSingleField(m, fd)
	}
}

func sanitizeSingleField(m protoreflect.Message, fd protoreflect.FieldDescriptor) {
	switch fd.Kind() {
	case protoreflect.StringKind:
		value := m.Get(fd).String()
		if clean := strings.ToValidUTF8(value, replacement); clean != value {
			m.Set(fd, protoreflect.ValueOfString(clean))
		}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		sub := m.Mutable(fd).Message()
		if sub.IsValid() {
			sanitizeMessage(sub)
		}
	}
}

func sanitizeListField(list protoreflect.List, fd protoreflect.FieldDescriptor) {
	switch fd.Kind() {
	case protoreflect.StringKind:
		sanitizeStringList(list)
	case protoreflect.MessageKind, protoreflect.GroupKind:
		sanitizeMessageList(list)
	}
}

func sanitizeStringList(list protoreflect.List) {
	for i := 0; i < list.Len(); i++ {
		value := list.Get(i).String()
		if clean := strings.ToValidUTF8(value, replacement); clean != value {
			list.Set(i, protoreflect.ValueOfString(clean))
		}
	}
}

func sanitizeMessageList(list protoreflect.List) {
	for i := 0; i < list.Len(); i++ {
		sub := list.Get(i).Message()
		if !sub.IsValid() || validMessage(sub) {
			continue
		}
		cloned := proto.Clone(sub.Interface()).ProtoReflect()
		sanitizeMessage(cloned)
		list.Set(i, protoreflect.ValueOfMessage(cloned))
	}
}

func sanitizeMapField(mp protoreflect.Map, fd protoreflect.FieldDescriptor) {
	keyFD := fd.MapKey()
	valFD := fd.MapValue()
	entries := collectDirtyMapEntries(mp, keyFD, valFD)
	if len(entries) == 0 {
		return
	}
	applyMapSanitization(mp, entries, keyFD, valFD)
}

func collectDirtyMapEntries(mp protoreflect.Map, keyFD, valFD protoreflect.FieldDescriptor) []mapEntry {
	var entries []mapEntry
	mp.Range(func(key protoreflect.MapKey, value protoreflect.Value) bool {
		rawKey := ""
		keyDirty := false
		if keyFD.Kind() == protoreflect.StringKind {
			rawKey = key.String()
			keyDirty = !utf8.ValidString(rawKey)
		}
		valDirty := mapValueDirty(value, valFD)
		if keyDirty || valDirty {
			entries = append(entries, mapEntry{
				key:      key,
				rawKey:   rawKey,
				keyDirty: keyDirty,
				value:    value,
				valDirty: valDirty,
			})
		}
		return true
	})
	return entries
}

func mapValueDirty(value protoreflect.Value, valFD protoreflect.FieldDescriptor) bool {
	switch valFD.Kind() {
	case protoreflect.StringKind:
		return !utf8.ValidString(value.String())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if !value.IsValid() {
			return false
		}
		sub := value.Message()
		return sub.IsValid() && !validMessage(sub)
	default:
		return false
	}
}

func applyMapSanitization(mp protoreflect.Map, entries []mapEntry, _, valFD protoreflect.FieldDescriptor) {
	keyChanges := make([]mapEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.keyDirty {
			keyChanges = append(keyChanges, entry)
			continue
		}
		mp.Set(entry.key, sanitizedMapValue(entry.value, valFD, entry.valDirty))
	}
	sort.Slice(keyChanges, func(i, j int) bool {
		return keyChanges[i].rawKey < keyChanges[j].rawKey
	})
	for _, entry := range keyChanges {
		mp.Clear(entry.key)
	}
	for _, entry := range keyChanges {
		newKey := protoreflect.ValueOfString(strings.ToValidUTF8(entry.rawKey, replacement)).MapKey()
		if mp.Has(newKey) {
			continue
		}
		mp.Set(newKey, sanitizedMapValue(entry.value, valFD, entry.valDirty))
	}
}

func sanitizedMapValue(value protoreflect.Value, valFD protoreflect.FieldDescriptor, dirty bool) protoreflect.Value {
	switch valFD.Kind() {
	case protoreflect.StringKind:
		if !dirty {
			return value
		}
		return protoreflect.ValueOfString(strings.ToValidUTF8(value.String(), replacement))
	case protoreflect.MessageKind, protoreflect.GroupKind:
		if !value.IsValid() {
			return value
		}
		sub := value.Message()
		if !sub.IsValid() {
			return value
		}
		if !dirty {
			cloned := proto.Clone(sub.Interface()).ProtoReflect()
			return protoreflect.ValueOfMessage(cloned)
		}
		cloned := proto.Clone(sub.Interface()).ProtoReflect()
		sanitizeMessage(cloned)
		return protoreflect.ValueOfMessage(cloned)
	default:
		return value
	}
}

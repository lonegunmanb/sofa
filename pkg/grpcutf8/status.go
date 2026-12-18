package grpcutf8

import (
	"bytes"
	"sort"
	"strings"
	"unicode/utf8"

	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/known/anypb"
)

func sanitizeStatusError(err error) error {
	if err == nil {
		return nil
	}
	st, ok := status.FromError(err)
	if !ok {
		return err
	}
	sp := st.Proto()
	if sp == nil {
		return err
	}
	changed := false
	if message := sp.GetMessage(); !utf8.ValidString(message) {
		sp.Message = strings.ToValidUTF8(message, replacement)
		changed = true
	}
	for _, detail := range sp.GetDetails() {
		if detail == nil {
			continue
		}
		if sanitizeAnyDetail(detail) {
			changed = true
		}
		if typeURL := detail.GetTypeUrl(); !utf8.ValidString(typeURL) {
			detail.TypeUrl = strings.ToValidUTF8(typeURL, replacement)
			changed = true
		}
	}
	if !changed {
		return err
	}
	return status.ErrorProto(sp)
}

func sanitizeAnyDetail(detail *anypb.Any) bool {
	if detail == nil || len(detail.GetValue()) == 0 {
		return false
	}
	if message, err := detail.UnmarshalNew(); err == nil {
		clean := SanitizeClone(message)
		if clean == nil || proto.Equal(message, clean) {
			return false
		}
		return detail.MarshalFrom(clean) == nil
	}
	clean := sanitizeWireAny(detail.GetValue(), detail.GetTypeUrl())
	if bytes.Equal(clean, detail.GetValue()) {
		return false
	}
	detail.Value = clean
	return true
}

func sanitizeWireAny(raw []byte, typeURL string) []byte {
	if !utf8.ValidString(typeURL) {
		return raw
	}
	messageType, err := protoregistry.GlobalTypes.FindMessageByURL(typeURL)
	if err != nil {
		return raw
	}
	return sanitizeWireMessage(raw, messageType.Descriptor())
}

func sanitizeWireMessage(raw []byte, desc protoreflect.MessageDescriptor) []byte {
	if desc == nil || len(raw) == 0 {
		return raw
	}
	segments := make([]wireSegment, 0, 8)
	mapGroups := make(map[protowire.Number]*wireMapGroup)
	rest := raw
	for len(rest) > 0 {
		num, typ, tagLen := protowire.ConsumeTag(rest)
		if tagLen < 0 {
			return raw
		}
		fd := desc.Fields().ByNumber(num)
		if typ == protowire.BytesType && fd != nil {
			fieldValue, valueLen := protowire.ConsumeBytes(rest[tagLen:])
			if valueLen < 0 {
				return raw
			}
			if fd.IsMap() {
				if mapGroups[num] == nil {
					mapGroups[num] = &wireMapGroup{fd: fd}
					segments = append(segments, wireSegment{mapNum: num, isMap: true})
				}
				mapGroups[num].entries = append(mapGroups[num].entries, fieldValue)
				rest = rest[tagLen+valueLen:]
				continue
			}
			segments = append(segments, wireSegment{raw: sanitizeWireBytesField(rest[:tagLen], fieldValue, fd)})
			rest = rest[tagLen+valueLen:]
			continue
		}
		valueLen := protowire.ConsumeFieldValue(num, typ, rest[tagLen:])
		if valueLen < 0 {
			return raw
		}
		segments = append(segments, wireSegment{raw: rest[:tagLen+valueLen]})
		rest = rest[tagLen+valueLen:]
	}
	out := make([]byte, 0, len(raw))
	for _, segment := range segments {
		if !segment.isMap {
			out = append(out, segment.raw...)
			continue
		}
		group := mapGroups[segment.mapNum]
		entries, ok := sanitizeWireMapEntries(group.entries, group.fd)
		if !ok {
			return raw
		}
		for _, entry := range entries {
			out = protowire.AppendTag(out, segment.mapNum, protowire.BytesType)
			out = protowire.AppendBytes(out, entry)
		}
	}
	if bytes.Equal(out, raw) {
		return raw
	}
	return out
}

type wireSegment struct {
	raw    []byte
	mapNum protowire.Number
	isMap  bool
}

type wireMapGroup struct {
	fd      protoreflect.FieldDescriptor
	entries [][]byte
}

type wireDirtyMapEntry struct {
	rawKey    string
	sanitized []byte
}

func sanitizeWireMapEntries(entries [][]byte, fd protoreflect.FieldDescriptor) ([][]byte, bool) {
	entryDesc := fd.Message()
	keyFD := fd.MapKey()
	if keyFD.Kind() != protoreflect.StringKind {
		out := make([][]byte, 0, len(entries))
		for _, entry := range entries {
			out = append(out, sanitizeWireMessage(entry, entryDesc))
		}
		return out, true
	}
	validEntries := make([][]byte, 0, len(entries))
	validKeys := make(map[string]struct{}, len(entries))
	dirtyEntries := make([]wireDirtyMapEntry, 0)
	for _, entry := range entries {
		rawKey, validKey, ok := wireStringMapKey(entry)
		if !ok {
			return nil, false
		}
		sanitized := sanitizeWireMessage(entry, entryDesc)
		if validKey {
			validKeys[rawKey] = struct{}{}
			validEntries = append(validEntries, sanitized)
			continue
		}
		dirtyEntries = append(dirtyEntries, wireDirtyMapEntry{rawKey: rawKey, sanitized: sanitized})
	}
	if len(dirtyEntries) == 0 {
		return validEntries, true
	}
	sort.SliceStable(dirtyEntries, func(i, j int) bool {
		return dirtyEntries[i].rawKey < dirtyEntries[j].rawKey
	})
	for _, entry := range dirtyEntries {
		key := strings.ToValidUTF8(entry.rawKey, replacement)
		if _, collides := validKeys[key]; collides {
			continue
		}
		validKeys[key] = struct{}{}
		validEntries = append(validEntries, entry.sanitized)
	}
	return validEntries, true
}

func wireStringMapKey(entry []byte) (string, bool, bool) {
	var rawKey []byte
	rest := entry
	for len(rest) > 0 {
		num, typ, tagLen := protowire.ConsumeTag(rest)
		if tagLen < 0 {
			return "", false, false
		}
		if num == 1 && typ == protowire.BytesType {
			value, valueLen := protowire.ConsumeBytes(rest[tagLen:])
			if valueLen < 0 {
				return "", false, false
			}
			rawKey = value
			rest = rest[tagLen+valueLen:]
			continue
		}
		valueLen := protowire.ConsumeFieldValue(num, typ, rest[tagLen:])
		if valueLen < 0 {
			return "", false, false
		}
		rest = rest[tagLen+valueLen:]
	}
	return string(rawKey), utf8.Valid(rawKey), true
}

func sanitizeWireBytesField(tag, value []byte, fd protoreflect.FieldDescriptor) []byte {
	out := append([]byte(nil), tag...)
	switch fd.Kind() {
	case protoreflect.StringKind:
		clean := strings.ToValidUTF8(string(value), replacement)
		if clean == string(value) {
			return protowire.AppendBytes(out, value)
		}
		return protowire.AppendString(out, clean)
	case protoreflect.MessageKind:
		return protowire.AppendBytes(out, sanitizeWireMessage(value, fd.Message()))
	default:
		return protowire.AppendBytes(out, value)
	}
}

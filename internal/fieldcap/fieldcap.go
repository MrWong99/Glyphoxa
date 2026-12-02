// Package fieldcap enforces the Field Caps (ADR-0069) declared on request
// fields in the management proto with the (glyphoxa.management.v1.limit)
// option: string max_len counts runes, bytes max_len counts bytes, repeated and
// map max_items counts entries with max_len applying to each string element,
// and message-typed fields are walked recursively.
//
// One reflection walk serves every service (Validate, NewInterceptor), and the
// same declared numbers are readable from Go (MustCap) so the Campaign Bundle
// and Foundry imports cap their text with the RPC's numbers rather than a
// second table.
package fieldcap

import (
	"fmt"
	"sync"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
)

// Error kinds, also the suffix of the Glyphoxa-Error-Reason the interceptor
// answers with.
const (
	// KindTooLong: a string or bytes value is above its max_len.
	KindTooLong = "too_long"
	// KindTooMany: a repeated or map field has more than max_items entries.
	KindTooMany = "too_many"
)

// Runtime defaults for a request field that carries no (limit) option. They
// fail closed: the annotation test keeps every field annotated, so these only
// bind a field a change forgot, and tightly.
const (
	DefaultMaxStringRunes = 256
	DefaultMaxBytes       = 0
	DefaultMaxItems       = 64
)

// Error reports the first field of a message that breaks its Field Cap.
type Error struct {
	// Field is the dotted path from the request message, e.g.
	// "aspects[3].value".
	Field string
	// Kind is KindTooLong or KindTooMany.
	Kind string
	// Max is the cap the value broke.
	Max uint32
	// Bytes is set when Max counts bytes (a bytes field) rather than runes.
	Bytes bool
}

func (e *Error) Error() string {
	if e.Kind == KindTooMany {
		return fmt.Sprintf("%s has too many entries (max %d)", e.Field, e.Max)
	}
	unit := "characters"
	if e.Bytes {
		unit = "bytes"
	}
	return fmt.Sprintf("%s is too long (max %d %s)", e.Field, e.Max, unit)
}

// Validate checks every populated field of m (recursively) against its Field
// Cap and returns the first violation as an *Error, or nil.
func Validate(m proto.Message) error {
	if m == nil {
		return nil
	}
	return validateMessage(m.ProtoReflect(), "")
}

// fieldCap is one field's effective cap: declared, or the runtime default.
type fieldCap struct {
	maxLen   uint32
	maxItems uint32
}

// plans caches each message's per-field caps by message full name.
var plans sync.Map // protoreflect.FullName -> map[protoreflect.FieldNumber]fieldCap

func planFor(md protoreflect.MessageDescriptor) map[protoreflect.FieldNumber]fieldCap {
	if p, ok := plans.Load(md.FullName()); ok {
		return p.(map[protoreflect.FieldNumber]fieldCap)
	}
	fields := md.Fields()
	p := make(map[protoreflect.FieldNumber]fieldCap, fields.Len())
	for i := range fields.Len() {
		fd := fields.Get(i)
		p[fd.Number()] = effectiveCap(fd)
	}
	plans.Store(md.FullName(), p)
	return p
}

// declared returns fd's (limit) option, if it carries one.
func declared(fd protoreflect.FieldDescriptor) (*managementv1.FieldLimit, bool) {
	opts := fd.Options()
	if opts == nil || !proto.HasExtension(opts, managementv1.E_Limit) {
		return nil, false
	}
	l, _ := proto.GetExtension(opts, managementv1.E_Limit).(*managementv1.FieldLimit)
	return l, l != nil
}

func effectiveCap(fd protoreflect.FieldDescriptor) fieldCap {
	if l, ok := declared(fd); ok {
		return fieldCap{maxLen: l.GetMaxLen(), maxItems: l.GetMaxItems()}
	}
	c := fieldCap{maxLen: DefaultMaxStringRunes, maxItems: DefaultMaxItems}
	if fd.Kind() == protoreflect.BytesKind {
		c.maxLen = DefaultMaxBytes
	}
	return c
}

func join(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

func validateMessage(m protoreflect.Message, prefix string) error {
	plan := planFor(m.Descriptor())
	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		err = validateField(fd, v, plan[fd.Number()], join(prefix, string(fd.Name())))
		return err == nil
	})
	return err
}

func validateField(fd protoreflect.FieldDescriptor, v protoreflect.Value, c fieldCap, path string) error {
	switch {
	case fd.IsList():
		list := v.List()
		if uint32(list.Len()) > c.maxItems {
			return &Error{Field: path, Kind: KindTooMany, Max: c.maxItems}
		}
		for i := range list.Len() {
			if err := validateScalar(fd, list.Get(i), c, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case fd.IsMap():
		mp := v.Map()
		if uint32(mp.Len()) > c.maxItems {
			return &Error{Field: path, Kind: KindTooMany, Max: c.maxItems}
		}
		var err error
		mp.Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
			elem := fmt.Sprintf("%s[%v]", path, k.Interface())
			if err = validateScalar(fd.MapKey(), k.Value(), c, elem); err != nil {
				return false
			}
			err = validateScalar(fd.MapValue(), mv, c, elem)
			return err == nil
		})
		return err
	default:
		return validateScalar(fd, v, c, path)
	}
	return nil
}

// validateScalar checks one value of fd's element kind: a string, bytes or a
// nested message. Other kinds carry no cap.
func validateScalar(fd protoreflect.FieldDescriptor, v protoreflect.Value, c fieldCap, path string) error {
	switch fd.Kind() {
	case protoreflect.StringKind:
		s := v.String()
		// Fast path: a string no longer in bytes than the cap cannot be longer
		// in runes.
		if uint32(len(s)) > c.maxLen && uint32(utf8.RuneCountInString(s)) > c.maxLen {
			return &Error{Field: path, Kind: KindTooLong, Max: c.maxLen}
		}
	case protoreflect.BytesKind:
		if uint32(len(v.Bytes())) > c.maxLen {
			return &Error{Field: path, Kind: KindTooLong, Max: c.maxLen, Bytes: true}
		}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return validateMessage(v.Message(), path)
	}
	return nil
}

// MustCap returns the declared Field Cap of the named request field (e.g.
// "glyphoxa.management.v1.UpdateNodeRequest.body"): max_len and max_items as
// declared, 0 where the option leaves one unset. It panics when the name is
// not a field or the field declares no cap, so a caller that reads a cap at
// init (the Campaign Bundle and Foundry imports, ADR-0069) fails at boot and
// in every test rather than running with a number nobody declared.
func MustCap(field protoreflect.FullName) (maxLen, maxItems int) {
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(field)
	if err != nil {
		panic(fmt.Sprintf("fieldcap: %s: %v", field, err))
	}
	fd, ok := d.(protoreflect.FieldDescriptor)
	if !ok {
		panic(fmt.Sprintf("fieldcap: %s is not a field", field))
	}
	l, ok := declared(fd)
	if !ok {
		panic(fmt.Sprintf("fieldcap: %s declares no (limit) option", field))
	}
	return int(l.GetMaxLen()), int(l.GetMaxItems())
}

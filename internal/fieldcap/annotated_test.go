package fieldcap_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
)

// Global bounds no Field Cap may exceed (ADR-0069): the longest text field is
// a Node body, the largest bytes field an image at the blob cap (ADR-0048).
const (
	maxAnyStringRunes = 100000
	maxAnyBytes       = 32 << 20
)

// requestMessages returns every message reachable from the input of a method
// of a service in the management proto, transitively through message fields.
func requestMessages(t *testing.T) []protoreflect.MessageDescriptor {
	t.Helper()
	services := managementv1.File_glyphoxa_management_v1_management_proto.Services()
	if services.Len() != 7 {
		t.Fatalf("services = %d, want 7: a new service must be walked too", services.Len())
	}
	seen := map[protoreflect.FullName]protoreflect.MessageDescriptor{}
	var walk func(md protoreflect.MessageDescriptor)
	walk = func(md protoreflect.MessageDescriptor) {
		if _, ok := seen[md.FullName()]; ok {
			return
		}
		seen[md.FullName()] = md
		fields := md.Fields()
		for i := range fields.Len() {
			fd := fields.Get(i)
			if fd.IsMap() {
				fd = fd.MapValue()
			}
			if fd.Message() != nil {
				walk(fd.Message())
			}
		}
	}
	for i := range services.Len() {
		methods := services.Get(i).Methods()
		for j := range methods.Len() {
			walk(methods.Get(j).Input())
		}
	}
	out := make([]protoreflect.MessageDescriptor, 0, len(seen))
	for _, md := range seen {
		out = append(out, md)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].FullName() < out[b].FullName() })
	return out
}

// capProblem reports why fd's Field Cap is missing or out of bounds, or "".
func capProblem(fd protoreflect.FieldDescriptor) string {
	elem := fd
	if fd.IsMap() {
		elem = fd.MapValue()
	}
	isList := fd.IsList() || fd.IsMap()
	kind := elem.Kind()
	text := kind == protoreflect.StringKind || kind == protoreflect.BytesKind ||
		(fd.IsMap() && fd.MapKey().Kind() == protoreflect.StringKind)
	if !isList && !text {
		return ""
	}
	opts := fd.Options()
	if opts == nil || !proto.HasExtension(opts, managementv1.E_Limit) {
		return "no (limit) option"
	}
	l, _ := proto.GetExtension(opts, managementv1.E_Limit).(*managementv1.FieldLimit)
	if isList && l.GetMaxItems() == 0 {
		return "max_items is 0"
	}
	if text && l.GetMaxLen() == 0 {
		return "max_len is 0"
	}
	if kind == protoreflect.BytesKind && l.GetMaxLen() > maxAnyBytes {
		return fmt.Sprintf("max_len %d above %d bytes", l.GetMaxLen(), maxAnyBytes)
	}
	if kind != protoreflect.BytesKind && l.GetMaxLen() > maxAnyStringRunes {
		return fmt.Sprintf("max_len %d above %d runes", l.GetMaxLen(), maxAnyStringRunes)
	}
	return ""
}

// TestEveryRequestFieldIsAnnotated is the arbiter of the Field Cap table
// (ADR-0069): every string, bytes, repeated and map field of every message a
// management procedure accepts must declare a non-zero cap within the global
// bounds. A new request field without one fails here, not in production.
func TestEveryRequestFieldIsAnnotated(t *testing.T) {
	var problems []string
	for _, md := range requestMessages(t) {
		fields := md.Fields()
		for i := range fields.Len() {
			fd := fields.Get(i)
			if p := capProblem(fd); p != "" {
				problems = append(problems, fmt.Sprintf("%s: %s", fd.FullName(), p))
			}
		}
	}
	if len(problems) > 0 {
		t.Fatalf("%d request fields without a valid Field Cap:\n%s", len(problems), strings.Join(problems, "\n"))
	}
}

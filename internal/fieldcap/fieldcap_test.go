package fieldcap_test

import (
	"errors"
	"strings"
	"testing"

	managementv1 "github.com/MrWong99/Glyphoxa/gen/glyphoxa/management/v1"
	"github.com/MrWong99/Glyphoxa/internal/fieldcap"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// asCapErr asserts err is a *fieldcap.Error and returns it.
func asCapErr(t *testing.T, err error) *fieldcap.Error {
	t.Helper()
	var ce *fieldcap.Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *fieldcap.Error", err)
	}
	return ce
}

func TestValidate_StringOverCap(t *testing.T) {
	ok := &managementv1.CreateAgentRequest{Name: "Flo", Persona: strings.Repeat("a", 8000)}
	if err := fieldcap.Validate(ok); err != nil {
		t.Fatalf("persona at cap: %v", err)
	}
	over := &managementv1.CreateAgentRequest{Name: "Flo", Persona: strings.Repeat("a", 8001)}
	ce := asCapErr(t, fieldcap.Validate(over))
	if ce.Field != "persona" || ce.Kind != fieldcap.KindTooLong || ce.Max != 8000 {
		t.Fatalf("err = %+v, want persona too_long 8000", ce)
	}
}

func TestValidate_MultibyteCountsRunes(t *testing.T) {
	// 8000 two-byte runes are 16000 bytes but within the 8000-rune cap.
	ok := &managementv1.CreateAgentRequest{Persona: strings.Repeat("ä", 8000)}
	if err := fieldcap.Validate(ok); err != nil {
		t.Fatalf("8000 multibyte runes: %v", err)
	}
	over := &managementv1.CreateAgentRequest{Persona: strings.Repeat("ä", 8001)}
	if ce := asCapErr(t, fieldcap.Validate(over)); ce.Field != "persona" {
		t.Fatalf("field = %q, want persona", ce.Field)
	}
}

func TestValidate_BytesOverCap(t *testing.T) {
	const capBytes = 32 << 20
	ok := &managementv1.CreateMapRequest{ImageBytes: make([]byte, capBytes)}
	if err := fieldcap.Validate(ok); err != nil {
		t.Fatalf("image at cap: %v", err)
	}
	over := &managementv1.CreateMapRequest{ImageBytes: make([]byte, capBytes+1)}
	ce := asCapErr(t, fieldcap.Validate(over))
	if ce.Field != "image_bytes" || ce.Kind != fieldcap.KindTooLong || ce.Max != capBytes || !ce.Bytes {
		t.Fatalf("err = %+v, want image_bytes too_long %d bytes", ce, capBytes)
	}
	if !strings.Contains(ce.Error(), "bytes") {
		t.Fatalf("message %q should count bytes", ce.Error())
	}
}

func TestValidate_RepeatedTooManyAndElementTooLong(t *testing.T) {
	aliases := make([]string, 16)
	for i := range aliases {
		aliases[i] = strings.Repeat("x", 64)
	}
	if err := fieldcap.Validate(&managementv1.CreateAgentRequest{Aliases: aliases}); err != nil {
		t.Fatalf("16 aliases of 64: %v", err)
	}
	tooMany := &managementv1.CreateAgentRequest{Aliases: append(aliases, "y")}
	ce := asCapErr(t, fieldcap.Validate(tooMany))
	if ce.Field != "aliases" || ce.Kind != fieldcap.KindTooMany || ce.Max != 16 {
		t.Fatalf("err = %+v, want aliases too_many 16", ce)
	}
	if ce.Error() != "aliases has too many entries (max 16)" {
		t.Fatalf("message = %q", ce.Error())
	}
	long := &managementv1.CreateAgentRequest{Aliases: []string{"ok", strings.Repeat("z", 65)}}
	ce = asCapErr(t, fieldcap.Validate(long))
	if ce.Field != "aliases[1]" || ce.Kind != fieldcap.KindTooLong || ce.Max != 64 {
		t.Fatalf("err = %+v, want aliases[1] too_long 64", ce)
	}
	if ce.Error() != "aliases[1] is too long (max 64 characters)" {
		t.Fatalf("message = %q", ce.Error())
	}
}

func TestValidate_NestedMessagePath(t *testing.T) {
	aspects := make([]*managementv1.NodeAspect, 4)
	for i := range aspects {
		aspects[i] = &managementv1.NodeAspect{Key: "Role", Value: "fine"}
	}
	aspects[3].Value = strings.Repeat("v", 2049)
	ce := asCapErr(t, fieldcap.Validate(&managementv1.UpdateNodeRequest{Aspects: aspects}))
	if ce.Field != "aspects[3].value" || ce.Max != 2048 {
		t.Fatalf("err = %+v, want aspects[3].value max 2048", ce)
	}
}

func TestValidate_UnannotatedFallsBackToDefault(t *testing.T) {
	// descriptorpb messages carry no (limit) option: the runtime defaults bind.
	ok := &descriptorpb.FieldDescriptorProto{Name: proto.String(strings.Repeat("n", fieldcap.DefaultMaxStringRunes))}
	if err := fieldcap.Validate(ok); err != nil {
		t.Fatalf("at default: %v", err)
	}
	over := &descriptorpb.FieldDescriptorProto{Name: proto.String(strings.Repeat("n", fieldcap.DefaultMaxStringRunes+1))}
	if ce := asCapErr(t, fieldcap.Validate(over)); ce.Field != "name" || ce.Max != fieldcap.DefaultMaxStringRunes {
		t.Fatalf("err = %+v, want name default cap", ce)
	}
	items := make([]string, fieldcap.DefaultMaxItems+1)
	if ce := asCapErr(t, fieldcap.Validate(&descriptorpb.FileDescriptorProto{Dependency: items})); ce.Kind != fieldcap.KindTooMany {
		t.Fatalf("err = %+v, want too_many", ce)
	}
	// bytes default to 0: any unannotated bytes value is refused.
	if err := fieldcap.Validate(&descriptorpb.UninterpretedOption{StringValue: []byte{1}}); err == nil {
		t.Fatal("unannotated bytes accepted")
	}
}

func TestMustCap_KnownAndPanicsOnUnknown(t *testing.T) {
	if l, items := fieldcap.MustCap("glyphoxa.management.v1.UpdateNodeRequest.body"); l != 100000 || items != 0 {
		t.Fatalf("body = (%d, %d), want (100000, 0)", l, items)
	}
	if l, items := fieldcap.MustCap("glyphoxa.management.v1.CreateAgentRequest.aliases"); l != 64 || items != 16 {
		t.Fatalf("aliases = (%d, %d), want (64, 16)", l, items)
	}
	for _, name := range []string{
		"glyphoxa.management.v1.UpdateNodeRequest.nope",       // no such field
		"glyphoxa.management.v1.UpdateNodeRequest",            // a message, not a field
		"glyphoxa.management.v1.UpdateNodeRequest.gm_private", // a field without a cap
		"google.protobuf.FieldDescriptorProto.name",           // unannotated
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("MustCap(%q) did not panic", name)
				}
			}()
			fieldcap.MustCap(protoreflect.FullName(name))
		}()
	}
}

// The largest non-upload CampaignService request at its Field Caps must fit
// the 2 MiB read limit ADR-0069 gives that service's ordinary procedures:
// UpdateNode with a full body and a full set of full aspects, every rune
// four bytes wide.
func TestWorstCaseUpdateNodeFitsTwoMiB(t *testing.T) {
	wide := func(field string) string {
		n, _ := fieldcap.MustCap(protoreflect.FullName("glyphoxa.management.v1." + field))
		return strings.Repeat("😀", n)
	}
	_, nAspects := fieldcap.MustCap("glyphoxa.management.v1.UpdateNodeRequest.aspects")
	_, nKnown := fieldcap.MustCap("glyphoxa.management.v1.UpdateNodeRequest.known_aspect_ids")
	req := &managementv1.UpdateNodeRequest{Id: wide("UpdateNodeRequest.id"), Name: wide("UpdateNodeRequest.name"), Body: wide("UpdateNodeRequest.body")}
	for range nAspects {
		req.Aspects = append(req.Aspects, &managementv1.NodeAspect{Id: wide("NodeAspect.id"), Key: wide("NodeAspect.key"), Value: wide("NodeAspect.value")})
	}
	for range nKnown {
		req.KnownAspectIds = append(req.KnownAspectIds, wide("UpdateNodeRequest.known_aspect_ids"))
	}
	if err := fieldcap.Validate(req); err != nil {
		t.Fatalf("worst case is not within the caps: %v", err)
	}
	if size := proto.Size(req); size > 2<<20 {
		t.Fatalf("worst-case UpdateNodeRequest = %d bytes, above 2 MiB", size)
	}
}

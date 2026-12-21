package theme

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	svgNamespace   = "http://www.w3.org/2000/svg"
	xlinkNamespace = "http://www.w3.org/1999/xlink"

	maxSVGDepth  = 64
	maxSVGTokens = 50000
)

// forbiddenSVGElements are XML local element names rejected anywhere inside an
// SVG wallpaper regardless of namespace or case (ADR-0076 §3).
var forbiddenSVGElements = map[string]bool{
	"script":        true,
	"foreignobject": true,
	"iframe":        true,
	"object":        true,
	"embed":         true,
	"applet":        true,
	"frame":         true,
	"frameset":      true,
	"link":          true,
	"meta":          true,
	"base":          true,
	"form":          true,
	"input":         true,
	"button":        true,
	"textarea":      true,
	"select":        true,
	"audio":         true,
	"video":         true,
	"canvas":        true,
	"handler":       true,
	"listener":      true,
}

// hrefAttrNames are attributes that carry resource references and MUST only
// point to local #id document fragments.
var hrefAttrNames = map[string]bool{
	"href":       true,
	"src":        true,
	"action":     true,
	"formaction": true,
	"poster":     true,
	"data":       true,
}

// SanitizeSVG strictly validates an SVG wallpaper document per ADR-0076 §3:
//   - Non-empty, <= 512 KiB, valid UTF-8 with no NUL bytes.
//   - Well-formed strict XML with a single root <svg xmlns="http://www.w3.org/2000/svg">
//     carrying an explicit valid viewBox.
//   - Strictly rejects DTD internal subsets (<!DOCTYPE ... [), <!ENTITY>,
//     external DTDs, XML entities beyond the 5 XML predefined entities,
//     <?xml-stylesheet?> processing instructions, <script>, <foreignObject>,
//     <iframe>, <object>, <embed> (and other active/HTML elements), any on*
//     event attribute, javascript:/vbscript:/data: URIs, and any external
//     href/xlink:href or CSS url(...) reference (only local #id fragments are
//     permitted).
//
// It returns the validated SVG bytes unchanged on success, or a
// [*ValidationError] detailing the first violation.
func SanitizeSVG(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, invalidf("svg asset must not be empty")
	}
	if len(data) > MaxSVGBytes {
		return nil, invalidf("svg asset exceeds %d KiB limit", MaxSVGBytes>>10)
	}
	if !utf8.Valid(data) {
		return nil, invalidf("svg asset must be valid UTF-8")
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, invalidf("svg asset must not contain NUL bytes")
	}

	// Pre-scan raw text for DTD internal subsets or ENTITY declarations before
	// XML decoding so malformed/adversarial DTDs are rejected even if a parser
	// would skip them.
	if err := checkRawXMLProlog(data); err != nil {
		return nil, err
	}

	dec := xml.NewDecoder(bytes.NewReader(data))
	dec.Strict = true
	// Empty Entity map ensures encoding/xml rejects EVERY custom named entity
	// reference (&foo;) while still decoding the 5 XML predefined entities
	// (&lt;, &gt;, &amp;, &apos;, &quot;) and numeric character references.
	dec.Entity = map[string]string{}

	var (
		rootSeen   bool
		rootClosed bool
		depth      int
		tokens     int
		inStyle    int
		styleBuf   strings.Builder
	)

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, invalidf("svg is not valid XML: %v", err)
		}
		tokens++
		if tokens > maxSVGTokens {
			return nil, invalidf("svg exceeds maximum XML complexity")
		}

		switch t := tok.(type) {
		case xml.Directive:
			if err := validateXMLDirective(t); err != nil {
				return nil, err
			}

		case xml.ProcInst:
			target := strings.ToLower(strings.TrimSpace(t.Target))
			if target != "xml" {
				return nil, invalidf("svg processing instruction <?%s?> is not allowed", t.Target)
			}

		case xml.StartElement:
			if inStyle > 0 {
				return nil, invalidf("svg <style> element must not contain nested elements")
			}
			if rootClosed {
				return nil, invalidf("svg must contain exactly one root element")
			}
			depth++
			if depth > maxSVGDepth {
				return nil, invalidf("svg exceeds maximum nesting depth (%d)", maxSVGDepth)
			}
			local := strings.ToLower(t.Name.Local)
			if !rootSeen {
				if local != "svg" || t.Name.Space != svgNamespace {
					return nil, invalidf("svg root element must be <svg xmlns=%q>", svgNamespace)
				}
				if err := requireValidViewBox(t.Attr); err != nil {
					return nil, err
				}
				rootSeen = true
			} else if t.Name.Space != svgNamespace {
				return nil, invalidf("svg element <%s> uses forbidden foreign namespace %q", t.Name.Local, t.Name.Space)
			}
			if forbiddenSVGElements[local] {
				return nil, invalidf("svg element <%s> is forbidden", t.Name.Local)
			}
			if err := validateElementAttrs(local, t.Attr); err != nil {
				return nil, err
			}
			if local == "style" {
				inStyle++
				styleBuf.Reset()
			}

		case xml.EndElement:
			depth--
			local := strings.ToLower(t.Name.Local)
			if local == "style" && inStyle > 0 {
				if err := validateCSS(styleBuf.String(), "<style>"); err != nil {
					return nil, err
				}
				styleBuf.Reset()
				inStyle--
			}
			if depth == 0 && rootSeen {
				rootClosed = true
			}

		case xml.CharData:
			if inStyle > 0 {
				styleBuf.Write(t)
			} else if !rootSeen && len(bytes.TrimSpace(t)) > 0 {
				return nil, invalidf("svg contains unexpected text before root element")
			} else if rootClosed && len(bytes.TrimSpace(t)) > 0 {
				return nil, invalidf("svg contains unexpected trailing text after root element")
			}
		}
	}

	if !rootSeen || !rootClosed {
		return nil, invalidf("svg must contain a complete <svg> root element")
	}

	return data, nil
}

func checkRawXMLProlog(data []byte) error {
	upper := strings.ToUpper(string(data))
	if strings.Contains(upper, "<!ENTITY") {
		return invalidf("svg XML entities (<!ENTITY>) are forbidden")
	}
	if idx := strings.Index(upper, "<!DOCTYPE"); idx >= 0 {
		// Reject DTD internal subsets (<!DOCTYPE ... [) and any external DTD
		// (SYSTEM/PUBLIC) outright.
		rest := upper[idx:]
		end := strings.IndexByte(rest, '>')
		if end < 0 {
			return invalidf("svg contains malformed DOCTYPE directive")
		}
		doctype := rest[:end+1]
		if strings.Contains(doctype, "[") {
			return invalidf("svg DTD internal subsets (<!DOCTYPE ... [) are forbidden")
		}
		return invalidf("svg DOCTYPE declarations are forbidden")
	}
	return nil
}

func validateXMLDirective(d xml.Directive) error {
	upper := strings.ToUpper(strings.TrimSpace(string(d)))
	if strings.HasPrefix(upper, "ENTITY") || strings.Contains(upper, "<!ENTITY") {
		return invalidf("svg XML entities are forbidden")
	}
	if strings.HasPrefix(upper, "DOCTYPE") {
		if strings.Contains(upper, "[") {
			return invalidf("svg DTD internal subsets (<!DOCTYPE ... [) are forbidden")
		}
		return invalidf("svg DOCTYPE declarations are forbidden")
	}
	if strings.Contains(upper, "[") {
		return invalidf("svg XML directive is forbidden")
	}
	return nil
}

func requireValidViewBox(attrs []xml.Attr) error {
	for _, a := range attrs {
		if a.Name.Space == "" && a.Name.Local == "viewBox" {
			return validateViewBoxValue(a.Value)
		}
	}
	return invalidf("svg root element must include an explicit viewBox attribute")
}

var viewBoxSep = regexp.MustCompile(`[\s,]+`)

func validateViewBoxValue(v string) error {
	trimmed := strings.TrimSpace(v)
	if trimmed == "" {
		return invalidf("svg viewBox must not be empty")
	}
	parts := viewBoxSep.Split(trimmed, -1)
	if len(parts) != 4 {
		return invalidf("svg viewBox must contain 4 numbers (min-x min-y width height)")
	}
	var nums [4]float64
	for i, p := range parts {
		f, err := strconv.ParseFloat(p, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return invalidf("svg viewBox contains invalid number %q", p)
		}
		nums[i] = f
	}
	if nums[2] <= 0 || nums[3] <= 0 {
		return invalidf("svg viewBox width and height must be positive")
	}
	return nil
}

func validateElementAttrs(elemLocal string, attrs []xml.Attr) error {
	isAnim := elemLocal == "animate" || elemLocal == "animatetransform" || elemLocal == "animatemotion" || elemLocal == "set"

	for _, a := range attrs {
		local := strings.ToLower(a.Name.Local)
		val := a.Value

		// Reject any event handler attribute (onload, onclick, onbegin, ...).
		if strings.HasPrefix(local, "on") {
			return invalidf("svg event attribute %q is forbidden", a.Name.Local)
		}
		// Reject xml:base / base attributes (external URI base resolution).
		if local == "base" {
			return invalidf("svg attribute %q is forbidden", a.Name.Local)
		}

		// Reject dangerous URI schemes in ANY attribute value after stripping
		// whitespace and control chars (prevents "java\tscript:", "data:...", etc.).
		if err := checkForbiddenURIScheme(val, a.Name.Local); err != nil {
			return err
		}

		// Restrict href / xlink:href / src / action / etc. to local #id fragments only.
		if hrefAttrNames[local] || (a.Name.Space == xlinkNamespace && local == "href") {
			if err := validateLocalFragment(val, a.Name.Local); err != nil {
				return err
			}
		}

		// Inline style attribute: validate CSS thoroughly.
		if local == "style" {
			if err := validateCSS(val, "style attribute"); err != nil {
				return err
			}
		} else {
			// Any other attribute (fill, stroke, filter, clip-path, mask, ...)
			// may contain url(...) — enforce local #id fragments only.
			if err := validateCSSURLs(val, a.Name.Local); err != nil {
				return err
			}
		}

		// Prevent SMIL <set>/<animate> from mutating href, style, or event attributes.
		if isAnim && local == "attributename" {
			target := strings.ToLower(strings.TrimSpace(val))
			if strings.HasPrefix(target, "on") || target == "href" || strings.HasSuffix(target, ":href") || target == "src" || target == "style" {
				return invalidf("svg animation targeting %q is forbidden", val)
			}
		}
	}
	return nil
}

// validateLocalFragment ensures a reference attribute (href, xlink:href) is
// strictly a local document fragment (#id).
func validateLocalFragment(val, attr string) error {
	trimmed := strings.TrimSpace(val)
	if !strings.HasPrefix(trimmed, "#") || len(trimmed) < 2 {
		return invalidf("svg attribute %q must reference a local #id fragment (external references are forbidden)", attr)
	}
	frag := trimmed[1:]
	for _, r := range frag {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '#' {
			return invalidf("svg attribute %q contains invalid local fragment %q", attr, val)
		}
	}
	return nil
}

func checkForbiddenURIScheme(s, where string) error {
	unesc, err := decodeCSSForScan(s, where)
	if err != nil {
		return err
	}
	if hasForbiddenURISchemeDecoded(unesc) {
		return invalidf("svg %s contains a forbidden URI scheme", where)
	}
	return nil
}

func hasForbiddenURISchemeDecoded(unesc string) bool {
	var b strings.Builder
	b.Grow(len(unesc))
	for _, r := range unesc {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	collapsed := b.String()
	return strings.Contains(collapsed, "javascript:") ||
		strings.Contains(collapsed, "vbscript:") ||
		strings.Contains(collapsed, "data:")
}

// validateCSS checks <style> content and style="..." attributes for @import,
// @font-face, @namespace, external image functions (image-set, cross-fade),
// expression(), behavior, -moz-binding, forbidden URI schemes, and any
// non-local url(...).
func validateCSS(css, where string) error {
	clean, err := decodeCSSForScan(css, where)
	if err != nil {
		return err
	}
	lower := strings.ToLower(clean)

	for _, forbidden := range []struct {
		needle string
		reason string
	}{
		{"@import", "must not contain @import"},
		{"@font-face", "must not contain @font-face"},
		{"@namespace", "must not contain @namespace"},
		{"image-set(", "must not contain image-set()"},
		{"cross-fade(", "must not contain cross-fade()"},
		{"expression(", "must not contain CSS expression()"},
		{"behavior:", "contains forbidden CSS binding"},
		{"-moz-binding", "contains forbidden CSS binding"},
	} {
		if strings.Contains(lower, forbidden.needle) {
			return invalidf("svg %s %s", where, forbidden.reason)
		}
	}
	if hasForbiddenURISchemeDecoded(clean) {
		return invalidf("svg %s contains a forbidden URI scheme", where)
	}
	return validateCSSURLsDecoded(clean, where)
}

// validateCSSURLs scans for every url(...) invocation (case-insensitive, after
// CSS escape/comment normalization) and rejects any target that is not a local
// #id fragment.
func validateCSSURLs(raw, where string) error {
	clean, err := decodeCSSForScan(raw, where)
	if err != nil {
		return err
	}
	return validateCSSURLsDecoded(clean, where)
}

func validateCSSURLsDecoded(clean, where string) error {
	lower := strings.ToLower(clean)
	pos := 0
	for {
		idx := strings.Index(lower[pos:], "url(")
		if idx < 0 {
			return nil
		}
		start := pos + idx + 4
		// Ensure "url(" isn't part of an identifier like "myurl(".
		if pos+idx > 0 {
			prev := lower[pos+idx-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= '0' && prev <= '9') || prev == '-' || prev == '_' {
				pos = start
				continue
			}
		}
		end := strings.IndexByte(clean[start:], ')')
		if end < 0 {
			return invalidf("svg %s contains unterminated url(...)", where)
		}
		target := strings.TrimSpace(clean[start : start+end])
		if len(target) >= 2 && ((target[0] == '"' && target[len(target)-1] == '"') || (target[0] == '\'' && target[len(target)-1] == '\'')) {
			target = strings.TrimSpace(target[1 : len(target)-1])
		}
		if err := validateLocalFragment(target, where+" url()"); err != nil {
			return invalidf("svg %s url(%q) must reference a local #id fragment", where, target)
		}
		pos = start + end + 1
	}
}

// decodeCSSForScan strips real CSS /* ... */ comments (never inside quoted
// strings) and resolves CSS backslash hex/char escapes (e.g. \75rl -> url) so
// obfuscated directives cannot evade scanning. Unterminated real comments or
// quoted strings are rejected instead of silently truncating.
func decodeCSSForScan(s, where string) (string, error) {
	var b strings.Builder
	b.Grow(len(s))
	var quote byte
	i := 0
	for i < len(s) {
		// Outside quoted strings, handle /* ... */ comments strictly.
		if quote == 0 && i+1 < len(s) && s[i] == '/' && s[i+1] == '*' {
			end := strings.Index(s[i+2:], "*/")
			if end < 0 {
				return "", invalidf("svg %s contains unterminated CSS comment", where)
			}
			i += 2 + end + 2
			continue
		}
		// Decode CSS backslash escapes (both inside and outside strings).
		if s[i] == '\\' && i+1 < len(s) {
			i++
			hexStart := i
			for i < len(s) && i-hexStart < 6 && isHexByte(s[i]) {
				i++
			}
			if i > hexStart {
				v, err := strconv.ParseUint(s[hexStart:i], 16, 32)
				if err == nil && v > 0 && v <= utf8.MaxRune {
					b.WriteRune(rune(v))
				}
				// Optional single trailing whitespace after hex escape.
				if i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '\f') {
					i++
				}
				continue
			}
			// Escaped literal character (does not close an active quote).
			r, sz := utf8.DecodeRuneInString(s[i:])
			b.WriteRune(r)
			i += sz
			continue
		}
		// Track CSS quoted strings so "/*" or '/*' never starts a comment.
		if quote == 0 && (s[i] == '"' || s[i] == '\'') {
			quote = s[i]
			b.WriteByte(s[i])
			i++
			continue
		}
		if quote != 0 && s[i] == quote {
			quote = 0
			b.WriteByte(s[i])
			i++
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	if quote != 0 {
		return "", invalidf("svg %s contains unterminated CSS string", where)
	}
	return b.String(), nil
}

func isHexByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

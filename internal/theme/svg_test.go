package theme_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/theme"
)

func TestSanitizeSVG_ValidFixtures(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name string
		svg  string
	}{
		{
			name: "minimal",
			svg:  `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100" fill="#121a21"/></svg>`,
		},
		{
			name: "xml prolog with gradients and local fragments",
			svg: `<?xml version="1.0" encoding="UTF-8"?>
<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 800 600">
  <defs>
    <linearGradient id="fog">
      <stop offset="0%" stop-color="#121a21"/>
      <stop offset="100%" stop-color="#26736a"/>
    </linearGradient>
    <circle id="orb" cx="10" cy="10" r="5"/>
  </defs>
  <style>
    @keyframes drift { from { opacity: 0.4; } to { opacity: 0.9; } }
    @media (prefers-reduced-motion: reduce) { .m { animation: none; } }
    .m { fill: url('#fog'); animation: drift 8s infinite alternate; }
  </style>
  <rect class="m" width="800" height="600" style="fill: url(#fog)"/>
  <use href="#orb" x="20" y="20"/>
  <use xlink:href="#orb" x="40" y="40"/>
</svg>`,
		},
		{
			name: "safe SMIL animation on opacity",
			svg:  `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><rect width="10" height="10"><animate attributeName="opacity" values="0.2;0.8;0.2" dur="5s" repeatCount="indefinite"/></rect></svg>`,
		},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := theme.SanitizeSVG([]byte(tc.svg))
			if err != nil {
				t.Fatalf("SanitizeSVG rejected valid SVG %q: %v", tc.name, err)
			}
			if string(out) != tc.svg {
				t.Fatalf("SanitizeSVG mutated valid SVG bytes")
			}
		})
	}
}

func TestSanitizeSVG_AdversarialRejections(t *testing.T) {
	t.Parallel()
	deepOpen := strings.Repeat("<g>", 70)
	deepClose := strings.Repeat("</g>", 70)

	cases := []struct {
		name string
		svg  []byte
	}{
		{"empty", nil},
		{"oversized >512KiB", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1">` + strings.Repeat("a", theme.MaxSVGBytes) + `</svg>`)},
		{"invalid utf-8", []byte("<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 1 1\">\xff</svg>")},
		{"nul byte", []byte("<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 1 1\">\x00</svg>")},
		{"wrong root element", []byte(`<html xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/>`)},
		{"missing svg xmlns", []byte(`<svg viewBox="0 0 100 100"><rect width="10" height="10"/></svg>`)},
		{"missing viewBox", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><rect width="10" height="10"/></svg>`)},
		{"zero-width viewBox", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 0 100"/>`)},
		{"malformed viewBox", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100"/>`)},
		{"DTD internal subset XXE", []byte(`<!DOCTYPE svg [<!ENTITY xxe SYSTEM "file:///etc/passwd">]><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><text>&xxe;</text></svg>`)},
		{"DTD external", []byte(`<!DOCTYPE svg PUBLIC "-//W3C//DTD SVG 1.1//EN" "http://www.w3.org/Graphics/SVG/1.1/DTD/svg11.dtd"><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/>`)},
		{"custom XML entity without DTD", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><text>&evil;</text></svg>`)},
		{"xml-stylesheet PI", []byte(`<?xml-stylesheet type="text/css" href="https://evil.com/a.css"?><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/>`)},
		{"script element", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><script>alert(1)</script></svg>`)},
		{"uppercase SCRIPT element", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><SCRIPT>alert(1)</SCRIPT></svg>`)},
		{"foreignObject element", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><foreignObject><div xmlns="http://www.w3.org/1999/xhtml">x</div></foreignObject></svg>`)},
		{"iframe element", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><iframe src="https://evil.com"/></svg>`)},
		{"object element", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><object data="https://evil.com"/></svg>`)},
		{"embed element", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><embed src="https://evil.com"/></svg>`)},
		{"onload event handler", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1" onload="alert(1)"/>`)},
		{"onclick event handler", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><rect ONCLICK="alert(1)"/></svg>`)},
		{"onbegin SMIL event", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><animate onbegin="alert(1)" attributeName="opacity"/></svg>`)},
		{"xml:base attribute", []byte(`<svg xmlns="http://www.w3.org/2000/svg" xml:base="https://evil.com/" viewBox="0 0 1 1"/>`)},
		{"javascript href", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><a href="javascript:alert(1)"><rect/></a></svg>`)},
		{"obfuscated javascript href", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><a href="java&#x09;script:alert(1)"><rect/></a></svg>`)},
		{"data URI in image href", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><image href="data:image/svg+xml;base64,PHN2Zz4="/></svg>`)},
		{"external href", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><use href="https://evil.com/sprite.svg#x"/></svg>`)},
		{"external xlink:href", []byte(`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 1 1"><image xlink:href="https://evil.com/a.png"/></svg>`)},
		{"protocol-relative href", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><use href="//evil.com/a.svg#x"/></svg>`)},
		{"CSS external url in style tag", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>rect { background: url(https://evil.com/leak.png); }</style></svg>`)},
		{"CSS escaped url bypass", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>rect { background: \75rl("https://evil.com/leak.png"); }</style></svg>`)},
		{"CSS comment url bypass", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>rect { fill: /*x*/url(https://evil.com/x); }</style></svg>`)},
		{"CSS @import", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>@import "https://evil.com/a.css";</style></svg>`)},
		{"CSS CDATA external url", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style><![CDATA[rect { fill: url(https://evil.com/a); }]]></style></svg>`)},
		{"inline style external url", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><rect style="fill: url(https://evil.com/x)"/></svg>`)},
		{"fill attribute external url", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><rect fill="url(https://evil.com/x#g)"/></svg>`)},
		{"SMIL set targeting href", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><a href="#ok"><set attributeName="href" to="javascript:alert(1)"/></a></svg>`)},
		{"SMIL animate targeting onload", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><animate attributeName="onload" to="alert(1)"/></svg>`)},
		{"SMIL animate targeting style", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><animate attributeName="style" to="background:url(https://evil.com/x)"/></svg>`)},
		{"CSS comment-in-string url bypass", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>.a{content:"/*";}.b{background:url(https://evil.com/leak);}.c{content:"*/";}</style></svg>`)},
		{"CSS comment-in-string @import bypass", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>.a{content:"/*";}@import "https://evil.com/x.css";</style></svg>`)},
		{"CSS unclosed real comment", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>/* unclosed</style></svg>`)},
		{"nested style element discarding outer CSS", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>@import "https://evil.com/x.css";<style></style></style></svg>`)},
		{"CSS image-set external URL", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>.a{background-image:image-set("https://evil.com/x.png" 1x);}</style></svg>`)},
		{"CSS -webkit-image-set external URL", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>.a{background-image:-webkit-image-set("https://evil.com/x.png" 1x);}</style></svg>`)},
		{"CSS cross-fade external URL", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>.a{background-image:cross-fade(50% "https://evil.com/x.png", #000);}</style></svg>`)},
		{"CSS @font-face rule", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>@font-face{font-family:x;src:local(Arial);}</style></svg>`)},
		{"CSS @namespace rule", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"><style>@namespace x "http://www.w3.org/1999/xhtml";</style></svg>`)},
		{"foreign XHTML namespace element", []byte(`<svg xmlns="http://www.w3.org/2000/svg" xmlns:x="http://www.w3.org/1999/xhtml" viewBox="0 0 1 1"><x:div>hi</x:div></svg>`)},
		{"excessive nesting depth", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1">` + deepOpen + deepClose + `</svg>`)},
		{"multiple root elements", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/><svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"/>`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := theme.SanitizeSVG(tc.svg); err == nil {
				t.Fatalf("SanitizeSVG accepted adversarial SVG: %s", tc.name)
			} else if !errors.Is(err, theme.ErrValidation) {
				t.Errorf("err %v does not wrap ErrValidation", err)
			}
		})
	}
}

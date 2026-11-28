package fvtt

import (
	"bytes"
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
)

// validatorSeeds are texts on both sides of every rule the validator has.
var validatorSeeds = []string{
	``, ` `, `{}`, `[]`, `{ }`, `[ ]`, ` {} `, "\t\r\n[]\n", `{}{}`, `[] []`, `{},`, `{]`, `[}`, `{`, `[`, `}`, `]`,
	`null`, `true`, `false`, `nul`, `tru`, `fals`, `nulll`, `True`, `NULL`, `nullx`, `true false`,
	`0`, `-0`, `1`, `-1`, `12`, `01`, `-01`, `1.`, `1.5`, `.5`, `-.5`, `1e5`, `1E5`, `1e+5`, `1e-5`, `1e`, `1e+`, `1.e5`, `1.5e5`,
	`-`, `+1`, `--1`, `0x10`, `1_000`, `Infinity`, `NaN`, `1 2`, `0.0`, `0e0`, `00`, `1.2.3`, `1e5e5`, `123456789012345678901234567890`,
	`""`, `"a"`, `"`, `"a`, `"a""`, `"\""`, `"\\"`, `"\\\"`, `"\/\b\f\n\r\t"`, `"\a"`, `"\x41"`, `"A"`, `"\u004"`, `"\u004g"`,
	`"\uD800"`, `"\uDC00\uD800"`, `"😀"`, `"\U0041"`, `"\u"`, `"\`, "\"\x00\"", "\"\x1f\"", "\"\x7f\"", "\"\n\"", "\"\t\"",
	"\"\xff\"", "\"\xc3\"", "\"\xe2\x82\"", "\"\xed\xa0\x80\"", "\"\xc3\xa9\"", `'a'`, `"a" "b"`,
	`{"a":1}`, `{"a":1,}`, `{,}`, `{"a"}`, `{"a":}`, `{"a" 1}`, `{a:1}`, `{"a":1 "b":2}`, `{"a":1,"a":2}`, `{"a":{"b":[1,{"c":null}]}}`,
	`{1:2}`, `{"a":1,,"b":2}`, `{"a"::1}`, `{"":0}`, `{ "a" : 1 , "b" : [ ] }`, `{"a":1}}`, `{"a":[}`, `{"a":{]}`,
	`[1]`, `[1,]`, `[,]`, `[,1]`, `[1 2]`, `[1,2]`, `[[]]`, `[[],[]]`, `[[[]]]`, `[{}]`, `[{},{}]`, `[1,[2,[3,[4]]]]`, `[1]]`, `[[1]`,
	`[null,true,false,0,"",{},[]]`, `[:]`, `["a":1]`, "\xef\xbb\xbf{}", "{}\x00", "\x00", "\xff", "\v{}", "{}\f", "{\u00a0}", "/*c*/{}", "{}//c",
	`{"_id":"a","name":"x","pages":[{"_id":"p","text":{"content":"<p>x</p>"}}],"ownership":{"default":2}}`,
}

// TestValidatorAgreesWithJSON: the validator says what json.Valid says, on
// the seeds and on what small edits make of them.
func TestValidatorAgreesWithJSON(t *testing.T) {
	t.Parallel()
	var v validator
	check := func(text []byte) {
		t.Helper()
		if got, want := v.valid(text, nil), json.Valid(text); got != want {
			t.Fatalf("valid(%q) = %v, json.Valid says %v", text, got, want)
		}
	}
	for _, seed := range validatorSeeds {
		check([]byte(seed))
	}
	rng := rand.New(rand.NewPCG(7, 289))
	alphabet := []byte("{}[]\",:\\ \n\t0123456789-+.eEtrufalsn/bxU\x00\x1f\x7f\xff\xc3\xa9")
	n := 200_000
	if testing.Short() {
		n = 20_000
	}
	for range n {
		text := []byte(validatorSeeds[rng.IntN(len(validatorSeeds))])
		for range 1 + rng.IntN(3) {
			at := rng.IntN(len(text) + 1)
			switch rng.IntN(4) {
			case 0: // insert
				text = append(text[:at], append([]byte{alphabet[rng.IntN(len(alphabet))]}, text[at:]...)...)
			case 1: // delete
				if at < len(text) {
					text = append(text[:at], text[at+1:]...)
				}
			case 2: // replace
				if at < len(text) {
					text[at] = alphabet[rng.IntN(len(alphabet))]
				}
			default: // splice in another seed
				other := validatorSeeds[rng.IntN(len(validatorSeeds))]
				text = append(text[:at], append([]byte(other), text[at:]...)...)
			}
		}
		check(text)
	}
}

// TestValidatorDepth: the nesting limit is encoding/json's, to the level.
func TestValidatorDepth(t *testing.T) {
	t.Parallel()
	var v validator
	for _, depth := range []int{1, 64, maxJSONDepth - 1, maxJSONDepth, maxJSONDepth + 1, 2 * maxJSONDepth} {
		for name, text := range map[string]string{
			"arrays":   strings.Repeat("[", depth) + strings.Repeat("]", depth),
			"objects":  strings.Repeat(`{"a":`, depth-1) + "{}" + strings.Repeat("}", depth-1),
			"mixed":    strings.Repeat(`[{"a":`, depth/2) + "1" + strings.Repeat("}]", depth/2),
			"unclosed": strings.Repeat("[", depth),
		} {
			got, want := v.valid([]byte(text), nil), json.Valid([]byte(text))
			if got != want {
				t.Errorf("%s nested %d deep: valid = %v, json.Valid says %v", name, depth, got, want)
			}
			if name == "arrays" && want != (depth <= maxJSONDepth) {
				t.Errorf("json.Valid takes arrays nested %d deep: %v; maxJSONDepth = %d is not its limit", depth, want, maxJSONDepth)
			}
		}
	}
	// What one text left on the stack of open containers does not reach
	// into the next.
	if !v.valid([]byte(`[[[{"a":[1]}]]]`), nil) || !v.valid([]byte(`{"a":{"b":{"c":[{}]}}}`), nil) || v.valid([]byte(`[[[{"a":[1]]]]]`), nil) {
		t.Errorf("the validator's state leaks from one text into the next")
	}
}

// TestValidatorAllocatesNothing: saying no costs no more than saying yes,
// and neither allocates. json.Valid's no was ten allocations.
func TestValidatorAllocatesNothing(t *testing.T) {
	var v validator
	texts := [][]byte{
		[]byte("\xff"), []byte("{"), []byte("x"), []byte(`{"a":`), []byte(`{"a":1}`), []byte(`[1,2,{"a":"b\n"}]`),
		[]byte(strings.Repeat("[", 100)), bytes.Repeat([]byte(`{"a":[`), 50),
	}
	if allocs := testing.AllocsPerRun(100, func() {
		for _, text := range texts {
			v.valid(text, nil)
		}
	}); allocs != 0 {
		t.Errorf("%v allocations for %d texts, want none", allocs, len(texts))
	}
}

// TestValidatorReportsItsWork: a long text is reported piece by piece, and a
// no from the callback ends the pass.
func TestValidatorReportsItsWork(t *testing.T) {
	t.Parallel()
	var v validator
	text := []byte("[" + strings.Repeat(`{"a":"bcdefgh"},`, 8<<10) + "1]")
	calls, total := 0, 0
	if !v.valid(text, func(n int) bool { calls++; total += n; return true }) {
		t.Fatalf("a valid text was refused")
	}
	if want := len(text) / skipPoll; calls < want-1 || calls > want+1 || total > len(text) || total < len(text)-skipPoll-64 {
		t.Errorf("%d reports of %d bytes in all for %d bytes, want one every %d", calls, total, len(text), skipPoll)
	}
	calls = 0
	if v.valid(text, func(int) bool { calls++; return calls < 3 }) || calls != 3 {
		t.Errorf("after a no on the third report the pass went on (%d reports)", calls)
	}
}

// FuzzValidator holds the validator to json.Valid on anything.
func FuzzValidator(f *testing.F) {
	for _, seed := range validatorSeeds {
		f.Add([]byte(seed))
	}
	f.Add([]byte(strings.Repeat("[", maxJSONDepth+1)))
	f.Fuzz(func(t *testing.T, text []byte) {
		var v validator
		if got, want := v.valid(text, nil), json.Valid(text); got != want {
			t.Fatalf("valid(%q) = %v, json.Valid says %v", text, got, want)
		}
	})
}

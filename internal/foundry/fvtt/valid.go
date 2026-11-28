package fvtt

// maxJSONDepth is how deep a JSON text may nest: encoding/json's own limit,
// kept so that the validator here and the decoders behind it (json.Unmarshal
// for a string token and for a small subtree) agree on what JSON is.
const maxJSONDepth = 10000

// validator decides whether a text is JSON, as json.Valid does, without
// allocating anything, whatever the answer.
//
// json.Valid is not used because of what it costs to say no: it builds an
// error value, ten allocations and some 450 ns, for a text of one byte. The
// reader asks once per NeDB line and once per LevelDB value, so a file of
// lines that are not JSON cost a hundred times what its bytes were charged.
// Here a refusal costs what the bytes read up to it cost, and nothing else.
//
// What it accepts is what json.Valid accepts (TestValidatorAgreesWithJSON
// and FuzzValidator hold it to that): one value with white space around it,
// strings of any bytes but raw control characters, with the escapes JSON
// names, duplicate keys, at most maxJSONDepth open containers.
type validator struct {
	// object holds, for each open container, one bit: set for an object,
	// clear for an array. It lives here and not on the stack so that a text
	// of two bytes does not pay for clearing it.
	object [maxJSONDepth/8 + 1]byte
}

// valid reports whether d is JSON. work, when not nil, is told of the bytes
// passed over every skipPoll of them and answers whether to go on; once it
// says no the result is false and means nothing.
func (v *validator) valid(d []byte, work func(n int) bool) bool {
	depth, i, mark := 0, 0, 0
	for {
		// A value starts at d[i], after white space.
		if i = skipSpace(d, i); i >= len(d) {
			return false
		}
		if i-mark >= skipPoll {
			if work != nil && !work(i-mark) {
				return false
			}
			mark = i
		}
		switch c := d[i]; {
		case c == '{' || c == '[':
			if depth == maxJSONDepth {
				return false
			}
			if c == '{' {
				v.object[depth>>3] |= 1 << (depth & 7)
			} else {
				v.object[depth>>3] &^= 1 << (depth & 7)
			}
			depth++
			if i = skipSpace(d, i+1); i >= len(d) {
				return false
			}
			if d[i] != c+2 { // '}' is '{'+2 and ']' is '['+2
				if c == '{' {
					if i = validKey(d, i); i < 0 {
						return false
					}
				}
				continue
			}
			depth--
			i++
		case c == '"':
			if i = validString(d, i); i < 0 {
				return false
			}
		case c == '-' || (c >= '0' && c <= '9'):
			if i = validNumber(d, i); i < 0 {
				return false
			}
		case c == 't':
			if i = validLiteral(d, i, "true"); i < 0 {
				return false
			}
		case c == 'f':
			if i = validLiteral(d, i, "false"); i < 0 {
				return false
			}
		case c == 'n':
			if i = validLiteral(d, i, "null"); i < 0 {
				return false
			}
		default:
			return false
		}
		// A value ended before d[i]: close what it completes, up to the comma
		// that announces the next value.
		for next := false; !next; {
			if i = skipSpace(d, i); depth == 0 {
				return i == len(d)
			}
			if i >= len(d) {
				return false
			}
			inObject := v.object[(depth-1)>>3]&(1<<((depth-1)&7)) != 0
			switch {
			case d[i] == ',':
				i++
				if inObject {
					if i = validKey(d, skipSpace(d, i)); i < 0 {
						return false
					}
				}
				next = true
			case d[i] == '}' && inObject, d[i] == ']' && !inObject:
				depth--
				i++
			default:
				return false
			}
		}
	}
}

// validKey returns the index just past the object key that must open at
// d[i] and the colon after it, or -1.
func validKey(d []byte, i int) int {
	if i >= len(d) || d[i] != '"' {
		return -1
	}
	if i = validString(d, i); i < 0 {
		return -1
	}
	if i = skipSpace(d, i); i >= len(d) || d[i] != ':' {
		return -1
	}
	return i + 1
}

// validString returns the index just past the string that opens at d[i], or
// -1 when it does not close or holds what a JSON string may not.
func validString(d []byte, i int) int {
	for j := i + 1; j < len(d); j++ {
		switch c := d[j]; {
		case c == '"':
			return j + 1
		case c < 0x20:
			return -1
		case c == '\\':
			if j++; j >= len(d) {
				return -1
			}
			switch d[j] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				if j+4 >= len(d) {
					return -1
				}
				for _, h := range d[j+1 : j+5] {
					if (h < '0' || h > '9') && (h < 'a' || h > 'f') && (h < 'A' || h > 'F') {
						return -1
					}
				}
				j += 4
			default:
				return -1
			}
		}
	}
	return -1
}

// validNumber returns the index just past the number that opens at d[i], or
// -1. What follows the number is the caller's to judge.
func validNumber(d []byte, i int) int {
	digits := func() bool {
		start := i
		for i < len(d) && d[i] >= '0' && d[i] <= '9' {
			i++
		}
		return i > start
	}
	if d[i] == '-' {
		i++
	}
	switch {
	case i >= len(d):
		return -1
	case d[i] == '0':
		i++
	case !digits():
		return -1
	}
	if i < len(d) && d[i] == '.' {
		if i++; !digits() {
			return -1
		}
	}
	if i < len(d) && (d[i] == 'e' || d[i] == 'E') {
		if i++; i < len(d) && (d[i] == '+' || d[i] == '-') {
			i++
		}
		if !digits() {
			return -1
		}
	}
	return i
}

func validLiteral(d []byte, i int, word string) int {
	if len(d)-i < len(word) || string(d[i:i+len(word)]) != word {
		return -1
	}
	return i + len(word)
}

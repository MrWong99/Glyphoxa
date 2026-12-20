package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// ReplyCompleteArg is the argument name a [Loop] with
// [Loop.EndOnReplyComplete] set splices into the declared schema of every
// granted [ProposalMediated] Tool (#687). The model sets it true on a call made
// in a round whose prose is already the complete spoken reply; the loop then
// ends the Turn without a follow-up generation that would answer a second
// time. The name is reserved: a Tool whose own schema already declares it is
// left unmarked.
//
// The arg is OPTIONAL in the declared schema on purpose: a provider that
// validates tool args would reject a call missing a required arg AFTER the
// round's prose was spoken, where no retry or fallback applies (ADR-0044's
// mid-stream rule), losing the proposal. Absent means today's behaviour.
const ReplyCompleteArg = "reply_complete"

// replyCompleteDescription is the declared property description: the only
// compliance lever an optional arg has.
const replyCompleteDescription = `Always set this. true: what you have already said in this turn is your complete reply and you will say nothing more after this call. false: you still have to answer, you will call another tool, or you have only said a short filler such as "One moment."`

// replyCompleteToolHint is appended to the Description of every Tool whose
// declaration carries [ReplyCompleteArg].
const replyCompleteToolHint = " Always set reply_complete on this call."

// replyCompleteFragment is the property spliced into a schema's "properties"
// object. Built once so every declaration is byte-identical across Turns (the
// provider prompt cache and the ADR-0021 prompt_hash both key on these bytes).
var replyCompleteFragment = func() string {
	desc, err := json.Marshal(replyCompleteDescription)
	if err != nil {
		panic(err) // marshaling a string cannot fail
	}
	return `"` + ReplyCompleteArg + `":{"type":"boolean","description":` + string(desc) + `}`
}()

// withReplyCompleteArg returns schema with [ReplyCompleteArg] appended LAST to
// its "properties" (creating "properties" when absent), never touching
// "required". It is a byte splice, not a re-marshal: every original byte, the
// property order and the whitespace are kept, so the declared prompt changes by
// exactly the one addition. ok=false (schema returned unchanged) when the
// schema is not a JSON object, its "properties" is not an object or already
// holds the arg, or it carries "properties" twice.
func withReplyCompleteArg(schema json.RawMessage) (json.RawMessage, bool) {
	s := bytes.TrimSpace(schema)
	if len(s) == 0 {
		s = []byte(`{"type":"object"}`)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(s, &top); err != nil || top == nil {
		return schema, false
	}
	if raw, has := top["properties"]; has {
		var props map[string]json.RawMessage
		if err := json.Unmarshal(raw, &props); err != nil || props == nil {
			return schema, false
		}
		if _, taken := props[ReplyCompleteArg]; taken {
			return schema, false
		}
	}

	ins, err := spliceOffsets(s)
	if err != nil {
		return schema, false
	}

	var out []byte
	if ins.hasProps {
		out = make([]byte, 0, len(s)+len(replyCompleteFragment)+1)
		out = append(out, s[:ins.propsEnd]...)
		if ins.propsCount > 0 {
			out = append(out, ',')
		}
		out = append(out, replyCompleteFragment...)
		out = append(out, s[ins.propsEnd:]...)
	} else {
		out = make([]byte, 0, len(s)+len(replyCompleteFragment)+16)
		out = append(out, s[:ins.lastEnd]...)
		if ins.topCount > 0 {
			out = append(out, ',')
		}
		out = append(out, `"properties":{`...)
		out = append(out, replyCompleteFragment...)
		out = append(out, '}')
		out = append(out, s[ins.lastEnd:]...)
	}
	if !json.Valid(out) {
		return schema, false
	}
	return out, true
}

// spliceInsert holds the byte offsets [withReplyCompleteArg] splices at.
type spliceInsert struct {
	hasProps   bool
	propsEnd   int // offset just past the last member of "properties" (or its '{')
	propsCount int // members already in "properties"
	lastEnd    int // offset just past the last top-level member (or the '{')
	topCount   int // top-level members
}

// errSchemaShape is the internal "cannot splice" signal of [spliceOffsets].
var errSchemaShape = errors.New("tool: schema shape cannot take reply_complete")

// spliceOffsets walks the top-level object of s with a token decoder. Offsets
// are read right after a Token/Decode, never after More() (More skips
// whitespace, which would move the insert point past it).
func spliceOffsets(s []byte) (spliceInsert, error) {
	var ins spliceInsert
	dec := json.NewDecoder(bytes.NewReader(s))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return ins, errSchemaShape
	}
	ins.lastEnd = int(dec.InputOffset())
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return ins, err
		}
		key, _ := tok.(string)
		if key == "properties" {
			if ins.hasProps {
				return ins, errSchemaShape
			}
			ins.hasProps = true
			if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
				return ins, errSchemaShape
			}
			ins.propsEnd = int(dec.InputOffset())
			for dec.More() {
				if _, err := dec.Token(); err != nil {
					return ins, err
				}
				var skip json.RawMessage
				if err := dec.Decode(&skip); err != nil {
					return ins, err
				}
				ins.propsCount++
				ins.propsEnd = int(dec.InputOffset())
			}
			if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
				return ins, errSchemaShape
			}
		} else {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return ins, err
			}
		}
		ins.topCount++
		ins.lastEnd = int(dec.InputOffset())
	}
	return ins, nil
}

// splitReplyComplete removes [ReplyCompleteArg] from a call's args so the
// handler sees exactly the args its own InputSchema declares (ADR-0029: the
// mark is turn flow, never authority). present reports the key exists;
// complete that its value is JSON true or the string "true" (trimmed, any
// case). Args without the key come back byte-identical; args that are not a
// JSON object come back unchanged with present=false. With the key, the rest
// is re-marshaled: semantically equal, key order not kept (handlers decode
// into structs).
func splitReplyComplete(args json.RawMessage) (clean json.RawMessage, present, complete bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(args, &obj); err != nil || obj == nil {
		return args, false, false
	}
	raw, has := obj[ReplyCompleteArg]
	if !has {
		return args, false, false
	}
	complete = markValueComplete(raw)
	delete(obj, ReplyCompleteArg)
	out, err := json.Marshal(obj)
	if err != nil {
		return args, true, complete
	}
	return out, true, complete
}

// ReadReplyComplete is the read-only view of [splitReplyComplete] for
// measurement (llmbench): whether args carry [ReplyCompleteArg] and whether it
// marks the reply complete, under the same rules the [Loop] honors.
func ReadReplyComplete(args json.RawMessage) (present, complete bool) {
	_, present, complete = splitReplyComplete(args)
	return present, complete
}

// markValueComplete reports whether a reply_complete value means "complete":
// JSON true, or a string that trims to "true" in any case.
func markValueComplete(raw json.RawMessage) bool {
	var b bool
	if err := json.Unmarshal(raw, &b); err == nil {
		return b
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.EqualFold(strings.TrimSpace(s), "true")
	}
	return false
}

// replyMark classifies one executed round for [Loop.EndOnReplyComplete] and
// [Loop.LogUnmarkedFollowUps].
type replyMark int

const (
	// markNone: the round is not a candidate (no prose, a call to a non-proposal
	// Tool, or an error result).
	markNone replyMark = iota
	// markAbsent: a candidate round whose calls carry no reply_complete key.
	markAbsent
	// markDeclined: a candidate round with the key present but never complete.
	markDeclined
	// markComplete: a candidate round where every call carries reply_complete
	// and at least one is true; the turn ends on it.
	markComplete
)

func (m replyMark) String() string {
	switch m {
	case markAbsent:
		return "absent"
	case markDeclined:
		return "false"
	case markComplete:
		return "true"
	default:
		return "none"
	}
}

// executeRound runs every call of one round and classifies the round's reply
// mark. A call to a marked Tool is executed with [ReplyCompleteArg] stripped;
// asst keeps the ORIGINAL inputs, so the conversation echoes exactly what the
// model emitted (tool_use / tool_result pairing). allErrors reports every
// result is an error (the no-progress tracker).
func (l *Loop) executeRound(ctx context.Context, asst AssistantMessage, marked map[string]bool) (results []ToolResult, allErrors bool, mark replyMark) {
	results = make([]ToolResult, len(asst.ToolCalls))
	allErrors = true
	// candidate: a prose round whose calls are all proposal-mediated — the
	// double-answer shape, classified whether or not the mark is declared so
	// the residual is logged with the mark off too. allMarked: every call can
	// carry the mark, which ending the turn needs (declared iff honored).
	candidate := strings.TrimSpace(asst.Text) != ""
	allMarked := len(marked) > 0
	anyPresent, anyComplete := false, false
	for i, call := range asst.ToolCalls {
		exec := call
		if marked[call.Name] {
			clean, present, complete := splitReplyComplete(call.Input)
			exec.Input = clean
			anyPresent = anyPresent || present
			anyComplete = anyComplete || complete
		} else {
			allMarked = false
			if !l.proposalMediated(call.Name) {
				candidate = false
			}
		}
		results[i] = l.execute(ctx, exec)
		l.fireToolResult(ctx, call.Name, results[i])
		if results[i].IsError {
			candidate = false
		} else {
			allErrors = false
		}
	}
	switch {
	case !candidate:
		mark = markNone
	case allMarked && anyComplete:
		mark = markComplete
	case anyPresent:
		mark = markDeclined
	default:
		mark = markAbsent
	}
	return results, allErrors, mark
}

// proposalMediated reports whether name resolves to a granted
// [ProposalMediated] Tool.
func (l *Loop) proposalMediated(name string) bool {
	t, _, ok := l.grants.resolve(name)
	if !ok {
		return false
	}
	pm, is := t.(ProposalMediated)
	return is && pm.ProposalMediated()
}

// logReplyComplete records a Turn the model ended by mark. Never the text.
func logReplyComplete(round int, asst AssistantMessage) {
	slog.Info("tool: reply marked complete; turn ends without a follow-up generation",
		"round", round,
		"calls", len(asst.ToolCalls),
		"prose_runes", utf8.RuneCountInString(strings.TrimSpace(asst.Text)))
}

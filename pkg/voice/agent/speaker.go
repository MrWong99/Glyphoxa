package agent

import "context"

// speakerKey is the context key of the turn's speaker.
type speakerKey struct{}

// WithSpeaker returns ctx carrying the Discord user id of the speaker whose
// utterance a turn answers. A streaming turn stamps it on the context it hands
// its [Engine] ([Replier.ReplyStream]), so an engine that has to know who
// spoke can read it with [SpeakerFrom]. speakerID is "" for an utterance that
// could not be attributed.
//
// It is a context value and nothing else: the messages the engine gets are not
// changed by it, and an engine that does not read it behaves as before.
func WithSpeaker(ctx context.Context, speakerID string) context.Context {
	return context.WithValue(ctx, speakerKey{}, speakerID)
}

// SpeakerFrom returns the Discord user id [WithSpeaker] put on ctx, or "" when
// ctx carries none. "" therefore means "unknown" either way, and a caller that
// decides anything by the speaker must treat it as nobody.
func SpeakerFrom(ctx context.Context) string {
	id, _ := ctx.Value(speakerKey{}).(string)
	return id
}

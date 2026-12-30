//go:build !opus

package recording

// Available reports whether this build links the real Opus codec (`-tags opus`).
// Without the tag, [NewDecoder] and [NewEncoder] return [ErrCodecUnavailable]
// so the tree stays green under plain `go test ./...` while tests inject
// deterministic factories.
const Available = false

func init() {
	defaultDecoderFactory = func() (Decoder, error) { return nil, ErrCodecUnavailable }
	defaultEncoderFactory = func() (Encoder, error) { return nil, ErrCodecUnavailable }
}

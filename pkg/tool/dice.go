package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
)

// Dice is the one built-in Tool v1.0 ships (ADR-0028): it rolls NdM — N dice of
// M sides each — and reports the rolls and their sum. It is read-only (ADR-0030)
// so the loop runs it inline during generation; the LLM needs the result to
// keep talking ("you rolled a 17").
//
// The roll source is injectable so tests pin the outcome: a tool-use loop test
// asserting the model's routing must not be flaky on a global RNG. Construct
// with [NewDice] for a seeded production roller or [NewDiceWithRand] for a test
// roller.
//
// One [Dice] is shared across the [Registry] and may be rolled concurrently:
// ADR-0030 runs read-only Tools inline during generation and speculation, and
// ADR-0025 generates all addressed Agents in parallel. A *rand.Rand is not safe
// for concurrent use, so the roll is guarded by mu.
type Dice struct {
	mu  sync.Mutex
	rng *rand.Rand
}

// NewDice returns a Dice backed by a non-deterministic seeded source, for
// production use.
func NewDice() *Dice {
	return &Dice{rng: rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))}
}

// NewDiceWithRand returns a Dice that rolls from rng, for deterministic tests.
// rng must be non-nil.
func NewDiceWithRand(rng *rand.Rand) *Dice {
	if rng == nil {
		panic("tool: NewDiceWithRand: nil rng")
	}
	return &Dice{rng: rng}
}

// Name implements [Tool].
func (*Dice) Name() string { return "dice" }

// Description implements [Tool].
func (*Dice) Description() string {
	return "Roll dice: N dice of M sides each (NdM). Returns the individual rolls and their total."
}

// diceInputSchema is the JSON Schema declared to the LLM for [Dice]'s args.
var diceInputSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "count": {
      "type": "integer",
      "minimum": 1,
      "maximum": 100,
      "description": "Number of dice to roll (N)."
    },
    "sides": {
      "type": "integer",
      "minimum": 2,
      "maximum": 1000,
      "description": "Number of sides per die (M)."
    }
  },
  "required": ["count", "sides"],
  "additionalProperties": false
}`)

// InputSchema implements [Tool].
func (*Dice) InputSchema() json.RawMessage { return diceInputSchema }

// ReadOnly implements [Tool]: rolling dice mutates no state.
func (*Dice) ReadOnly() bool { return true }

// SupportsScope implements [Tool]: dice carries no per-grant Config (its authority
// cannot be narrowed per Agent), so it is a plain on/off grant with no scope editor.
func (*Dice) SupportsScope() bool { return false }

// diceArgs is the decoded shape of [Dice]'s LLM-supplied arguments.
type diceArgs struct {
	Count int `json:"count"`
	Sides int `json:"sides"`
}

// Bounds mirror the input schema; re-validated in [Dice.Roll] because the LLM
// can emit anything (ADR-0029: never trust the model to enforce constraints).
const (
	maxDiceCount = 100
	maxDiceSides = 1000
)

// ErrDiceSyntax is wrapped by [ParseDiceExpr] when its input is not an NdM dice
// expression.
var ErrDiceSyntax = errors.New("dice: not an NdM dice expression")

// ErrDiceRange is wrapped by [Dice.Roll] when the count is outside 1..100 or
// the sides are outside 2..1000, and by [ParseDiceExpr] for a number too large
// to be either.
var ErrDiceRange = errors.New("dice: out of range")

// diceRangeError is a bounds refusal: it matches [ErrDiceRange] and keeps its
// own sentence, which is what the LLM reads when it asked for an unrollable
// roll.
type diceRangeError struct{ msg string }

func (e *diceRangeError) Error() string { return e.msg }
func (e *diceRangeError) Unwrap() error { return ErrDiceRange }

// ParseDiceExpr parses an "NdM" dice expression into (count, sides): the one
// grammar `/roll` and the Roll Table Action share (ADR-0028, ADR-0070). Case
// and surrounding space are ignored. N is optional and defaults to 1 (so "d20"
// == "1d20"); both parts, when present, must be plain digits. It validates only
// the SHAPE (a failure wraps [ErrDiceSyntax]): the numeric bounds are
// [Dice.Roll]'s job, so "0d6" / "101d6" / "2d1" parse cleanly here and are
// refused there. The one range answer it gives itself is for digits that fit no
// int, which wrap [ErrDiceRange].
func ParseDiceExpr(expr string) (count, sides int, err error) {
	s := strings.ToLower(strings.TrimSpace(expr))
	left, right, found := strings.Cut(s, "d")
	if !found || right == "" {
		return 0, 0, fmt.Errorf("%w: %q", ErrDiceSyntax, expr)
	}
	count = 1
	if left != "" {
		count, err = parseNonNegative(left)
		if err != nil {
			return 0, 0, fmt.Errorf("dice count in %q: %w", expr, err)
		}
	}
	sides, err = parseNonNegative(right)
	if err != nil {
		return 0, 0, fmt.Errorf("dice sides in %q: %w", expr, err)
	}
	return count, sides, nil
}

// parseNonNegative parses a base-10 non-negative integer. It rejects anything
// that is not purely digits BEFORE strconv.Atoi, because Atoi accepts a leading
// sign, so this is what makes "+2" / "-2" / "2x" malformed dice parts rather
// than sneaking through as a count. Digits alone can only fail Atoi by
// overflowing, which is a range fault and not a shape one.
func parseNonNegative(s string) (int, error) {
	if s == "" {
		return 0, fmt.Errorf("%w: empty number", ErrDiceSyntax)
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("%w: non-digit %q", ErrDiceSyntax, r)
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, &diceRangeError{msg: fmt.Sprintf("dice: number too large in %q", s)}
	}
	return n, nil
}

// Roll rolls count dice of sides sides and returns the individual results in
// roll order plus their sum. It is the one roller behind the Dice Tool, `/roll`
// and the Roll Table Action (ADR-0028). The bounds are enforced here, for every
// caller: a count outside 1..100 or sides outside 2..1000 wraps [ErrDiceRange].
func (d *Dice) Roll(count, sides int) (rolls []int, total int, err error) {
	if count < 1 || count > maxDiceCount {
		return nil, 0, &diceRangeError{msg: fmt.Sprintf("dice: count must be between 1 and %d, got %d", maxDiceCount, count)}
	}
	if sides < 2 || sides > maxDiceSides {
		return nil, 0, &diceRangeError{msg: fmt.Sprintf("dice: sides must be between 2 and %d, got %d", maxDiceSides, sides)}
	}

	rolls = make([]int, count)
	d.mu.Lock()
	for i := range rolls {
		r := d.rng.IntN(sides) + 1 // 1..sides
		rolls[i] = r
		total += r
	}
	d.mu.Unlock()
	return rolls, total, nil
}

// Execute implements [Tool]. It rolls args.Count dice of args.Sides sides with
// [Dice.Roll] and returns a human-readable line the LLM can speak. dice carries
// no grant scope, so grantConfig is ignored. The argument bounds are enforced
// by Roll, not trusted from the model.
func (d *Dice) Execute(ctx context.Context, args json.RawMessage, _ any) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	var a diceArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("dice: invalid arguments: %w", err)
	}
	rolls, total, err := d.Roll(a.Count, a.Sides)
	if err != nil {
		return "", err
	}

	if a.Count == 1 {
		return fmt.Sprintf("Rolled 1d%d: %d.", a.Sides, total), nil
	}
	return fmt.Sprintf("Rolled %dd%d: %v (total %d).", a.Count, a.Sides, rolls, total), nil
}

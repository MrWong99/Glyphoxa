package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
)

// fixedRand returns a *rand.Rand with a fixed seed so rolls are reproducible.
func fixedRand() *rand.Rand {
	return rand.New(rand.NewPCG(1, 2))
}

func TestDiceMetadata(t *testing.T) {
	d := NewDiceWithRand(fixedRand())
	if d.Name() != "dice" {
		t.Errorf("Name = %q, want dice", d.Name())
	}
	if !d.ReadOnly() {
		t.Error("dice must be read-only (ADR-0030)")
	}
	if !json.Valid(d.InputSchema()) {
		t.Error("InputSchema is not valid JSON")
	}
}

func TestDiceExecuteDeterministic(t *testing.T) {
	// Same seed → same rolls, twice.
	args := json.RawMessage(`{"count":3,"sides":6}`)
	got1, err := NewDiceWithRand(fixedRand()).Execute(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	got2, err := NewDiceWithRand(fixedRand()).Execute(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if got1 != got2 {
		t.Errorf("same seed gave different results: %q vs %q", got1, got2)
	}
	if !strings.HasPrefix(got1, "Rolled 3d6:") {
		t.Errorf("unexpected result %q", got1)
	}
}

func TestDiceExecuteSingleDie(t *testing.T) {
	got, err := NewDiceWithRand(fixedRand()).Execute(
		context.Background(), json.RawMessage(`{"count":1,"sides":20}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.HasPrefix(got, "Rolled 1d20:") {
		t.Errorf("single-die phrasing wrong: %q", got)
	}
}

func TestDiceExecuteTotalInRange(t *testing.T) {
	// Every 4d6 total must land in [4,24]; sample a chunk of seeds and rolls.
	for seed := uint64(0); seed < 50; seed++ {
		d := NewDiceWithRand(rand.New(rand.NewPCG(seed, seed+1)))
		for range 20 {
			out, err := d.Execute(context.Background(), json.RawMessage(`{"count":4,"sides":6}`), nil)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			var total int
			i := strings.LastIndex(out, "total ")
			if i < 0 {
				t.Fatalf("cannot find total in %q", out)
			}
			if _, err := fmt.Sscanf(out[i:], "total %d).", &total); err != nil {
				t.Fatalf("cannot parse total from %q: %v", out, err)
			}
			if total < 4 || total > 24 {
				t.Errorf("4d6 total %d out of range, output %q", total, out)
			}
		}
	}
}

func TestDiceExecuteRejectsBadArgs(t *testing.T) {
	d := NewDiceWithRand(fixedRand())
	cases := []struct {
		name string
		args string
	}{
		{"not json", `not json`},
		{"count zero", `{"count":0,"sides":6}`},
		{"count too high", `{"count":101,"sides":6}`},
		{"sides one", `{"count":1,"sides":1}`},
		{"sides too high", `{"count":1,"sides":1001}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := d.Execute(context.Background(), json.RawMessage(tc.args), nil); err == nil {
				t.Errorf("expected error for args %q", tc.args)
			}
		})
	}
}

func TestDiceConcurrentRolls(t *testing.T) {
	// One shared Dice rolled in parallel — the documented execution model
	// (ADR-0030 inline-during-speculation + ADR-0025 parallel agents). Run
	// under -race to catch an unguarded *rand.Rand.
	d := NewDice()
	var wg sync.WaitGroup
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := d.Execute(context.Background(), json.RawMessage(`{"count":5,"sides":20}`), nil); err != nil {
				t.Errorf("concurrent Execute: %v", err)
			}
		}()
	}
	wg.Wait()
}

func TestDiceExecuteHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := NewDiceWithRand(fixedRand()).Execute(ctx, json.RawMessage(`{"count":1,"sides":6}`), nil); err == nil {
		t.Error("expected error on canceled context")
	}
}

// TestParseDiceExpr pins the one NdM grammar `/roll` and the Roll Table Action
// share: N optional, case and surrounding space ignored, plain digits only. It
// checks the SHAPE; the bounds are Roll's.
func TestParseDiceExpr(t *testing.T) {
	ok := []struct {
		expr         string
		count, sides int
	}{
		{"2d6", 2, 6},
		{"d20", 1, 20},
		{" 3D8 ", 3, 8},
		// Out of bounds, but well-formed: Roll refuses these, not the parser.
		{"0d6", 0, 6},
		{"101d6", 101, 6},
		{"2d1", 2, 1},
	}
	for _, tc := range ok {
		count, sides, err := ParseDiceExpr(tc.expr)
		if err != nil {
			t.Errorf("ParseDiceExpr(%q): %v", tc.expr, err)
			continue
		}
		if count != tc.count || sides != tc.sides {
			t.Errorf("ParseDiceExpr(%q) = %dd%d, want %dd%d", tc.expr, count, sides, tc.count, tc.sides)
		}
	}

	for _, expr := range []string{"", "d", "2d", "2x6", "-1d6", "+2d6", "2d+6", "1d6+2", "2d6d8", "banana", "2 d6"} {
		_, _, err := ParseDiceExpr(expr)
		if !errors.Is(err, ErrDiceSyntax) {
			t.Errorf("ParseDiceExpr(%q) = %v, want ErrDiceSyntax", expr, err)
		}
		if errors.Is(err, ErrDiceRange) {
			t.Errorf("ParseDiceExpr(%q) = %v: a malformed expression is not a range fault", expr, err)
		}
	}
}

// TestParseDiceExpr_OverflowIsARangeFault: digits that fit no int are a
// well-formed expression asking for too much, so the caller gives the range
// answer ("up to 100 dice") rather than the syntax one.
func TestParseDiceExpr_OverflowIsARangeFault(t *testing.T) {
	for _, expr := range []string{"99999999999999999999d6", "2d99999999999999999999"} {
		_, _, err := ParseDiceExpr(expr)
		if !errors.Is(err, ErrDiceRange) || errors.Is(err, ErrDiceSyntax) {
			t.Errorf("ParseDiceExpr(%q) = %v, want ErrDiceRange only", expr, err)
		}
	}
}

// TestDice_Roll_Structured: Roll returns every die and their sum, each die in
// 1..sides.
func TestDice_Roll_Structured(t *testing.T) {
	d := NewDiceWithRand(fixedRand())
	for _, tc := range []struct{ count, sides int }{{1, 20}, {3, 6}, {100, 1000}, {5, 2}} {
		rolls, total, err := d.Roll(tc.count, tc.sides)
		if err != nil {
			t.Fatalf("Roll(%d, %d): %v", tc.count, tc.sides, err)
		}
		if len(rolls) != tc.count {
			t.Fatalf("Roll(%d, %d) returned %d dice", tc.count, tc.sides, len(rolls))
		}
		sum := 0
		for _, r := range rolls {
			if r < 1 || r > tc.sides {
				t.Errorf("Roll(%d, %d): die %d is outside 1..%d", tc.count, tc.sides, r, tc.sides)
			}
			sum += r
		}
		if total != sum {
			t.Errorf("Roll(%d, %d): total %d, dice sum to %d", tc.count, tc.sides, total, sum)
		}
	}
}

// TestDice_Roll_Bounds: the bounds are Roll's, for every caller, and a refusal
// names what was wrong in the sentence the LLM has always been given.
func TestDice_Roll_Bounds(t *testing.T) {
	d := NewDiceWithRand(fixedRand())
	cases := []struct {
		count, sides int
		want         string
	}{
		{0, 6, "dice: count must be between 1 and 100, got 0"},
		{101, 6, "dice: count must be between 1 and 100, got 101"},
		{-1, 6, "dice: count must be between 1 and 100, got -1"},
		{1, 1, "dice: sides must be between 2 and 1000, got 1"},
		{1, 1001, "dice: sides must be between 2 and 1000, got 1001"},
	}
	for _, tc := range cases {
		rolls, total, err := d.Roll(tc.count, tc.sides)
		if !errors.Is(err, ErrDiceRange) {
			t.Errorf("Roll(%d, %d) = %v, want ErrDiceRange", tc.count, tc.sides, err)
			continue
		}
		if err.Error() != tc.want {
			t.Errorf("Roll(%d, %d) message = %q, want %q", tc.count, tc.sides, err.Error(), tc.want)
		}
		if rolls != nil || total != 0 {
			t.Errorf("Roll(%d, %d) returned dice %v total %d with its refusal", tc.count, tc.sides, rolls, total)
		}
	}
}

// TestDice_Execute_DelegatesToRoll: the Tool's line is the structured roll,
// worded. Two rollers on one seed give the same numbers through either door,
// and an out-of-bounds Execute is Roll's refusal.
func TestDice_Execute_DelegatesToRoll(t *testing.T) {
	rolls, total, err := NewDiceWithRand(fixedRand()).Roll(3, 6)
	if err != nil {
		t.Fatalf("Roll: %v", err)
	}
	got, err := NewDiceWithRand(fixedRand()).Execute(context.Background(), json.RawMessage(`{"count":3,"sides":6}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if want := fmt.Sprintf("Rolled 3d6: %v (total %d).", rolls, total); got != want {
		t.Errorf("Execute = %q, want %q", got, want)
	}

	one, total, err := NewDiceWithRand(fixedRand()).Roll(1, 20)
	if err != nil {
		t.Fatalf("Roll: %v", err)
	}
	got, err = NewDiceWithRand(fixedRand()).Execute(context.Background(), json.RawMessage(`{"count":1,"sides":20}`), nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if want := fmt.Sprintf("Rolled 1d20: %d.", one[0]); got != want || total != one[0] {
		t.Errorf("Execute = %q, want %q (total %d)", got, want, total)
	}

	if _, err := NewDiceWithRand(fixedRand()).Execute(context.Background(), json.RawMessage(`{"count":101,"sides":6}`), nil); !errors.Is(err, ErrDiceRange) {
		t.Errorf("out-of-bounds Execute = %v, want ErrDiceRange", err)
	}
}

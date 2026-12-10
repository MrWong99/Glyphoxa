package presence

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/disgoorg/disgo/discord"

	"github.com/MrWong99/Glyphoxa/pkg/tool"
)

// RollCommand builds the /roll slash command (ADR-0010: anyone in the configured
// Guild). It parses an NdM dice expression with the Dice Tool's own parser
// (tool.ParseDiceExpr, shared with the Roll Table Action, ADR-0070) and answers
// with the result of the built-in Dice Tool (pkg/tool.Dice) — the SAME code the
// Agent tool-use loop rolls with, never a re-implementation. A malformed expression or an
// out-of-bounds roll is answered with a graceful ephemeral hint, and the handler
// returns nil (a domain error, not an unexpected failure).
func RollCommand(dice *tool.Dice) Command {
	return Command{
		Path:        "roll",
		Description: "Roll dice, e.g. 2d6 or d20.",
		Options: []discord.ApplicationCommandOption{
			discord.ApplicationCommandOptionString{
				Name:        "dice",
				Description: "Dice expression like 2d6 or d20.",
				Required:    true,
			},
		},
		GMOnly: false,
		Handle: func(ctx context.Context, ic *Interaction) error {
			expr, _ := ic.String("dice")
			count, sides, err := tool.ParseDiceExpr(expr)
			if err != nil {
				return ic.ReplyEphemeral(rollHint(expr))
			}
			args, err := json.Marshal(struct {
				Count int `json:"count"`
				Sides int `json:"sides"`
			}{count, sides})
			if err != nil {
				return err // marshalling two ints cannot fail; propagate if it ever does
			}
			// The Dice Tool re-validates the bounds it declares (count 1..100,
			// sides 2..1000); an out-of-range NdM comes back as an error we turn
			// into the same graceful hint rather than a crash or silent drop.
			result, err := dice.Execute(ctx, args, nil)
			if err != nil {
				return ic.ReplyEphemeral(rollHint(expr))
			}
			return ic.Reply(result)
		},
	}
}

// rollHint is the graceful error reply for an unrollable expression.
func rollHint(expr string) string {
	return fmt.Sprintf("Can't roll %q — use NdM like 2d6 (N optional, e.g. d20).", expr)
}

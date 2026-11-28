// Package htmlmd converts Foundry VTT rich text (journal page and biography
// HTML, with Foundry's enricher syntax) into the Markdown dialect Glyphoxa's
// web renderer understands (web/src/components/ui/Markdown.tsx).
package htmlmd

import (
	"golang.org/x/net/html"
)

// Link is one document reference found in the text: an @UUID[...] enricher, a
// legacy @JournalEntry[...]-style link, or an already-enriched
// <a class="content-link" data-uuid="...">.
type Link struct {
	// Kind is the Foundry document type the link targets: "JournalEntry",
	// "Actor", "Scene", "Item", "RollTable", "Macro", "Cards", "PlaylistSound".
	Kind string
	// ID is the 16-character document id, or — for a legacy link written by
	// name — empty with Name set.
	ID string
	// Name is the target's name when a legacy link addressed it by name.
	Name string
	// PageID is the JournalEntryPage id when the link addresses one page.
	PageID string
	// Compendium reports a link into a compendium pack, which never resolves to
	// an imported document.
	Compendium bool
}

// Options tunes a conversion.
type Options struct {
	// Resolve returns the display name of a link's target, used when the link
	// carries no {label}. Nil, or an empty return, falls back to the link's own
	// Name or a neutral placeholder.
	Resolve func(Link) string
}

// Result is a converted text.
type Result struct {
	// Markdown is the player-visible text, with unrevealed secret blocks removed.
	Markdown string
	// Secrets holds the Markdown of each unrevealed
	// <section class="secret"> block, in document order.
	Secrets []string
	// Links lists every document link found, in order, including those inside
	// secret blocks, deduplicated.
	Links []Link
}

// FromHTML converts Foundry HTML.
func FromHTML(src string, opts Options) Result {
	_ = html.NewTokenizer
	return Result{}
}

// FromMarkdown converts a Markdown-format journal page (text.format 2): the
// Markdown is kept, and only Foundry's enrichers are rewritten.
func FromMarkdown(src string, opts Options) Result {
	return Result{Markdown: src}
}

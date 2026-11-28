// Package fvtt reads Foundry VTT exports — single documents, unpacked
// compendium trees, Adventure documents and whole world folders — into one
// version-neutral model. It knows Foundry's formats (v9 to v14) and nothing
// about Glyphoxa.
package fvtt

import (
	"errors"

	"github.com/syndtr/goleveldb/leveldb"
)

// Ownership levels (CONST.DOCUMENT_OWNERSHIP_LEVELS).
const (
	OwnershipInherit  = -1
	OwnershipNone     = 0
	OwnershipLimited  = 1
	OwnershipObserver = 2
	OwnershipOwner    = 3
)

var (
	// ErrNoDocuments means the upload held nothing this package recognizes as
	// a Foundry journal entry, actor or scene.
	ErrNoDocuments = errors.New("fvtt: no Foundry documents found")
	// ErrTooLarge means the upload expands past [MaxExpandedBytes] or holds
	// more than [MaxArchiveEntries] archive entries.
	ErrTooLarge = errors.New("fvtt: export is too large")
)

// Limits on what one upload may expand to. A zip is read lazily, so these
// bound the bytes actually inflated, not the archive's declared size.
const (
	// MaxExpandedBytes caps the total bytes read out of archives and databases.
	MaxExpandedBytes int64 = 384 << 20
	// MaxArchiveEntries caps the entries of one zip.
	MaxArchiveEntries = 100_000
	// MaxDocumentBytes caps one JSON or YAML document file.
	MaxDocumentBytes int64 = 32 << 20
	// MaxAssetBytes caps one asset returned by [World.Asset].
	MaxAssetBytes int64 = 32 << 20
)

// File is one uploaded file.
type File struct {
	Name string
	Data []byte
}

// World is everything read from an upload.
type World struct {
	// Title is world.json's title, else the name of the single Adventure
	// document, else empty.
	Title string
	// System is the game system id ("dnd5e", "pf2e"): world.json's, else the
	// most common _stats.systemId among the documents, else empty.
	System string
	// CoreVersion is world.json's coreVersion, else the highest
	// _stats.coreVersion seen, else empty.
	CoreVersion string

	Journals []Journal
	Actors   []Actor
	Scenes   []Scene
	// Folders is keyed by folder id.
	Folders map[string]Folder

	// IgnoredFiles counts uploaded or archived document-like files (.json,
	// .yml, .yaml, .db) that were not a recognized Foundry document.
	IgnoredFiles int

	assets assetIndex
}

// assetIndex is the reader's private lookup from a normalized asset path to
// its bytes; the reader that fills it defines it.
type assetIndex interface {
	lookup(src string) ([]byte, bool)
}

// Asset returns the bytes of an asset a document refers to by its src (a path
// relative to Foundry's Data directory, possibly percent-encoded, possibly with
// a query string), resolved against the files of the upload. It never fetches:
// an absolute http(s) URL, a path that matches no uploaded file, an ambiguous
// match and an asset over [MaxAssetBytes] all report false.
func (w *World) Asset(src string) ([]byte, bool) {
	if w == nil || w.assets == nil {
		return nil, false
	}
	return w.assets.lookup(src)
}

// Ownership is a document's ownership map.
type Ownership struct {
	// Known is false when the export carried no ownership at all (a v11
	// right-click export strips it), in which case Default is meaningless.
	Known bool
	// Default is the level every user has unless listed in Users.
	Default int
	// Users maps a Foundry user id to its level.
	Users map[string]int
}

// Folder is a sidebar folder.
type Folder struct {
	ID   string
	Name string
	// Type is the document type the folder organizes: "JournalEntry", "Actor",
	// "Scene", ...
	Type string
	// Parent is the parent folder id, or empty.
	Parent string
}

// Journal is a JournalEntry. A pre-v10 entry (top-level content and img) is
// normalized to one text page and, when it had an image, one image page.
type Journal struct {
	// ID is the document id: _id, else the id inside _stats.exportSource.uuid,
	// else the id in an "fvtt-JournalEntry-<slug>-<id>.json" filename, else a
	// reader-synthesized value unique within the World.
	ID        string
	Name      string
	Folder    string
	Ownership Ownership
	// Pages are sorted by Sort, ties by original order.
	Pages []Page
	// CompendiumSource is _stats.compendiumSource or flags.core.sourceId when
	// it names a compendium ("Compendium...."), else empty.
	CompendiumSource string
}

// Page is a JournalEntryPage.
type Page struct {
	ID   string
	Name string
	// Type is "text", "image", "pdf", "video" or a system-defined type. A
	// system-defined page that carries text.content is still usable as text.
	Type string
	// HTML is text.content; Markdown is text.markdown when text.format is 2
	// and it is non-empty (then prefer it over HTML).
	HTML     string
	Markdown string
	// ShowTitle is title.show (default true).
	ShowTitle bool
	// Src is the image/pdf/video source; Caption is image.caption.
	Src     string
	Caption string
	// Ownership may be Default == OwnershipInherit, meaning the Journal's.
	Ownership Ownership
	Sort      float64
}

// Actor is an Actor document.
type Actor struct {
	ID   string
	Name string
	// Type is the system-defined actor type ("character", "npc", "vehicle"...).
	Type      string
	Folder    string
	Ownership Ownership
	// System is the system-specific data object ("system", or "data" before
	// v10), decoded generically.
	System map[string]any
	// TokenName is prototypeToken.name (token.name before v10).
	TokenName        string
	CompendiumSource string
}

// Scene is a Scene document.
type Scene struct {
	ID        string
	Name      string
	Folder    string
	Ownership Ownership
	// Width and Height are the scene rectangle in pixels.
	Width  int
	Height int
	// Padding is the canvas padding fraction (0..0.5).
	Padding float64
	// GridType is CONST.GRID_TYPES: 0 gridless, 1 square, 2..5 hexagonal.
	GridType int
	// GridSize is the grid size in pixels (grid.size, or the pre-v10 numeric
	// grid); 0 when absent.
	GridSize int
	// OffsetX and OffsetY shift the scene rectangle against the padding:
	// background.offsetX/Y through v13, shiftX/Y from v14 (and pre-v10).
	OffsetX float64
	OffsetY float64
	// Transformed reports a background that does not simply fill the scene
	// rectangle (scale other than 1, a rotation, or a fit other than "fill"),
	// so note positions cannot be mapped onto the image exactly.
	Transformed bool
	// Journal and JournalPage are the scene's linked JournalEntry and page ids.
	Journal     string
	JournalPage string
	// Levels holds one entry per background image, initial level first. v10
	// to v13 scenes (background.src) and pre-v10 scenes (img) yield exactly one
	// Level with an empty ID; a scene with no background image yields none.
	Levels []Level
	Notes  []Note
}

// Level is one background image of a scene (v14 scene levels).
type Level struct {
	ID   string
	Name string
	// Src is the background image source, as [World.Asset] takes it.
	Src string
}

// Note is a map pin.
type Note struct {
	ID string
	// EntryID and PageID link a JournalEntry and optionally one of its pages;
	// both empty for a free-text note.
	EntryID string
	PageID  string
	// Text is the label that overrides the linked entry's name.
	Text string
	// X and Y are canvas pixels (the canvas includes the padding).
	X float64
	Y float64
}

// Read parses an upload. Each file is, by content, one of: a JSON or YAML
// Foundry document (JournalEntry, Actor, Scene, Folder or Adventure — an
// Adventure contributes its embedded documents); or a zip holding any mix of
// such documents, a world folder (world.json with data/<collection> LevelDB
// directories, or data/<collection>.db NeDB files) and the asset files the
// documents refer to.
func Read(files []File) (*World, error) {
	_ = leveldb.Open
	return nil, ErrNoDocuments
}

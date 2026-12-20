// Package fvtt reads Foundry VTT exports — single documents, Adventure
// documents, unpacked compendium trees (the JSON files `fvtt package unpack`
// writes, wherever they lie) and whole world folders — into one
// version-neutral model. A world's own compendium databases under packs/ are
// not read. It knows Foundry's formats (v9 to v14) and nothing about
// Glyphoxa.
//
// YAML is not read: a file named *.yml or *.yaml, which only `fvtt package
// unpack --yaml` writes, is passed over unopened and counted in
// [World.YAMLFiles].
package fvtt

import (
	"context"
	"errors"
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
	// ErrTooLarge means the upload is more than one Read will take on: it
	// inflates past [MaxExpandedBytes], holds more than [MaxArchiveEntries]
	// files, carries a world database larger than a database is allowed to
	// be or with more than [MaxDatabaseEntries] entries, or its documents
	// decode to more than the model may hold. It is also what refuses a NeDB
	// line longer than [MaxDocumentBytes] (the line may be the one that
	// hides or deletes a document, so it cannot be passed over), a zip in
	// which two entries share compressed bytes, and a zip that takes more
	// than four times its size in compressed bytes to read.
	ErrTooLarge = errors.New("fvtt: export is too large")
)

// Limits on one upload. They are sized together so that reading any upload,
// however hostile, holds a bounded amount of memory: see the unexported
// limits in read.go for the caps that have no constant here (the size of the
// decoded model, a world database, the archive's directory)
// and for how they add up.
const (
	// MaxExpandedBytes caps the bytes [Read] inflates out of archives and
	// parses out of documents and databases, added up over the whole upload.
	// A zip is read lazily and entry by entry, so this bounds the work done,
	// not what is held at once. A NeDB collection file inside a zip is
	// streamed twice and counts twice. Every item of a database counts for
	// at least 128 bytes: a line of a NeDB file, each time it is streamed,
	// and a record, a block or an entry of a LevelDB manifest, log or
	// table. Assets are not
	// counted here: [World.Asset] has an allowance of its own.
	MaxExpandedBytes int64 = 256 << 20
	// MaxArchiveEntries caps the files of one upload: the entries of all its
	// zips together plus its loose files. It is counted before an archive is
	// opened, from the central directory signatures in its bytes, so a zip
	// stored uncompressed inside another counts with it.
	MaxArchiveEntries = 20_000
	// MaxDocumentBytes caps one JSON document: a file, a line of a NeDB
	// collection or a value of a LevelDB one. A larger file is skipped and
	// counted in [World.IgnoredFiles]; a larger line or value fails the Read
	// with [ErrTooLarge].
	MaxDocumentBytes int64 = 16 << 20
	// MaxDatabaseEntries caps the entries of one LevelDB directory: those of
	// its write-ahead logs plus those of its tables, every stored version of
	// a key and every deletion marker counted. A directory with more fails
	// the Read with [ErrTooLarge] before it is opened.
	MaxDatabaseEntries = 200_000
	// MaxAssetBytes caps one asset returned by [World.Asset].
	MaxAssetBytes int64 = 32 << 20
)

// File is one uploaded file.
type File struct {
	Name string
	Data []byte
}

// World is everything read from an upload.
//
// These rules hold for every document in it, whatever format it was read
// from.
//
// Ids are exact. An id, and every reference to one, is the string its source
// held, byte for byte: never trimmed, case-folded or Unicode-normalized, so
// "Abc", "abc" and "abc " are three documents, as they are to Foundry. An id
// or reference that cannot be handed on that way counts as absent: one
// longer than 1024 bytes, and one that holds U+FFFD or bytes that are not
// UTF-8 (a lone surrogate spelled in JSON, which Go cannot represent, or raw
// bytes in a LevelDB key). A document then gets a synthesized id, a folder
// is dropped, and a Note whose link is such a string is dropped rather than
// read as a free-text one. Synthesized and stand-in ids are never ids that
// another document of the upload (for a stand-in: of the same parent) really
// has.
//
// A one-line field — a name, a label, a type — is cut to 1024 bytes. Text (a
// page's HTML or Markdown, an actor's System) is never cut by the reader.
//
// An id contributes once, and what is kept is at least as private as every
// copy. Of several journals, actors or scenes with one id — in one file or
// across the files of an upload — the first read is kept; of several pages,
// notes or levels with one _id in one parent, the first listed. The rest are
// dropped, but not what they say about visibility:
//
//   - The kept document's Ownership is the most restrictive reading of all
//     copies'. Copies with identical ownership keep it; otherwise the result
//     is {Known: true, Default: L} without Users, L being the lowest level
//     any copy gives anyone, by default or by name. A copy without ownership
//     counts as OwnershipNone there (so Known stays false only when no copy
//     has ownership), and so does OwnershipInherit on a document that has no
//     parent.
//   - For pages, a copy that inherits (OwnershipInherit, or no ownership)
//     counts as the lowest level of the journal it was listed in. Pages that
//     all inherit wholly are left inheriting; as soon as one copy has levels
//     of its own, the kept page becomes explicit at the lowest. When a
//     journal is read twice, each page of the kept one is merged with the
//     page of the same id in the other copy, each measured against its own
//     journal.
//   - A Note has no ownership; its visibility follows its link. A note id
//     that is listed with two different links (EntryID, PageID) — within one
//     scene, or by two copies of a scene — yields no Note at all.
//
// The lines of one NeDB file are a document's history, not copies: the last
// line for an id is the document, as in Foundry, and earlier ones are not
// merged in.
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

	// IgnoredFiles counts what the upload held, or may have held, that is
	// not in the World: when it is zero, every document Foundry would have
	// loaded from these files was read, as far as the reader can tell (see
	// below for what it cannot). It adds up:
	//
	//   - an uploaded or archived file with a document extension (.json,
	//     .db), or any upload whose content opens like JSON, that is
	//     unparseable, over its size limit or not a Foundry document this
	//     package reads;
	//   - a world database directory that did not open, and a NeDB
	//     collection file without one readable document;
	//   - an upload that opens like a zip and cannot be read as one;
	//   - an archive that is not opened: any upload or archive entry named
	//     like one (.zip, .7z, .rar, .tar, .gz, .tgz, .bz2, .xz, .zst) that
	//     was not itself read as a zip, and an entry stored uncompressed
	//     whose bytes open like a zip;
	//   - a file of a LevelDB database (CURRENT, MANIFEST-n, n.ldb, n.sst,
	//     n.log) that lies in no database directory: uploaded by itself, at
	//     the root of an archive, or in a directory without CURRENT;
	//   - an archive entry with the name of an earlier one, when it is a
	//     document file or a database file (the first entry is the one
	//     read);
	//   - every YAML file (see YAMLFiles);
	//   - every dropped document (see DroppedDocuments).
	//
	// A page or note a LevelDB document lists that is not stored is not
	// counted: Foundry has nothing to show for it either.
	//
	// So the unit is "things left out", mostly files; subtract YAMLFiles and
	// DroppedDocuments for the files alone. Package manifests (world.json,
	// module.json, system.json, package.json) are never counted.
	//
	// Not counted, because the reader passes them over by design or cannot
	// tell them from files that are no documents: the databases of
	// collections this package does not read (items, tables, macros...);
	// everything under packs/ but loose JSON; a NeDB file left behind next
	// to the LevelDB directory that replaced it; a file whose name is not
	// one Foundry gives a collection (journal-old.db, journal.bak/, x.jsonc,
	// x.json.bak); the unfinished last line of a NeDB file, which Foundry
	// drops too; text and other files, which are assets.
	IgnoredFiles int
	// DroppedDocuments counts the documents inside a database that was read
	// which were not read themselves. Each is counted in IgnoredFiles too.
	// They are:
	//
	//   - a line of a NeDB file that is not a JSON object (except the last line of the file: an
	//     interrupted write leaves that, and Foundry drops it as well), or
	//     whose _id cannot be handed on exactly (see the rules on ids
	//     above);
	//   - a value under a primary key of a LevelDB collection ("!journal!",
	//     "!actors!", "!scenes!", "!folders!") that is not a JSON object;
	//   - an embedded document (a page, a note, a level) stored under an
	//     existing LevelDB document whose value is not a JSON object;
	//   - a LevelDB journal or scene whose id holds a byte up to '.' (never
	//     in an id Foundry makes): its embedded documents cannot be told
	//     from another document's with certainty, so it is read and counted
	//     as possibly incomplete.
	//
	// The count is a number of occurrences, not of distinct documents, and
	// an upload can make it as large as it likes.
	DroppedDocuments int
	// YAMLFiles counts the files named *.yml or *.yaml, in any case, among
	// the uploads and inside their archives, wherever they lie (macOS's
	// bookkeeping files aside, and the entries of an archive that could not
	// be opened). YAML is not read:
	// such a file is never opened, whatever it holds, and is an ignored
	// file, so each one is counted in IgnoredFiles too. The count is there
	// so that a caller can say why: the Foundry CLI writes YAML only when
	// asked to (`fvtt package unpack --yaml`), and the same compendium
	// unpacked without the flag is JSON, which is read. An upload of nothing
	// but YAML fails with [ErrNoDocuments] and has no World to carry the
	// count.
	YAMLFiles int

	// LegacyDBUnverified counts NeDB collection files (*.db) read with at least
	// one document when the request carried no valid world.json manifest, so
	// they could not be checked against a core version and may predate a v11
	// migration to LevelDB.
	LegacyDBUnverified int

	assets assetIndex
}

// AssetStatus reports the outcome of [World.LookupAsset].
type AssetStatus uint8

const (
	// AssetFound means the asset bytes were returned.
	AssetFound AssetStatus = iota
	// AssetMissing means no matching asset was found (or it was ambiguous,
	// unreadable, or outside Foundry's Data directory).
	AssetMissing
	// AssetAllowanceExhausted means matching or reading the asset stopped
	// because the asset scan allowance or the archive's compressed-byte read
	// allowance ran out.
	AssetAllowanceExhausted
)

// assetIndex is the reader's private lookup from a normalized asset path to
// its bytes; the reader that fills it defines it.
type assetIndex interface {
	lookupStatus(src string) ([]byte, AssetStatus)
}

// Asset returns the bytes of an asset a document refers to by its src (a path
// relative to Foundry's Data directory, possibly percent-encoded, possibly with
// a query string), resolved against the files of the upload. It never fetches:
// an absolute http(s) URL, a path that matches no uploaded file, an ambiguous
// match and an asset over [MaxAssetBytes] all report false.
//
// The returned bytes are shared and must not be modified. Assets inside a zip
// are inflated on demand and not kept, except the one asked for last, so
// asking for the same src twice in a row is free while alternating between
// srcs inflates each time. The World inflates 256 MiB in total over its
// lifetime; past that, an asset that would have to be inflated again reports
// false. Ask for each src once.
//
// An asset inside a zip is also inflated under the context its World was
// read with ([ReadContext]) and under the zip's allowance of compressed
// bytes (four times its size, shared with the Read): once that context has
// ended or the allowance is spent, such an asset reports false. A World must
// be used while the context it was read under is alive.
func (w *World) Asset(src string) ([]byte, bool) {
	data, status := w.LookupAsset(src)
	return data, status == AssetFound
}

// LookupAsset is like [World.Asset] and additionally distinguishes an asset
// that could not be matched or read because the scan or zip read allowance ran
// out ([AssetAllowanceExhausted]) from one that is missing ([AssetMissing]).
func (w *World) LookupAsset(src string) ([]byte, AssetStatus) {
	if w == nil || w.assets == nil {
		return nil, AssetMissing
	}
	return w.assets.lookupStatus(src)
}

// Ownership is a document's ownership map. When the upload held several
// copies of the document it is the most restrictive reading of all of them
// (see [World]), not necessarily the map any one copy carried.
type Ownership struct {
	// Known is false when the export carried no ownership at all (a v11
	// right-click export strips it), in which case Default is meaningless.
	Known bool
	// Default is the level every user has unless listed in Users.
	Default int
	// Users maps a Foundry user id to its level.
	//
	// Every level here and in Default is one of the five constants above. A
	// level the export did not spell as one of them (1.5, 99, "owner") is
	// OwnershipNone: what cannot be read is never read as more.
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
	// ID is the document id: _id, else the id in _key ("!journal!<id>", which
	// an unpacked compendium document carries), else the id inside
	// _stats.exportSource.uuid, else the id in an
	// "fvtt-JournalEntry-<slug>-<id>.json" filename, else a
	// reader-synthesized value unique within the World.
	ID        string
	Name      string
	Folder    string
	Ownership Ownership
	// Pages are sorted by Sort, ties by original order. Their IDs are unique
	// within the Journal.
	Pages []Page
	// CompendiumSource is _stats.compendiumSource or flags.core.sourceId when
	// it names a compendium ("Compendium...."), else empty.
	CompendiumSource string
}

// Page is a JournalEntryPage.
type Page struct {
	// ID is _id (for a page of a LevelDB world that stores none, the id in
	// its key), else a positional stand-in ("page-3", or "page-3-2" when
	// another page of the journal really has the id "page-3").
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
	// Ownership may be Default == OwnershipInherit, meaning the Journal's; a
	// page without ownership (Known false) inherits too.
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
	// System is the part of the system-specific data object ("system", or
	// "data" before v10) that can hold a biography or a short fact about the
	// actor: its members details, biography, description, notes and bio,
	// decoded generically (JSON's Go types, whatever the source). Every other
	// member — attributes, resources, items — is not decoded. A kept member
	// that is implausibly large (thousands of values, or nested deeper than
	// 64 levels) is nil; System is nil when none of the five is present.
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
	// Non-empty IDs are unique within the Scene.
	Levels []Level
	// Notes have IDs unique within the Scene. A note id that the upload
	// lists with two different links is left out (see [World]).
	Notes []Note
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

// Read parses an upload. Each file is, by content, one of: a JSON Foundry
// document (JournalEntry, Actor, Scene, Folder or Adventure — an Adventure
// contributes its embedded documents), or a JSON array of them; a NeDB
// collection file (journal.db, actors.db, scenes.db, folders.db); or a zip
// holding any mix of such documents, a world folder (world.json with
// data/<collection> LevelDB directories, or data/<collection>.db NeDB files)
// and the asset files the documents refer to. A file named *.yml or *.yaml
// is none of these whatever it holds: YAML is not read (see
// [World.YAMLFiles]).
//
// The error is [ErrNoDocuments] or [ErrTooLarge]; anything else that is wrong
// with a file makes that file ignored, not the upload fail.
//
// Read cannot be stopped; [ReadContext] can.
func Read(files []File) (*World, error) {
	return ReadContext(context.Background(), files)
}

// ReadContext is [Read] under a context. It consults ctx between the files
// of the upload, the entries of an archive and the documents, lines and keys
// of a database, and inside every step that can take long, so that it
// returns within some tens of milliseconds of ctx ending. Its error then
// wraps ctx.Err(): errors.Is finds [context.DeadlineExceeded] or
// [context.Canceled] in it. A Read that ended that way has no World.
func ReadContext(ctx context.Context, files []File) (*World, error) {
	return readWithContext(ctx, files, defaultLimits())
}

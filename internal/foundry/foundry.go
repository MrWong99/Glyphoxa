// Package foundry converts a Foundry VTT export into a Campaign Bundle
// (ADR-0053, #289): journal entries and actors become Knowledge Graph entries,
// scenes become Maps with Pins. It emits a bundle and never touches the
// database, so everything the bundle importer guarantees — fresh ids, one
// transaction, tenant scoping — holds for a Foundry import unchanged.
package foundry

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
	"github.com/MrWong99/Glyphoxa/internal/foundry/htmlmd"
)

// MaxUploadBytes caps a Foundry upload request. It sits well below the
// Campaign Bundle cap because the conversion holds four things in memory at
// once — the upload, what the reader unpacked from it, the asset it inflated
// last and the bundle with its images — and all of them together have to fit
// the web process beside everything else it does (the converter's memory test
// pins the sum). A world too big for it is uploaded without its largest
// images, or as exported documents.
const MaxUploadBytes int64 = 64 << 20

// UploadField is the multipart field name of the uploaded file(s).
const UploadField = "export"

// Visibility is how Foundry's ownership becomes Glyphoxa's GM-private flag.
type Visibility string

const (
	// VisibilityFoundry keeps Foundry's: what players could not read in Foundry
	// is GM-private in Glyphoxa (hidden from NPCs and guests).
	VisibilityFoundry Visibility = "foundry"
	// VisibilityOpen imports every entry as known to NPCs; only unrevealed
	// secret blocks and GM-only notes stay private.
	VisibilityOpen Visibility = "open"
)

// Options tunes a conversion.
type Options struct {
	// Visibility defaults to [VisibilityFoundry].
	Visibility Visibility
	// FallbackName names the campaign when the export carries no world title:
	// typically the uploaded file's name without its extension.
	FallbackName string
}

const (
	// maxNodes bounds the entries of one import. Every entry is embedded after
	// the import, so a compendium-sized upload would bury the embedding backlog
	// of the whole deployment; it is refused rather than cut, because which
	// 2000 of 9000 entries to keep is not the converter's call.
	maxNodes = 2000
	// maxMaps bounds the Maps of one import. Scenes past it are dropped, the
	// ones carrying Pins last.
	maxMaps = 200
	// maxImageLookups bounds how many distinct image sources one conversion
	// asks the upload for. A Map has one image, so no honest world needs more
	// than a few per Map; the bound is for a crafted one with a hundred
	// thousand scenes that each name a different file.
	maxImageLookups = 20 * maxMaps
	// maxTextBytes bounds the text of one import: every entry's name, body,
	// notes and tags, every Map's name and every Pin's label together. The
	// bundle is held in memory beside the upload, then encoded and stored, and
	// every entry is embedded; a source text can come out many times its own
	// size (a thirty-byte link shows its target's name), so the sizes the
	// reader bounds do not bound this. Sixteen megabytes is two and a half
	// million words. A world past it is refused, like one with too many
	// entries: which half to keep is not the converter's call.
	maxTextBytes = 16 << 20
	// maxWork bounds the work of converting text in one import, in the units
	// the HTML converter counts its own work in ([htmlmd.Result.Work]): one
	// for a byte read or written, more for a tag, a link or a pass over a
	// line of marker characters, and a fixed part for every text however
	// short, so that a hundred thousand one-line pages are charged too. The
	// conversion holds the process-wide import slot, and what a text costs
	// is not a function of its size: counted in source bytes, as it once
	// was, a 148 KB upload of marker characters was let through and took two
	// minutes.
	//
	// Folders are charged in the same units (see folderWork).
	//
	// A unit took between 0.2 and 10.5 ns where the converter measured it
	// (tags deep inside other elements are the dearest; prose is 5.5). The
	// HTML converter measures its own dearest at 14.5 to 16.7 and tests that
	// none costs more than 24 ([htmlmd.WorkBase] and its neighbours say what
	// is counted; an attribute counts for sixteen since it was found to cost
	// thirty uncounted). So this many are five and a half seconds at the
	// dearest the converter measured, nine at the HTML converter's dearest,
	// and thirteen at the bound it tests — which no upload reaches, because
	// the dearest units are text that is few units to the byte, and the
	// reader hands on 24 MiB of text at most. What fills the budget is dense
	// markup at ten units to the byte and more, at under eleven ns each. The
	// slowest upload found that stays inside the budget took three and a
	// half seconds, and the reader's own slowest under one more (the attacks
	// in the tests): together well inside the ten seconds one import is
	// meant to hold the slot at most, and the twenty after which it is
	// stopped whatever it is doing (convertTimeout). Prose is three units to the byte, so the most text the reader
	// hands on, all of it converted twice, is 150 million: no world a person
	// wrote comes near the budget. What does is markup or marker characters
	// by the megabyte, twice over.
	maxWork = 512 << 20

	defaultCampaignName = "Foundry import"
	campaignLanguage    = "en"

	codeEmpty          = "foundry_empty"
	codeBadOption      = "foundry_bad_option"
	codeTooManyEntries = "foundry_too_many_entries"
	codeTooMuchText    = "foundry_too_much_text"
	// codeOwnershipMissing is the notice that counts the documents which
	// came in GM-private only because their export said nothing about who
	// may see them; see unowned.
	codeOwnershipMissing = "foundry_ownership_missing"
	// codeOnlyYAML is the refusal of an upload with nothing in it to import
	// and YAML files among what it does hold: see onlyYAML. codeYAMLSkipped
	// is the notice that counts the YAML files of an upload that was
	// imported without them.
	codeOnlyYAML    = "foundry_only_yaml"
	codeYAMLSkipped = "foundry_yaml_skipped"
	// codeDocumentsDropped is the notice that counts the documents inside a
	// database that was read which could not be read themselves
	// ([fvtt.World.DroppedDocuments]): a line or a value that is damaged or
	// over the size one document may have. They are not files, and their
	// number is the upload's to choose, so they have a count of their own
	// beside the files that were ignored.
	codeDocumentsDropped = "foundry_documents_dropped"
	// codeNotesPrivate is the notice that counts the Pins of Maps players
	// may see which came in GM-private because the journal, or the page of
	// it, that their Note names is not in the import; see place.
	codeNotesPrivate = "foundry_notes_private"
	// codeLegacyDBUnverified counts NeDB collection files read without a
	// world.json manifest, so they could not be checked for a v11 migration.
	codeLegacyDBUnverified = "foundry_legacy_db_unverified"
)

// Convert maps a read Foundry world onto a Campaign Bundle.
//
// The bundle carries no Agents and no Characters: an NPC without a voice logs
// an error at every session start and a Character needs a Discord id, so both
// are the GM's to add afterwards. The same world always converts to the same
// bundle, byte for byte. A world too big to import — more entries or more text
// than one import takes — or one with nothing in it to import, is a
// [*bundle.UploadError].
//
// What Foundry kept from the players stays GM-only in every form it could
// leave by: an unrevealed secret block, a page or a biography field players
// may not read becomes a GM-private Aspect, never body text; a link found
// only in such text connects nothing, unless the entry it stands in is
// GM-private as a whole; and an unlabelled link shows its target's name in
// player-visible text only when that target is imported and not GM-private.
func Convert(w *fvtt.World, opts Options) (*bundle.Bundle, []bundle.Notice, error) {
	if w == nil {
		return nil, nil, emptyError()
	}
	var open bool
	switch opts.Visibility {
	case "", VisibilityFoundry:
	case VisibilityOpen:
		open = true
	default:
		return nil, nil, &bundle.UploadError{Code: codeBadOption, Message: "unknown visibility option"}
	}

	b, notices, _, err := convert(context.Background(), w, open, opts.FallbackName, defaultLimits())
	return b, notices, err
}

// limits are the caps of one conversion; tests shrink them.
type limits struct {
	nodes        int
	maps         int
	imageBytes   int64
	imageLookups int
	// textBytes is the text the bundle may carry, work what converting text
	// may cost; see maxTextBytes and maxWork.
	textBytes int64
	work      int64
	// entryLinks and edges: see maxEntryLinks and maxEdges.
	entryLinks int
	edges      int
}

func defaultLimits() limits {
	return limits{
		nodes: maxNodes, maps: maxMaps, imageBytes: maxImageBytes, imageLookups: maxImageLookups,
		textBytes: maxTextBytes, work: maxWork,
		entryLinks: maxEntryLinks, edges: maxEdges,
	}
}

// convert runs one conversion. The order of its steps is what keeps secrets
// secret and the work bounded:
//
//  1. survey: every journal's and actor's text is converted, once, into a
//     draft of its entry. That tells which documents have text of their own.
//     Only a document that is imported, and not GM-private, may have its name
//     shown in a text players can read, and that has to be known for every
//     document before any such text is final.
//  2. planScenes: which scenes become Maps, with which Pins and images. It
//     comes before the entries because a journal without text is imported
//     only for a Map that is really kept, and it applies the Map cap before it
//     asks for a single image.
//  3. the entry cap, before any work is done per entry.
//  4. the entries, from their drafts: only the player-visible text of a
//     draft that showed a name it must not show is converted a second time.
//     Then the Maps.
//
// Everything stops at the first budget that runs out (fail), and the
// conversion is refused; and everything stops when ctx is done, which every
// loop over the upload's documents, pages and entries asks (stopped). A step
// that stopped early leaves its work half done, so what it built must never
// be handed on: stopped remembers that it said yes, and the one place that
// decides between a bundle and an error (below, after the last step that
// asks) asks it too. Nothing after that place looks at the context, so a
// conversion ends in an error and no bundle, or in the whole bundle.
//
// stats reports how much work it did, for the tests that bound it.
func convert(ctx context.Context, w *fvtt.World, open bool, fallbackName string, lim limits) (*bundle.Bundle, []bundle.Notice, stats, error) {
	c := newConverter(w, open)
	c.ctx, c.lim = ctx, lim
	c.survey()
	scenes := c.planScenes()
	if n := c.entryCount(scenes); n > lim.nodes && !c.stopped() {
		// Known before a single entry is built: the cap refuses the upload
		// without the work of the entries it will not import.
		c.fail(tooManyEntries(n, lim.nodes))
	}
	c.markShown(scenes)
	c.convertJournals()
	c.convertActors()
	maps := c.emitMaps(scenes)
	// The Edges are made here and not where the bundle is put together: their
	// loop asks the context like every other, and has to be over before the
	// question below is settled. (It once ran after it, and a deadline that
	// fell inside it gave a bundle without its Edges and no error.)
	edges := c.edges()
	c.stats.collections = c.pace.forced
	c.stats.work = c.work
	// Checked once, here: every loop above stops early once the request is
	// gone or a budget ran out, and what they built by then is thrown away.
	if c.stopped() {
		if c.halt != nil {
			return nil, nil, c.stats, c.halt
		}
		return nil, nil, c.stats, c.err
	}

	if len(c.docs) > lim.nodes {
		return nil, nil, c.stats, tooManyEntries(len(c.docs), lim.nodes)
	}
	if len(c.docs) == 0 && len(maps) == 0 {
		return nil, nil, c.stats, emptyError()
	}

	name := cleanLine(w.Title, maxCampaignNameRunes)
	if name == "" {
		name = cleanLine(fallbackName, maxCampaignNameRunes)
	}
	if name == "" {
		name = defaultCampaignName
	}
	nodes := make([]bundle.Node, len(c.docs))
	for i, d := range c.docs {
		nodes[i] = d.node
	}
	// Counted on what is handed on, whatever the steps above let through.
	c.stats.textBytes = textBytes(name, nodes, maps)
	if c.stats.textBytes > lim.textBytes {
		return nil, nil, c.stats, tooMuchText()
	}
	b := &bundle.Bundle{
		FormatVersion: bundle.FormatVersion,
		Campaign: bundle.Campaign{
			Name:     name,
			System:   cleanLine(w.System, maxCampaignSystemRunes),
			Language: campaignLanguage,
			Nodes:    nodes,
			Edges:    edges,
			Maps:     maps,
		},
	}
	// The reader counts a YAML file and a dropped document among the ignored
	// files as well; here each is told apart: the GM can do something about
	// a YAML file, and a dropped document is no file.
	c.n.yamlSkipped = w.YAMLFiles
	c.n.documentsDropped = w.DroppedDocuments
	c.n.legacyDBUnverified = w.LegacyDBUnverified
	c.n.filesIgnored = max(w.IgnoredFiles-w.YAMLFiles-w.DroppedDocuments, 0)
	return b, c.n.notices(), c.stats, nil
}

// stats counts the expensive steps of one conversion.
type stats struct {
	// imageLookups is how often the upload was asked for an asset.
	imageLookups int
	// conversions is how many rich texts went through the HTML converter.
	conversions int
	// links is how many link targets the drafts kept.
	links int
	// collections is how often the conversion asked for a garbage collection.
	collections int
	// work is what converting text cost, every conversion counted, in the
	// units of maxWork; textBytes is the text of the bundle.
	work      int64
	textBytes int64
}

func tooManyEntries(have, most int) *bundle.UploadError {
	return &bundle.UploadError{
		Code: codeTooManyEntries,
		Message: fmt.Sprintf("the export holds %d entries; one import takes at most %d — export fewer folders at a time",
			have, most),
	}
}

func tooMuchText() *bundle.UploadError {
	return &bundle.UploadError{
		Code: codeTooMuchText,
		Message: fmt.Sprintf("the export holds more text than one import takes (%d MiB) — export fewer folders at a time",
			maxTextBytes>>20),
	}
}

// textBytes is the text a bundle carries: what maxTextBytes bounds.
func textBytes(campaign string, nodes []bundle.Node, maps []bundle.Map) int64 {
	n := int64(len(campaign))
	for i := range nodes {
		n += nodeBytes(&nodes[i])
	}
	for i := range maps {
		n += int64(len(maps[i].Name))
		for _, p := range maps[i].Pins {
			n += int64(len(p.LabelOverride))
		}
	}
	return n
}

func nodeBytes(node *bundle.Node) int64 {
	n := int64(len(node.Name) + len(node.Body))
	for _, a := range node.Aspects {
		n += int64(len(a.Key) + len(a.Value))
	}
	for _, tag := range node.Tags {
		n += int64(len(tag))
	}
	return n
}

func emptyError() *bundle.UploadError {
	return &bundle.UploadError{
		Code:    codeEmpty,
		Message: "no Foundry journal entries, actors with a biography or scenes were found in the upload",
	}
}

// convertTimeout is how long one upload may take from the moment it is handed
// over, reading and converting together: the call is back no later than half
// a second after it, whatever the upload holds.
//
// It is the bound on what an upload costs in CPU. The budgets above, and the
// reader's, charge the work that is known to cost, and six reviews in a row
// each found a path they did not charge (the last: database lines that are no
// documents, thirty-three seconds of them in an upload of 130 KB). So the
// contract does not rest on the budgets being complete: a path nobody has
// charged yet is cut off here. That holds as long as nothing runs for long
// without asking the context, which is what the reader's and the converter's
// loops are held to (every loop over the upload's documents, pages, lines and
// entries asks; the longest stretches that do not are one asset inflated and
// one text converted, tens of milliseconds each) and what
// TestDeadlineBackstop measures: over every attack in the tests at its real
// size, each given less and less time down to a millisecond, the latest
// return of some 640 that were stopped was 31 ms after its time.
//
// What a conversion takes, on one core of the machine the tests were written
// on: the one real world at hand, 76 MiB zipped, 35 ms; the slowest upload
// the budgets let through, four seconds (the dearest markup the work budget
// takes beside the slowest database the reader does). Twenty seconds leaves
// that upload room on a machine five times slower or as busy, and is still
// short enough for a request to wait out: the conversion holds the
// process-wide import slot, and a GM whose import was stopped is told so
// (codeTooSlow) while they still remember what they uploaded.
const convertTimeout = 20 * time.Second

const codeTooSlow = "foundry_too_slow"

// errTooSlow is the cause of a context that convertTimeout ended, which tells
// it from a request that went away or ran into a deadline of its own.
var errTooSlow = errors.New("foundry: the conversion took too long")

// stopError is the error of a conversion whose context is done: the refusal
// the GM is shown when the conversion ran out of its own time, and the
// context's error for a request that ended any other way.
func stopError(ctx context.Context, err error) error {
	if errors.Is(context.Cause(ctx), errTooSlow) {
		return &bundle.UploadError{
			Code:    codeTooSlow,
			Message: "converting the export took too long and was stopped — export fewer folders at a time",
		}
	}
	return fmt.Errorf("foundry: %w", err)
}

// ConvertUpload is the [bundle.Converter] for a Foundry upload: it reads the
// uploaded files with [fvtt.ReadContext] and runs [Convert]. The "visibility"
// option selects the [Visibility]. A request that goes away stops the reading
// or the conversion within some tens of milliseconds, so an abandoned upload
// does not hold the import slot; and no upload holds it for longer than
// twenty seconds (convertTimeout), reading and converting together, whatever
// it contains: one that is not converted by then is refused with the code
// "foundry_too_slow", a [*bundle.UploadError] like the other refusals, and
// the call is back within half a second of that.
//
// YAML is not read. Files named *.yml or *.yaml are passed over unopened and
// counted in the notice "foundry_yaml_skipped"; an upload in which nothing
// else was found to import is refused with the code "foundry_only_yaml".
// Documents of a database that could not be read are counted in the notice
// "foundry_documents_dropped", other files left out in
// "foundry_files_ignored".
func ConvertUpload(ctx context.Context, uploads []bundle.Upload, options map[string]string) (*bundle.Bundle, []bundle.Notice, error) {
	b, notices, _, err := convertUpload(ctx, uploads, options, convertTimeout)
	return b, notices, err
}

// convertUpload is ConvertUpload with the time it may take, and the count of
// what it did, for the tests.
func convertUpload(ctx context.Context, uploads []bundle.Upload, options map[string]string, timeout time.Duration) (*bundle.Bundle, []bundle.Notice, stats, error) {
	opts := Options{Visibility: Visibility(options["visibility"])}
	switch opts.Visibility {
	case "", VisibilityFoundry, VisibilityOpen:
	default:
		// Refused before the upload is unpacked: a typo should not cost a read.
		return nil, nil, stats{}, &bundle.UploadError{Code: codeBadOption, Message: "unknown visibility option"}
	}
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, errTooSlow)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, nil, stats{}, stopError(ctx, err)
	}
	files := make([]fvtt.File, len(uploads))
	for i, u := range uploads {
		files[i] = fvtt.File{Name: u.Filename, Data: u.Data}
	}
	if len(uploads) > 0 {
		opts.FallbackName = fileStem(uploads[0].Filename)
	}
	// The reader works under the same context as the conversion: the clock
	// started above covers both, and a request that goes away stops either.
	w, err := fvtt.ReadContext(ctx, files)
	switch stop := ctx.Err(); {
	case stop != nil:
		// Whatever the reader returned: it was stopped (its error wraps the
		// context's then), or the time ran out as it finished, and a request
		// that went away meanwhile should not go on to convert, and then
		// import, for nobody.
		return nil, nil, stats{}, stopError(ctx, stop)
	case errors.Is(err, fvtt.ErrNoDocuments):
		if n := yamlNames(uploads); n > 0 {
			return nil, nil, stats{}, onlyYAML(n)
		}
		return nil, nil, stats{}, &bundle.UploadError{
			Code:    codeEmpty,
			Message: "no Foundry journal entries, actors or scenes were found in the upload",
		}
	case errors.Is(err, fvtt.ErrTooLarge):
		return nil, nil, stats{}, fmt.Errorf("foundry: read upload: %w: %w", bundle.ErrTooLarge, err)
	case err != nil:
		return nil, nil, stats{}, fmt.Errorf("foundry: read upload: %w", err)
	}
	return convert(ctx, w, opts.Visibility == VisibilityOpen, opts.FallbackName, defaultLimits())
}

var _ bundle.Converter = ConvertUpload

// onlyYAML is the refusal of an upload in which the reader found no document
// and which holds n files named as YAML. YAML is not read (see
// [fvtt.World.YAMLFiles]), so those files are in all likelihood the documents
// the GM meant to import, unpacked with the one option that writes them so;
// "nothing was found" would send them looking for the wrong fault.
func onlyYAML(n int) *bundle.UploadError {
	return &bundle.UploadError{
		Code: codeOnlyYAML,
		Message: fmt.Sprintf("the upload holds no Foundry document that could be read, and %d YAML file(s), which are not read — "+
			"unpack the compendium again without the --yaml option (JSON is the Foundry CLI's default) and upload those files", n),
	}
}

// yamlNames counts the files of an upload that are named as YAML: the loose
// ones by their own names, those inside a zip by the names in its directory.
// The reader counts them too ([fvtt.World.YAMLFiles]), but an upload without a
// single document comes back from it as an error and no World, so for the
// refusal the converter has to look itself. It reads names and nothing else:
// no file is opened or inflated, and nothing is allocated, however many
// entries an archive lists.
func yamlNames(uploads []bundle.Upload) int {
	n := 0
	for _, u := range uploads {
		if bytes.HasPrefix(u.Data, []byte(zipLocalMagic)) {
			n += zipYAMLNames(u.Data)
		} else if isYAMLName([]byte(u.Filename)) {
			n++
		}
	}
	return n
}

// isYAMLName reports a path whose last element ends in .yml or .yaml, in any
// case, and is not one of the files macOS adds to an archive beside the real
// ones (the reader passes those over uncounted, too).
func isYAMLName(name []byte) bool {
	if i := bytes.LastIndexAny(name, `/\`); i >= 0 {
		const junk = "__macosx/"
		for k := 0; k+len(junk) <= i+1; k++ {
			if strings.EqualFold(string(name[k:k+len(junk)]), junk) {
				return false
			}
		}
		name = name[i+1:]
	}
	if bytes.HasPrefix(name, []byte("._")) {
		return false
	}
	for _, ext := range []string{".yml", ".yaml"} {
		if len(name) > len(ext) && strings.EqualFold(string(name[len(name)-len(ext):]), ext) {
			return true
		}
	}
	return false
}

const (
	zipLocalMagic = "PK\x03\x04"
	zipEndMagic   = "PK\x05\x06"
	zipEntryMagic = "PK\x01\x02"
	// zipEndBytes is the end record without its comment, zipEntryBytes one
	// directory entry without its name, extra field and comment.
	zipEndBytes   = 22
	zipEntryBytes = 46
)

// zipYAMLNames counts the entries of a zip's directory that are named as
// YAML. It walks the directory where the end record says it is and stops at
// the first thing that is not an entry: an archive it cannot follow (a zip64
// one, a damaged one) counts for nothing, and the refusal is then the plain
// one.
func zipYAMLNames(data []byte) int {
	tail := data[max(len(data)-(zipEndBytes+0xffff), 0):]
	end := bytes.LastIndex(tail, []byte(zipEndMagic))
	if end < 0 || len(tail)-end < zipEndBytes {
		return 0
	}
	end += len(data) - len(tail)
	size := int(binary.LittleEndian.Uint32(data[end+12:]))
	comment := int(binary.LittleEndian.Uint16(data[end+20:]))
	if size > end || end+zipEndBytes+comment > len(data) {
		return 0 // an archive cut short, which the reader does not open either
	}
	// The directory ends where the end record begins, whatever was put in
	// front of the archive.
	dir, n := data[end-size:end], 0
	for len(dir) >= zipEntryBytes && string(dir[:4]) == zipEntryMagic {
		name := int(binary.LittleEndian.Uint16(dir[28:]))
		next := zipEntryBytes + name + int(binary.LittleEndian.Uint16(dir[30:])) + int(binary.LittleEndian.Uint16(dir[32:]))
		if next > len(dir) {
			break
		}
		if isYAMLName(dir[zipEntryBytes : zipEntryBytes+name]) {
			n++
		}
		dir = dir[next:]
	}
	return n
}

// fileStem is a file name without its directory and extension. Backslashes
// count as separators: the name comes from the GM's machine.
func fileStem(name string) string {
	name = path.Base(strings.ReplaceAll(name, `\`, "/"))
	if name == "." || name == "/" {
		return ""
	}
	return strings.TrimSuffix(name, path.Ext(name))
}

// converter is the state of one conversion.
type converter struct {
	ctx  context.Context
	w    *fvtt.World
	open bool
	lim  limits

	// refs holds every ref key handed out, so no two entities share one.
	refs map[string]struct{}
	// docs are the entries in output order; byRef finds one by its ref key.
	docs  []*doc
	byRef map[string]*doc
	// journalRef and actorRef map a Foundry id of an IMPORTED document to its
	// ref key; journalByName and actorByName do the same for its folded name
	// (first in output order wins), for legacy links written by name.
	journalRef, actorRef       map[string]string
	journalByName, actorByName map[string]string
	// names maps "<Kind>.<id>" of every document in the world, imported or
	// not, to its name: what an unlabelled link shows to the GM.
	names map[string]string
	// shown holds the "<Kind>.<id>" of every document that is imported and
	// not GM-private: the only names an unlabelled link may show in a text
	// players and NPCs read. Glyphoxa withholds the name of a private entry
	// everywhere else, and a Foundry scene's name is the GM's own label.
	shown map[string]bool

	// sourceCut is set when a text of the document being converted was too
	// long to convert whole; the document then counts as truncated.
	sourceCut bool
	// targets are the documents a link can point at and become an Edge, with
	// the two indexes that find one; linkSeen and draftSeq tell a link the
	// draft has already (see keep).
	targets      []linkTarget
	targetByID   map[targetKey]int32
	targetByName map[targetKey]int32
	linkSeen     []int32
	draftSeq     int32
	// journals and actors are the drafts the survey made, by Foundry id.
	journals map[string]*draft
	actors   map[string]*draft
	// hiddenPages holds every page of every journal: true for the pages
	// players may not read inside a journal they may (see pageHidden),
	// whether or not they carry text, false for the others. A Note that links
	// a hidden one is as hidden as the page: its label and its position are
	// the GM's. A Note that names a page which is not here at all is the GM's
	// too, with Foundry's visibility kept (see place).
	hiddenPages map[pageRef]bool
	// unrendered are the Markdown pages whose HTML held no text and that were
	// read from their Markdown instead; see pageText.
	unrendered map[*fvtt.Page]bool
	// folders remembers what each folder id comes to; see folder.
	folders map[string]*folderInfo
	// work is what converting text has cost so far and drafted the text the
	// drafts hold, against lim.work and lim.textBytes.
	work    int64
	drafted int64
	// err is the refusal that stopped the conversion; see fail. halt is the
	// error of the context that did, kept from the moment stopped first saw
	// it: a step that was told to stop has stopped, whatever the context
	// says when it is asked again.
	err, halt error
	// needed are the journals a kept Map pins or is anchored to: they import
	// even without text. anchors are the ones a kept Map names as its own.
	needed, anchors map[string]bool
	// images remembers every image source asked for, so the upload is asked
	// once per source however many scenes share it.
	images map[string]*imageResult

	n     counts
	stats stats
	pace  *gcPacer
}

// draft is what the survey made of one journal or actor: all of its entry
// that comes out of its text. Every text was converted once for it.
//
// The body was converted with every unlabelled link showing its target's
// name, because whose name may show is only known after the survey (see
// markShown). asked lists the names it did show; if one of them turns out to
// be withheld the body is converted again without it, and until then it must
// not leave the converter (see redo). The GM notes show every name whatever
// happens, and the links do not depend on names, so those are final.
type draft struct {
	private bool
	// hasText: it has text of its own, so it is imported.
	hasText bool
	body    string
	// notes are the GM-only texts as Aspects.
	notes []bundle.Aspect
	// links are the targets of the links that may become Edges (see doc and
	// keep); seq numbers the draft, for telling a repeated link.
	links []int32
	seq   int32
	// cutBody: the body lost text to the entry's length cap. cut: something
	// else did, a GM note or a source too long to convert.
	cutBody, cut bool
	// skipped counts a journal's pages that carry no text.
	skipped int
	// asked are the documents ("<Kind>.<id>") whose names the body may show,
	// up to maxAsked of them; askedMany says there were more.
	asked     []string
	askedMany bool
	// bodySrc is the source of an actor's body, for converting it again.
	bodySrc string
}

// pageRef names one page of a journal by the two Foundry ids.
type pageRef struct{ journal, page string }

// maxAsked is how many distinct names a draft remembers having shown. A body
// naming more is converted again without asking which.
const maxAsked = 32

// ask notes that the draft's body showed the name of key.
func (d *draft) ask(key string) {
	if d.askedMany || slices.Contains(d.asked, key) {
		return
	}
	if len(d.asked) == maxAsked {
		d.askedMany = true
		return
	}
	d.asked = append(d.asked, key)
}

// redo reports whether a draft's body shows a name that players may not see,
// so that it has to be converted again.
func (c *converter) redo(d *draft) bool {
	if d.askedMany {
		return true
	}
	for _, key := range d.asked {
		if !c.shown[key] {
			return true
		}
	}
	return false
}

// doc is one entry being built, with the links that may become Edges: every
// link in the text of a GM-private entry, but only those in the
// player-visible text of any other.
type doc struct {
	node  bundle.Node
	links []int32
	// edgeTo is the entry (its place in docs, plus one) the last Edge from
	// this one went to; see edges.
	edgeTo int
}

func newConverter(w *fvtt.World, open bool) *converter {
	c := &converter{
		w:             w,
		open:          open,
		refs:          map[string]struct{}{},
		byRef:         map[string]*doc{},
		journalRef:    map[string]string{},
		actorRef:      map[string]string{},
		journalByName: map[string]string{},
		actorByName:   map[string]string{},
		names:         map[string]string{},
		shown:         map[string]bool{},
		journals:      map[string]*draft{},
		actors:        map[string]*draft{},
		folders:       map[string]*folderInfo{},
		hiddenPages:   map[pageRef]bool{},
		unrendered:    map[*fvtt.Page]bool{},
		needed:        map[string]bool{},
		anchors:       map[string]bool{},
		images:        map[string]*imageResult{},
		pace:          newGCPacer(),
	}
	remember := func(kind, id, name string) {
		key := kind + "." + id
		if _, dup := c.names[key]; !dup {
			c.names[key] = cleanLine(name, maxNameRunes)
		}
	}
	for i := range w.Journals {
		remember(kindJournal, w.Journals[i].ID, w.Journals[i].Name)
	}
	for i := range w.Actors {
		remember(kindActor, w.Actors[i].ID, w.Actors[i].Name)
	}
	for i := range w.Scenes {
		remember(kindScene, w.Scenes[i].ID, w.Scenes[i].Name)
	}
	c.indexTargets()
	return c
}

// stopped reports that the request went away or the conversion was refused;
// every loop over the upload's documents asks, so neither holds the import
// slot any longer than it takes to notice.
func (c *converter) stopped() bool {
	if c.err != nil || c.halt != nil {
		return true
	}
	if err := c.ctx.Err(); err != nil {
		c.halt = stopError(c.ctx, err)
		return true
	}
	return false
}

// fail refuses the conversion; the first refusal is the one reported.
func (c *converter) fail(err error) {
	if c.err == nil {
		c.err = err
	}
}

// entryCount is how many entries the conversion will make: the journals and
// actors with text, the journals a kept Map needs, and one for every free-text
// Note on a kept Map.
func (c *converter) entryCount(scenes []*sceneMap) int {
	n := 0
	for id, d := range c.journals {
		if d.hasText || c.needed[id] {
			n++
		}
	}
	for _, d := range c.actors {
		if d.hasText {
			n++
		}
	}
	for _, sm := range scenes {
		if !sm.kept {
			continue
		}
		for _, p := range sm.places {
			if p.entry == "" {
				n++
			}
		}
	}
	return n
}

// linkKey is the key of names and shown for a link that addresses a document
// of this world by id, or "".
func linkKey(l htmlmd.Link) string {
	if l.Compendium || l.ID == "" {
		return ""
	}
	return l.Kind + "." + l.ID
}

// markShown decides, once the survey and the scene plan are in, whose name an
// unlabelled link may show in player-visible text.
func (c *converter) markShown(scenes []*sceneMap) {
	for id, j := range c.journals {
		if (j.hasText || c.needed[id]) && !j.private {
			c.shown[kindJournal+"."+id] = true
		}
	}
	for id, a := range c.actors {
		if a.hasText && !a.private {
			c.shown[kindActor+"."+id] = true
		}
	}
	for _, sm := range scenes {
		if sm.kept && !sm.private {
			c.shown[kindScene+"."+sm.scene.ID] = true
		}
	}
}

const (
	kindJournal = "JournalEntry"
	kindActor   = "Actor"
	kindScene   = "Scene"
)

// ref mints a ref key from a prefix and a Foundry id. Ids come out of the
// upload, so two may collide once cleaned, or be crafted to; a collision gets
// a numeric suffix instead of failing the import on a duplicate ref.
func (c *converter) ref(prefix, id string) string {
	base := prefix + cleanLine(id, maxNameRunes)
	ref := base
	for n := 2; ; n++ {
		if _, taken := c.refs[ref]; !taken {
			break
		}
		ref = base + "~" + strconv.Itoa(n)
	}
	c.refs[ref] = struct{}{}
	return ref
}

// add appends an entry to the output.
func (c *converter) add(d *doc) {
	c.docs = append(c.docs, d)
	c.byRef[d.node.ID] = d
}

// private applies the visibility option: with Foundry's visibility kept, a
// document is GM-private unless every player has at least the given level.
//
// Every player means the default and every user the document lists: a level
// a user holds below atLeast ({"default":2,"<user>":0}) is one player Foundry
// hides the document from, and Glyphoxa has no flag for "everybody but one",
// so the document is the GM's. A user's level above the default shows it to
// nobody else and changes nothing (the one exception is actorPrivate's).
func (c *converter) private(o fvtt.Ownership, atLeast int) bool {
	if c.open {
		return false
	}
	return !o.Known || o.Default < atLeast || userBelow(o, atLeast)
}

// userBelow reports an ownership that gives some user a level of their own
// below atLeast. A user who inherits (OwnershipInherit) has the default and
// is not below it.
func userBelow(o fvtt.Ownership, atLeast int) bool {
	for _, level := range o.Users {
		if level != fvtt.OwnershipInherit && level < atLeast {
			return true
		}
	}
	return false
}

// foldName is the key a legacy by-name link is matched on.
func foldName(name string) string {
	return strings.ToLower(cleanLine(name, maxNameRunes))
}

// counts collects what the conversion left out, for the notices.
type counts struct {
	pagesSkipped, journalsEmpty  int
	actorsSkipped, actorsNoBio   int
	scenesSkipped                int
	imagesMissing                int
	imagesUnsupported            int
	imagesOverBudget             int
	pinsDropped, pinsApproximate int
	textTruncated, moduleContent int
	filesIgnored, linksDropped   int
	ownershipMissing             int
	yamlSkipped                  int
	documentsDropped             int
	notesPrivate                 int
	legacyDBUnverified           int
}

// unowned counts a document that was imported, or a scene that became a Map,
// GM-private for the one reason that its export carries no ownership. A
// document exported on its own (Foundry's "Export Data") has none, so a GM
// who uploads a handful of those gets every one of them GM-private; the count
// lets the dialog say why, and that importing "open" brings them in as known.
// With the open option nothing is private for that reason, and nothing is
// counted.
func (c *converter) unowned(o fvtt.Ownership) {
	if !c.open && !o.Known {
		c.n.ownershipMissing++
	}
}

// notices lists the non-zero counts in a fixed order.
func (n *counts) notices() []bundle.Notice {
	all := []bundle.Notice{
		{Code: "foundry_pages_skipped", Count: n.pagesSkipped},
		{Code: "foundry_journals_empty", Count: n.journalsEmpty},
		{Code: "foundry_actors_skipped", Count: n.actorsSkipped},
		{Code: "foundry_actors_no_bio", Count: n.actorsNoBio},
		{Code: "foundry_scenes_skipped", Count: n.scenesSkipped},
		{Code: "foundry_images_missing", Count: n.imagesMissing},
		{Code: "foundry_images_unsupported", Count: n.imagesUnsupported},
		{Code: "foundry_images_over_budget", Count: n.imagesOverBudget},
		{Code: "foundry_pins_dropped", Count: n.pinsDropped},
		{Code: "foundry_pins_approximate", Count: n.pinsApproximate},
		{Code: "foundry_text_truncated", Count: n.textTruncated},
		{Code: "foundry_module_content", Count: n.moduleContent},
		{Code: "foundry_files_ignored", Count: n.filesIgnored},
		{Code: "foundry_links_dropped", Count: n.linksDropped},
		{Code: codeOwnershipMissing, Count: n.ownershipMissing},
		{Code: codeYAMLSkipped, Count: n.yamlSkipped},
		{Code: codeDocumentsDropped, Count: n.documentsDropped},
		{Code: codeNotesPrivate, Count: n.notesPrivate},
		{Code: codeLegacyDBUnverified, Count: n.legacyDBUnverified},
	}
	var out []bundle.Notice
	for _, notice := range all {
		if notice.Count > 0 {
			out = append(out, notice)
		}
	}
	return out
}

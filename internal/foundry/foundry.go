// Package foundry converts a Foundry VTT export into a Campaign Bundle
// (ADR-0053, #289): journal entries and actors become Knowledge Graph entries,
// scenes become Maps with Pins. It emits a bundle and never touches the
// database, so everything the bundle importer guarantees — fresh ids, one
// transaction, tenant scoping — holds for a Foundry import unchanged.
package foundry

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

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
	// maxWorkBytes bounds the source text that goes through the HTML
	// converter in one import, counting a text again each time it is
	// converted: the conversion holds the process-wide import slot, and
	// converting is the expensive step. The reader hands on at most 24 MiB of
	// text and no text is converted more than twice (see survey), so no
	// upload the reader accepts comes near it; it is the converter's own
	// bound, for whatever it is handed.
	maxWorkBytes = 64 << 20

	defaultCampaignName = "Foundry import"
	campaignLanguage    = "en"

	codeEmpty          = "foundry_empty"
	codeBadOption      = "foundry_bad_option"
	codeTooManyEntries = "foundry_too_many_entries"
	codeTooMuchText    = "foundry_too_much_text"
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
	// textBytes is the text the bundle may carry, workBytes the source text
	// the HTML converter may be given; see maxTextBytes and maxWorkBytes.
	textBytes int64
	workBytes int64
}

func defaultLimits() limits {
	return limits{
		nodes: maxNodes, maps: maxMaps, imageBytes: maxImageBytes, imageLookups: maxImageLookups,
		textBytes: maxTextBytes, workBytes: maxWorkBytes,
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
// conversion is refused.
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
	c.stats.collections = c.pace.forced
	c.stats.workBytes = c.work
	// Checked once, here: every loop above stops early once the request is
	// gone or a budget ran out, and what they built by then is thrown away.
	if err := ctx.Err(); err != nil {
		return nil, nil, c.stats, fmt.Errorf("foundry: %w", err)
	}
	if c.err != nil {
		return nil, nil, c.stats, c.err
	}

	if len(c.docs) > lim.nodes {
		return nil, nil, c.stats, tooManyEntries(len(c.docs), lim.nodes)
	}
	if len(c.docs) == 0 && len(maps) == 0 {
		return nil, nil, c.stats, emptyError()
	}

	name := cleanLine(w.Title, maxNameRunes)
	if name == "" {
		name = cleanLine(fallbackName, maxNameRunes)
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
			System:   cleanLine(w.System, maxNameRunes),
			Language: campaignLanguage,
			Nodes:    nodes,
			Edges:    c.edges(),
			Maps:     maps,
		},
	}
	c.n.filesIgnored = w.IgnoredFiles
	return b, c.n.notices(), c.stats, nil
}

// stats counts the expensive steps of one conversion.
type stats struct {
	// imageLookups is how often the upload was asked for an asset.
	imageLookups int
	// conversions is how many rich texts went through the HTML converter.
	conversions int
	// collections is how often the conversion asked for a garbage collection.
	collections int
	// workBytes is the source text that went through the HTML converter,
	// every conversion counted; textBytes is the text of the bundle.
	workBytes int64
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

// ConvertUpload is the [bundle.Converter] for a Foundry upload: it reads the
// uploaded files with [fvtt.Read] and runs [Convert]. The "visibility" option
// selects the [Visibility]. A request that goes away stops the conversion at
// the next document, so an abandoned upload does not hold the import slot.
func ConvertUpload(ctx context.Context, uploads []bundle.Upload, options map[string]string) (*bundle.Bundle, []bundle.Notice, error) {
	opts := Options{Visibility: Visibility(options["visibility"])}
	switch opts.Visibility {
	case "", VisibilityFoundry, VisibilityOpen:
	default:
		// Refused before the upload is unpacked: a typo should not cost a read.
		return nil, nil, &bundle.UploadError{Code: codeBadOption, Message: "unknown visibility option"}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("foundry: %w", err)
	}
	files := make([]fvtt.File, len(uploads))
	for i, u := range uploads {
		files[i] = fvtt.File{Name: u.Filename, Data: u.Data}
	}
	if len(uploads) > 0 {
		opts.FallbackName = fileStem(uploads[0].Filename)
	}
	w, err := fvtt.Read(files)
	switch {
	case errors.Is(err, fvtt.ErrNoDocuments):
		return nil, nil, &bundle.UploadError{
			Code:    codeEmpty,
			Message: "no Foundry journal entries, actors or scenes were found in the upload",
		}
	case errors.Is(err, fvtt.ErrTooLarge):
		return nil, nil, fmt.Errorf("foundry: read upload: %w: %w", bundle.ErrTooLarge, err)
	case err != nil:
		return nil, nil, fmt.Errorf("foundry: read upload: %w", err)
	}
	// Reading is the long part; a request that went away meanwhile should not
	// go on to convert (and then import) for nobody.
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("foundry: %w", err)
	}
	b, notices, _, err := convert(ctx, w, opts.Visibility == VisibilityOpen, opts.FallbackName, defaultLimits())
	return b, notices, err
}

var _ bundle.Converter = ConvertUpload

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
	// journals and actors are the drafts the survey made, by Foundry id.
	journals map[string]*draft
	actors   map[string]*draft
	// hiddenPages are the pages players may not read inside a journal they
	// may (see pageHidden), whether or not they carry text. A Note that links
	// one is as hidden as the page: its label and its position are the GM's.
	hiddenPages map[pageRef]bool
	// folders remembers what each folder id comes to, so a folder chain is
	// walked once however many documents sit in it.
	folders map[string]folderInfo
	// work is the source text converted so far and drafted the text the
	// drafts hold, against lim.workBytes and lim.textBytes.
	work    int64
	drafted int64
	// err is the refusal that stopped the conversion; see fail.
	err error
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
	// links are the ones that may become Edges; see doc.
	links []htmlmd.Link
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
	links []htmlmd.Link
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
		folders:       map[string]folderInfo{},
		hiddenPages:   map[pageRef]bool{},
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
	return c
}

// stopped reports that the request went away or the conversion was refused;
// every loop over the upload's documents asks, so neither holds the import
// slot any longer than it takes to notice.
func (c *converter) stopped() bool { return c.err != nil || c.ctx.Err() != nil }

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
func (c *converter) private(o fvtt.Ownership, atLeast int) bool {
	if c.open {
		return false
	}
	return !o.Known || o.Default < atLeast
}

// maxFolderDepth bounds a folder chain. Foundry nests three or four deep; the
// bound (and the seen set) is for parents that point at each other.
const maxFolderDepth = 32

// folderInfo is what a folder comes to for the documents in it.
type folderInfo struct {
	// tags are the folder chain as tags, outermost first; typ is the entry
	// type the chain's names suggest.
	tags []string
	typ  string
}

// folder works out a folder's tags and type, once per folder: a compendium's
// worth of documents sits in a handful of folders, and walking a deep chain of
// long names for each of them is the larger part of a refused upload's cost.
func (c *converter) folder(id string) folderInfo {
	if f, ok := c.folders[id]; ok {
		return f
	}
	chain := c.folderChain(id)
	f := folderInfo{tags: c.folderTags(chain), typ: typeOfFolders(chain)}
	c.folders[id] = f
	return f
}

// folderChain returns the names of a document's folders, nearest first.
func (c *converter) folderChain(id string) []string {
	var names []string
	seen := map[string]struct{}{}
	for id != "" && len(names) < maxFolderDepth {
		f, ok := c.w.Folders[id]
		if _, loop := seen[id]; !ok || loop {
			break
		}
		seen[id] = struct{}{}
		names = append(names, f.Name)
		id = f.Parent
	}
	return names
}

// folderTags is the folder chain as tags, outermost first.
func (c *converter) folderTags(chain []string) []string {
	outer := make([]string, len(chain))
	for i, name := range chain {
		outer[len(chain)-1-i] = name
	}
	return tagsOf(outer)
}

// edges turns the links in every entry's text into mentioned_in Edges from
// the entry a link points at to the entry whose text holds it. A link to
// something that was not imported is no Edge, and neither is one that only
// GM-only text of a player-visible entry holds (see doc): an Edge has no
// privacy of its own and shows wherever both its ends do.
func (c *converter) edges() []bundle.Edge {
	var out []bundle.Edge
	type pair struct{ from, to string }
	seen := map[pair]struct{}{}
	for _, d := range c.docs {
		for _, l := range d.links {
			from := c.target(l)
			p := pair{from, d.node.ID}
			if _, dup := seen[p]; from == "" || from == d.node.ID || dup {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, bundle.Edge{From: from, To: d.node.ID, Type: edgeMentionedIn})
		}
	}
	return out
}

const edgeMentionedIn = "mentioned_in"

// target resolves a link to the ref key of an imported entry, or "".
func (c *converter) target(l htmlmd.Link) string {
	if l.Compendium {
		return ""
	}
	var byID, byName map[string]string
	switch l.Kind {
	case kindJournal:
		byID, byName = c.journalRef, c.journalByName
	case kindActor:
		byID, byName = c.actorRef, c.actorByName
	default:
		return ""
	}
	if l.ID != "" {
		return byID[l.ID]
	}
	if name := foldName(l.Name); name != "" {
		return byName[name]
	}
	return ""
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
	filesIgnored                 int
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
	}
	var out []bundle.Notice
	for _, notice := range all {
		if notice.Count > 0 {
			out = append(out, notice)
		}
	}
	return out
}

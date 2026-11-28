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
	"strconv"
	"strings"

	"github.com/MrWong99/Glyphoxa/internal/bundle"
	"github.com/MrWong99/Glyphoxa/internal/foundry/fvtt"
	"github.com/MrWong99/Glyphoxa/internal/foundry/htmlmd"
)

// MaxUploadBytes caps a Foundry upload request. It sits below the Campaign
// Bundle cap because a zipped world is expanded in memory, and below the 100 MB
// request limit of the proxies a hosted deployment commonly sits behind.
const MaxUploadBytes int64 = 96 << 20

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

	defaultCampaignName = "Foundry import"
	campaignLanguage    = "en"

	codeEmpty          = "foundry_empty"
	codeBadOption      = "foundry_bad_option"
	codeTooManyEntries = "foundry_too_many_entries"
)

// Convert maps a read Foundry world onto a Campaign Bundle.
//
// The bundle carries no Agents and no Characters: an NPC without a voice logs
// an error at every session start and a Character needs a Discord id, so both
// are the GM's to add afterwards. The same world always converts to the same
// bundle, byte for byte. A world too big to import, or one with nothing in it
// to import, is a [*bundle.UploadError].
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

	return convert(w, open, opts.FallbackName, defaultLimits())
}

// limits are the caps of one conversion; tests shrink them.
type limits struct {
	nodes      int
	maps       int
	imageBytes int64
}

func defaultLimits() limits {
	return limits{nodes: maxNodes, maps: maxMaps, imageBytes: maxImageBytes}
}

func convert(w *fvtt.World, open bool, fallbackName string, lim limits) (*bundle.Bundle, []bundle.Notice, error) {
	c := newConverter(w, open)
	c.lim = lim
	needed, anchors := c.sceneJournals()
	c.convertJournals(needed, anchors)
	c.convertActors()
	maps := c.convertScenes()

	if len(c.docs) > lim.nodes {
		return nil, nil, &bundle.UploadError{
			Code: codeTooManyEntries,
			Message: fmt.Sprintf("the export holds %d entries; one import takes at most %d — export fewer folders at a time",
				len(c.docs), lim.nodes),
		}
	}
	if len(c.docs) == 0 && len(maps) == 0 {
		return nil, nil, emptyError()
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
	return b, c.n.notices(), nil
}

func emptyError() *bundle.UploadError {
	return &bundle.UploadError{
		Code:    codeEmpty,
		Message: "no Foundry journal entries, actors with a biography or scenes were found in the upload",
	}
}

// ConvertUpload is the [bundle.Converter] for a Foundry upload: it reads the
// uploaded files with [fvtt.Read] and runs [Convert]. The "visibility" option
// selects the [Visibility].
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
	return Convert(w, opts)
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
	w    *fvtt.World
	open bool
	lim  limits
	opts htmlmd.Options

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
	// not, to its name: what an unlabelled link shows.
	names map[string]string

	n counts
}

// doc is one entry being built, with the links found in its text.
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
	c.opts = htmlmd.Options{Resolve: func(l htmlmd.Link) string {
		if l.Compendium || l.ID == "" {
			return ""
		}
		return c.names[l.Kind+"."+l.ID]
	}}
	return c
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
// something that was not imported is no Edge.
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

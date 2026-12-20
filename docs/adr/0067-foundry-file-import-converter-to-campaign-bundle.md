# Foundry VTT file import: a converter that emits a Campaign Bundle

Issue #289 asked for a "Roll20 / Foundry bridge". Research in November 2026
(recorded on the issue) found that neither platform offers a server API a hosted
service can call: Foundry is reachable only from a module running in the GM's
browser, and Roll20 only by pasting. The first slice that needs neither is a
one-way file import: a GM uploads a Foundry export and gets a new Campaign whose
Knowledge Graph, Maps and Pins are filled from it. The live bridge, the Foundry
module, the MCP server and the Roll20 questions are follow-up issues #729–#732.

## What this decides

### The converter emits a Campaign Bundle; the existing import ingests it

`internal/foundry` turns an upload into a `*bundle.Bundle` (ADR-0053, the current format: v4 since ADR-0066)
and hands it to the same `bundle.Import` every bundle goes through. It has no
database access and never fetches anything from the network. An import therefore
always creates a NEW Campaign, runs under the process-wide import slot, and
inherits every check the bundle importer already makes. A second foreign format
needs a second converter and nothing else: `bundle.Handler.ServeConvertedImport`
takes any `bundle.Converter`.

Three packages, one direction:

| Package | Job |
|---|---|
| `internal/foundry/fvtt` | reads the upload into a version-neutral `World` (Foundry v9–v14) |
| `internal/foundry/htmlmd` | turns Foundry HTML or Markdown into the dialect our Markdown renderer supports, separating secret blocks and resolving enrichers |
| `internal/foundry` | maps the `World` to a Bundle and a list of notices |

Surfaces: `POST /api/v1/campaigns/import/foundry` (multipart, field `export`
repeated, option `visibility`), the dialog behind the campaign list's Import
menu, and `glyphoxa convert foundry [-visibility foundry|open] [-o file] <file>...`
which writes a bundle for `glyphoxa seed -bundle`.

### What is read

A zip of a world folder (LevelDB under `data/` for v11+, NeDB `.db` files for
v9/v10), single documents from "Export Data" as JSON, Adventure documents, and
JSON arrays of documents. Only the `journal`, `actors`, `scenes` and `folders`
collections are read; `packs/` is skipped. LevelDB is opened read-only over an
in-memory store, because the web pod has no writable disk. Where a LevelDB
directory exists for a collection, the stale NeDB file beside it is never read,
whether or not the directory opens: it holds the pre-migration state, deleted
and since-hidden documents included.

**YAML is not read.** It was, and `gopkg.in/yaml.v3` broke the resource bounds in
three successive adversarial reviews, each time in a different part of the parser
(comment allocation; `%TAG` prefixes and aliases; the flow-context token queue).
Only the Foundry CLI's optional `unpack --yaml` writes YAML and its default is
JSON, so files named `.yml`/`.yaml` are skipped unopened and reported
(`foundry_yaml_skipped`, or the refusal `foundry_only_yaml`).

### Mapping

| Foundry | Glyphoxa |
|---|---|
| JournalEntry | one Node; text pages become the body (`## page name` between several), type inferred from folder names (English and German keywords), folder chain as Tags |
| Actor with a biography | one Node (`character` or `npc`); vehicles, groups, loot and actors without biography text are skipped |
| Scene with a usable image or at least one placeable Note | one Map; further v14 levels become child Maps |
| Scene Note | one Pin on the Note's journal Node, or on a synthesized `location` Node for a free-text Note |
| content link / `@UUID` / legacy `@JournalEntry[...]` | Edge `mentioned_in` from target to source, only from player-visible text |
| secret block, GM-only biography field | GM-private Aspect `GM notes` |

No Agents and no Characters are created: a voiceless Character NPC fails at
session start, and a Character needs a Discord User. The GM gives entries a voice
in the Cast tab afterwards.

### Visibility: secrecy outranks fidelity

The option `visibility` has two values.

- `foundry` (default): an entry is GM-private unless Foundry shared it — default
  ownership OBSERVER or higher for journals, pages and scenes, LIMITED or higher
  for NPC actors. A player character is public only when its default ownership is
  LIMITED or higher or at least two distinct users hold OBSERVER or higher (one
  holder cannot be told from the GM's own entry). A per-user level below the
  threshold makes the document GM-private even when the default is above it:
  Glyphoxa has no per-player visibility, and the one player Foundry hid it from
  could otherwise read it. That holds for a player character too: two holders
  make it public only while no user is held below a default that shows it.
- `open`: every entry is public. Secret blocks and GM-only biography fields stay
  private in both modes.

Wherever the converter cannot tell, it chooses private:

- A document with no ownership information is GM-private; the notice
  `foundry_ownership_missing` says so and names the other mode. (Single-document
  exports are believed to carry no ownership.)
- Ownership levels must be whole numbers from −1 to 3; anything else gives that
  holder no level. An `ownership` value that is not an object never falls back
  to the legacy `permission` field.
- The same id appearing twice: first copy wins for content, the most restrictive
  ownership of all copies applies. An over-long NeDB line refuses the upload
  rather than letting an older line of the same id stand.
- A Note whose journal (or page) is not in the import gets a GM-private Pin and
  Location in `foundry` mode. The converter cannot tell a deleted journal from
  one that sat in a file it could not read.
- A Pin to a hidden page, or to a private entry on a public Map, is GM-private.
- An unlabelled link to a private or missing target prints `(link)`, never the
  target's name.
- A Markdown-format page is converted from its stored HTML (what players saw).
  The Markdown source is read only when the HTML is absent; when the HTML is
  present but renders nothing, the Markdown goes to GM notes whole.
- HTML is surveyed with a tokenizer before the tree is built, and a secret that
  either parsing model (pre-2025 `<select>` rules or the 2025 customizable-select
  rules) would extend to the end of the page is treated as extending there.
- Every document the reader drops is counted and reported
  (`foundry_files_ignored`, `foundry_documents_dropped`, `foundry_yaml_skipped`),
  NeDB collection files read without a `world.json` manifest are reported
  (`foundry_legacy_db_unverified`, since they may predate a v11 migration to
  LevelDB), Scenes skipped because the asset scan or zip read allowance ran out
  also report `foundry_images_over_budget`, and Notes that came in GM-private
  for a missing journal or page are counted (`foundry_notes_private`).

The boundary was checked by differential fuzzing against parse5 and the
`golang.org/x/net/html` tree (several million cases across the review rounds)
and by a world-level marker test across every container format.

### Resource bounds

The import runs in the web pod (512 Mi limit) under the single import slot, on
bytes a stranger chose. The contract, measured through `foundry.ConvertUpload`
at default limits for any upload up to the request cap:

1. **Memory:** peak heap attributable to the request stays under 384 MiB.
2. **Time:** the call returns no later than the conversion deadline (20 s) plus
   half a second, with the refusal `foundry_too_slow`. The deadline is the
   backstop for CPU by design: six review rounds of charging each code path for
   its work each left one more uncharged path, and a deadline that every loop
   polls bounds them all. Legitimate worst cases cost 7–8 s.
3. **No partial result:** an upload is converted whole or refused; a deadline at
   any poll position never yields a bundle missing its links or privacy flags.

| Limit | Value |
|---|---|
| request body | 64 MiB, 64 files |
| archive entries / expanded bytes | 20,000 / 256 MiB |
| one document | 16 MiB |
| one database item counts for at least | 128 bytes of the expanded budget |
| LevelDB directory / log / manifests | 32 MiB / 8 MiB / 1 MiB |
| LevelDB entries per directory, every version and tombstone counted | 200,000 |
| compressed bytes read from one zip | 4 × its size + 1 MiB; entries whose data overlap refuse the upload |
| entries / maps per import | 2,000 / 200 |
| one source text / all bundle text | 512 KiB / 16 MiB (`foundry_too_much_text`) |
| link targets per entry / Edges per import | 1,000 / 20,000 (`foundry_links_dropped`) |
| map images, raw | 32 MiB |

The converter and the reader pace the garbage collector themselves (a collection
after every 16 MiB allocated), because a burst inside one request otherwise
outruns the pacer before the pod limit. JSON is validated by an allocation-free
checker that polls the context, not `json.Valid`.

### New dependencies

- `golang.org/x/net/html` — the HTML tokenizer and tree builder. Foundry content
  is HTML written by a rich-text editor; a hand-rolled parser would be the
  secrecy boundary's weakest point.
- `github.com/syndtr/goleveldb` (and `github.com/golang/snappy`, direct for the
  table check) — Foundry v11+ stores worlds in LevelDB; pure Go, so the image
  stays static.

## What this does not decide

- Anything live: session sync, Party Marker, dice, the Foundry module, machine
  authentication (#729, #730), the MCP server (#731), Roll20 (#732).
- Re-import into an existing Campaign, or merging. An import is a new Campaign.
- Items, RollTables, Playlists, Macros, Cards and compendium packs.

## Known gaps

- Verified against one public v12 world and generated fixtures for v9–v14; no
  real v14, NeDB or right-click-export corpus yet.
- The Markdown reading was checked against hand-derived showdown output, not
  showdown itself. It only applies to Markdown pages without stored HTML.
- Several rules rest on recollection of Foundry's behaviour rather than its
  source: that "Export Data" strips ownership, that the page view renders only
  stored HTML, and how a Note to a missing journal is shown.
- Seven adversarial review rounds each found at least one further resource
  path. The last round's findings (deflate streams that cost time without
  producing output, overlapping zip entries, LevelDB logs and key versions by
  count) were fixed but not independently re-reviewed; see the pull request for
  the state at merge.
- There is no `GOMEMLIMIT` on the web pod; nothing backstops a missed memory
  path except the pod limit.

*Amended by ADR-0069 (2026-12-02, #685; decided here, lands with slice S3): the Campaign Bundle a Foundry file converts to is imported through the same path, so the Field Caps, History structural caps and Plan Limits of ADR-0053 (as amended) apply before anything is written.*

# Importing a Foundry VTT world

Glyphoxa can turn a Foundry VTT export into a new Campaign: journals and actors
become wiki entries in the Knowledge Graph, scenes become Maps, and map notes
become Pins. Nothing is written back to Foundry, and an import never changes an
existing Campaign. The design is recorded in
[ADR-0067](adr/0067-foundry-file-import-converter-to-campaign-bundle.md).

## What to upload

Open **Campaigns**, choose **Import → Foundry VTT export…**, and pick one of:

- **A zip of your world folder** (`Data/worlds/<your-world>`). This is the best
  option: it carries sharing settings, folders and map images. Foundry v9 to v14
  worlds are read.
- **Single documents** from right-click → **Export Data** (JSON), several at
  once if you like.
- **An Adventure document** exported as JSON.

Up to 64 files and 64 MiB per import. YAML files are not read; if you unpacked a
compendium with the Foundry CLI, unpack it again without `--yaml`.

## What you get

| In Foundry | In Glyphoxa |
|---|---|
| Journal entry | a wiki entry; several text pages become sections |
| Actor with a biography | a wiki entry (character or NPC) |
| Scene with a background image or map notes | a Map |
| Map note | a Pin on the entry it points at |
| Links between entries | "mentioned in" connections |
| Folders | Tags, and a guess at the entry type (NPC, location, faction, …) |
| Secret blocks, GM-only biography notes | GM-only "GM notes" on the entry |

Not imported: items, roll tables, playlists, macros, cards, compendium packs,
actors without biography text, vehicles and groups. No voices are assigned: give
entries a voice in the Cast tab afterwards.

## Who can see what

You choose one of two modes in the dialog.

- **Keep Foundry's visibility** (default). An entry is GM-only unless you shared
  it with all players in Foundry. Where the import cannot tell, it picks GM-only.
- **Let NPCs know everything.** Every entry is public. Secret blocks and GM-only
  notes still stay GM-only.

Things worth knowing about the default mode:

- **Documents without sharing information arrive GM-only.** Single-document
  exports usually carry none. Use the world zip, or the second mode, or open the
  entries up afterwards.
- An entry you hid from even one player in Foundry arrives GM-only: Glyphoxa has
  no per-player visibility.
- A map note whose journal is not part of the upload becomes GM-only.
- A player character is public when it is shared with everyone or owned by at
  least two users; otherwise open it up by hand. When it is shared with
  everyone but hidden from one player, it stays GM-only, however many users
  own it. An imported player character arrives as a wiki entry with its text,
  not linked to a Character: link it in the Players panel.

Check the result before your next session: the summary lists what was skipped
and why.

## When an import is refused

| Message | Meaning |
|---|---|
| nothing found | the upload holds no journal, actor or scene the import can read |
| only YAML | unpack again as JSON |
| too large | over 64 MiB, or the archive expands beyond the limits |
| too many entries | more than 2,000 entries; import a part of the world |
| too much text | more than 16 MiB of text in total |
| took too long | the conversion did not finish within its time limit |
| busy | another import is running; try again in a moment |

## From the command line

```
glyphoxa convert foundry [-visibility foundry|open] [-o campaign.bundle] <file>...
glyphoxa seed -bundle campaign.bundle
```

`convert` writes a Campaign Bundle without touching the database; `seed` imports
it.

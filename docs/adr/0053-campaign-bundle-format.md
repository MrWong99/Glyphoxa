# Campaign Bundle: versioned gzipped-JSON export with mandatory secrets exclusion

Epic 6's exporter, importer, and external-tool converters all implement one format. Decided with the operator 2026-07-07 (#287); the seven decision areas below are the format spec. The Go type skeleton (`internal/bundle`) lands with the exporter slice, hand-written from this ADR.

## What this decides

1. **Entity scope.** Core (always): the campaign row (name, System, Campaign Language), Agents (Persona, Voice JSONB **minus provider bindings**), Tool Grants, KG Nodes/Edges including the NPC-Node↔Agent link, and Characters (PCs, once #276 exists). **History (Voice Sessions + Transcript Lines/Chunks) is flag-gated, default off** — default export is "share/provision a campaign setup"; `--include-history` serves backup/migration. (Forward note, non-binding: a hosted offering may gate history export as a premium feature — the format must not preclude that split.)
2. **Secrets exclusion (mandatory).** `provider_config`, `deployment_config`, `users`/auth sessions, and credentials of any kind are never marshaled — the exporter builds the bundle from an explicit allowlist of fields, never by reflecting over tables. A test enforces the property **"no ciphertext/last4 bytes in any bundle"** against a seeded fixture.
3. **Embeddings: stripped.** Vectors are not exported; the destination's embedworker regenerates from `embedding NULL` after import. Simple, provider-safe (no model mismatch), costs one re-embed pass.
4. **ID semantics: always mint + remap.** The importer mints fresh UUIDs for every entity and remaps intra-bundle references. The same bundle imports twice as two independent campaigns; no collision semantics exist to define. Idempotent re-import/sync is explicitly a non-goal of v1.
5. **Butler merge rule.** ADR-0009's trigger auto-creates a Butler on campaign insert and a partial unique index forbids a second — the importer **UPDATEs the trigger-created Butler** from the exported one (Persona, Voice, Grants, name; renaming "Glyphoxa" is acceptable).
6. **Snowflake handling: verbatim.** Character `discord_user_id` and (when history is included) speaker/participant IDs are kept as exported. Cross-community imports rebind via the Players panel (#279) afterwards; an operator-supplied remap table is YAGNI until someone needs it.
7. **Packaging & transport.** A **gzipped JSON envelope**, single file (`<campaign>.glyphoxa.json.gz`), top-level `format_version` (integer, starts at 1), `exported_at`, and the campaign payload. Compatibility: import the same `format_version`; **refuse newer with a clear error**; older versions get explicit migration code or a refusal — never silent best-effort. Transport is **plain HTTP endpoints beside the SSE relay mount** (multipart upload for import, streamed download for export), operator-only auth posture (ADR-0041), request size cap aligned with ADR-0048's constants. **Import does not auto-activate the imported campaign** — the UI offers the switch.

## Considered and rejected

- **Proto-derived envelope over Connect** — bytes-over-Connect fights message-size limits and buys nothing for a file a human should be able to inspect; JSON keeps the "hand-write a tiny valid bundle" review property.
- **Carrying vectors with an embedding-model stamp** — import-on-model-match complexity for the price of one embedworker pass.
- **Preserving source UUIDs** — forces collision semantics and blocks import-as-copy, for a sync use case v1 doesn't have.
- **History always included** — bundles dominated by transcript bulk and third-party snowflakes by default.

## Relationship to other ADRs

ADR-0009 (Butler trigger the importer must merge with), ADR-0041 (operator-only transport auth), ADR-0011 (embedding regeneration path), ADR-0049 (import stays a synchronous RPC), ADR-0048 (size-cap constants), #276/#279 (Characters section and post-import rebinding), #289 (converters target this format).

## Amendment: format v2 — the world epic #533 added (2026-08-04, #547)

Every new table in an epic is a place where "we exported the campaign" quietly stops being true, and a silent omission in a backup is worse than a missing feature: it is discovered only when someone restores. Format **v2** closes that for #533.

**What v2 adds.** Aspects and Tags on a Node; Note and Disposition on an Edge; the `maps` section (each Map carrying its Pins nested, since a Pin has no meaning apart from its Map); the `boards` section; and `appearances` inside each history Session.

**v1 still imports.** Every addition is `omitempty`, so a v1 bundle IS a valid v2 bundle with those sections absent — `CheckVersion` accepts the range `[MinSupportedVersion, FormatVersion]` rather than an exact match. A backup format that refuses last year's backup is not a backup format.

**Map images are opt-in, separately from history.** `?include_images=true` (and `--include-images` on the CLI) embeds the bytes as base64. Off by default because the blob cap is 32 MiB *per image* and base64 inflates by a third — a campaign with a handful of scans would turn a setup export into something nobody can mail. Without the flag a Map still round-trips completely: name, nesting, anchor, privacy, and every Pin. Losing the picture is not losing the map. The flag is deliberately separate from `include_history`: a GM may want their maps in a share bundle without the transcripts, or the transcripts without the megabytes.

**Appearances follow the history flag**, because an Appearance is a record of what was *said*, not part of the campaign's setup — and it is derived, so a destination that re-indexes gets them back anyway. An appearance whose Node ref does not resolve is dropped rather than fatal, for the same reason.

**Import invariants the new sections needed:**

- **Maps import in two passes.** `parent_map_id` is self-referential with a composite FK, and bundle order is the source's `ListMaps` order — alphabetical by name. A single pass would be refused outright the first time a child sorted before its parent, so "The Vault inside Saltmarsh" would import as two top-level maps or not at all. Pass 1 creates every map flat; pass 2 applies the nesting; pins come last, since they need both a map and a node.
- **A fresh blob key per imported map that HAS one.** The source key names the *source* tenant (`t/<tenant>/map/…`), so reusing it would let one tenant's import overwrite another tenant's picture. A map the bundle carried no bytes for gets no key at all — see the amendment below.
- **Blob writes are outside the transaction and are swept by hand.** `blob.NewPostgres` runs on its own pool, so a `Put` is *not* rolled back when the import transaction is. Import tracks every key it writes and deletes them when the transaction fails; without that, a failed import would strand bytes with no row naming them and no sweep that would ever find them. This is the one place the all-or-nothing property is enforced by code rather than by the database.
- **Unknown refs stay fatal.** A map anchored to a node not in the bundle, a pin on an unknown entry, a board entry that resolves to nothing — each fails the whole import, the same all-or-nothing discipline v1 applies to edge endpoints.

**Secrets exclusion is unaffected.** None of the new tables carry credentials, and the bundle structs remain the allowlist: the exporter still populates fields explicitly and never reflects over tables. The one non-SQL read the export seam gained (`ReadMapImage`) resolves a key the row already stores, through the ADR-0048 seam, and lives on the adapter rather than on `*storage.Store` — storage deliberately knows nothing about blobs.

**Size, and the bound that actually binds.** The import cap is `MaxImportBytes` (192 MiB compressed), deliberately larger than `blob.MaxSize`. `blob.MaxSize` caps ONE image; an images-included bundle carries several, base64-inflated by a third and only partly recovered by gzip. Capping the whole upload at the per-image limit made an export this build can *produce* impossible to import through the only import path — a backup that cannot be restored, which is the one failure mode a backup format may not have. A setup-only bundle stays kilobytes; the flag is where the size goes.

**The orphan sweep runs detached.** The most likely way an images-included import fails is the client disconnecting or timing out mid-transaction — which cancels the request context. A sweep inheriting it would refuse every `Delete` and strand exactly the bytes it exists to clean up, so it runs on `context.WithoutCancel` with its own short budget.

**Known and accepted:** a hand-edited bundle can describe a parent cycle (A inside B, B inside A). `UpdateMap` rejects only a direct self-parent and the schema permits cycles, so such a bundle imports into a campaign with no root map and a truncated breadcrumb. The same state is reachable through the product UI, so this is not a bundle-specific hole; it is recorded here rather than silently tolerated.

## Amendment: the restore path has to be able to restore (2026-08-04)

Two ways the v2 image work left a bundle that could be produced but not honestly restored.

**Every composition that imports must carry the blob seam.** `glyphoxa seed -bundle` built its `bundle.PGStore` with a nil `Blobs` field, so an `-include-images` bundle failed at the first map with "no blob store configured" and rolled the whole import back. The flag's own output was importable only through the web UI — and the CLI is the natural place to restore a backup. It is now wired the same way the web path and `export -include-images` already were, over the same pool the rows go to. The transaction rolled back cleanly throughout, so this was a capability gap and never corruption; the rule it produces is that a *blob key is not the only thing an import needs* — a composition that can write rows but not bytes cannot restore a bundle, and should be wired rather than allowed to fail late.

**The blob key is a claim, so it is minted only when there are bytes.** An imageless import used to mint a key anyway, "so the row's shape is identical either way". The row then named bytes nobody wrote: `GET /api/v1/maps/{id}/image` 404s forever and the Maps tab drew the browser's broken-image glyph, with nothing to distinguish a lost picture from one that was simply never in the backup. The stated justification — that a later re-upload would land where the row already points — was not true: `ReplaceMapImage` mints its OWN key and repoints the row, deliberately, so the old bytes stay readable until the row moves. An imageless import now leaves `blob_key` empty, which is the state the rest of the system already expected from a keyless map (`ListCampaignMapBlobKeys` skips `blob_key = ''`).

Two consequences follow, and both are part of the decision:

- **The image mount 404s an empty key explicitly.** `blob.Get("")` is `ErrInvalidKey`, not `ErrNotFound`, so falling through to the seam would log an internal error and answer 500 for an ordinary, expected state.
- **Every other seam call that takes the row's key skips an empty one.** `DeleteMap` and `ReplaceMapImage`'s supersede-delete both pass `blob_key` straight to `blob.Delete`, and `Delete("")` is `ErrInvalidKey` — each would have warned about bytes it failed to reclaim that never existed, on the two most ordinary things a GM does to such a map. "Empty means no bytes" has to hold at every caller or it is not a state, just a bug that has not been reached yet.
- **`Map.has_image` is on the wire.** The client cannot infer "this map has no picture" from a failed image request without treating every transient failure as permanent, so the server says so and the Maps tab renders a "no image" surface — pins still drawn on it, since they are the part that survived. Every map created through the product has an image (`CreateMap` requires bytes, and a generated map applies through that same call), so an IMPORT is the only producer of this state — either from a bundle exported without `-include-images`, or from an images-included export whose source blob was already gone, which the exporter carries through as a map with no bytes.

**Known and accepted: rows minted before this fix keep their dangling keys.** Between #547 and this change, an imageless import through the web UI (where `Blobs` was wired) wrote maps whose `blob_key` names bytes nobody ever put there. Those rows still report `has_image = true` and still 404, so they still draw a broken image. No backfill ships: the window is about a day, the affected rows are indistinguishable from a genuine reconciliation gap without reading the blob table per row, and `ReplaceMapImage` repairs one the moment a GM re-uploads. It is recorded rather than silently tolerated.

## Amendment: format v3 — planning threads (2026-08-13, #592)

ADR-0062 made the Butler planning chat's threads full data citizens — persisted, cascade-deleted with the campaign — and named the debt that comes with that: a table a GM pours prep into that the bundle does not carry is an export blind spot discovered at restore time. Format **v3** pays it.

**What v3 adds.** The `planning_threads` section: each thread carrying its title and its Messages nested (a message has no meaning apart from its thread — the same rationale as a Map's Pins). Threads have **no ref key**: nothing in the bundle cross-references a thread, so there is nothing to remap and no id to mint a name for.

**Threads export unconditionally**, like Boards, not behind the history flag. A planning thread is the GM's *prep* content — prose only, since tool-call intermediates are deliberately never persisted (ADR-0062) — not a record of what was said at the table. The history flag exists to keep transcript bulk and third-party snowflakes out of a share bundle; a planning thread carries neither, and a "campaign setup" that omitted the GM's own planning notes would be the silent-omission genre this format exists to close.

**v1 and v2 bundles still import.** `planning_threads` is `omitempty`, so an older bundle IS a valid v3 bundle with the section absent — `CheckVersion` keeps accepting the range `[MinSupportedVersion, FormatVersion]`, the discipline the v2 bump established. A backup format that refuses last year's backup is not a backup format.

**Messages carry role + content only.** No ids, no timestamps: `seq` is **re-derived on import** by replaying the bundle's message order through `AppendPlanningMessage`, whose max+1 derivation reproduces a dense 1..n under the destination's own UNIQUE key. A role outside the two-value chat vocabulary (`user` / `assistant`) is a hard error that fails the whole import — the same all-or-nothing discipline as an unknown ref, and refusing it in the importer beats deferring the failure to the role CHECK constraint with a worse message.

**Chat Tool Grants are NOT exported.** ADR-0062's chat grants are disjoint `surface = 'chat'` rows beside the voice grants, seeded as trigger defaults rather than curated by the GM, and the bundle's grant paths (`ListToolGrants` on export, `CreateToolGrant` on import) read and write the voice surface only. The destination's own trigger seeds the chat defaults on campaign creation, so exporting them would only re-import what is already there — and a future where chat grants become GM-curated can add them as another omitempty section without breaking this one.

## Amendment: hardening the transfer itself (2026-11-20, #657)

The size caps above bound the *compressed* upload and the *decoded* document, but the path between them held far more than either suggested, and an audit measured it: a ~250 KiB gzip upload of one repeated byte pinned 0.6–1.1 GiB of RSS — against the chart's default 1 GiB pod memory limit. `Decode` read the whole inflated document into one buffer, Unmarshalled it once for the version peek and decoded it a second time strictly, so a decoded cap of 256 MiB meant several times that in allocation. Separately, the upload went through `FormFile`, which spills any part over 32 MiB to a temp file — and the production image is `FROM scratch` with a read-only root, so every bundle over ~32 MiB compressed failed in production, below the 192 MiB cap this ADR raised precisely so images-included backups stay restorable.

What changes:

- **The upload is streamed.** `ServeImport` walks the multipart body with `MultipartReader` and hands the `bundle` part straight to `Decode`; nothing is buffered or written to disk first. The 192 MiB cap still applies (a declared `Content-Length` over it is a 413 before any read; otherwise the `MaxBytesReader` fires inside `Decode` and still maps to 413).
- **`Decode` streams too.** The top-level object is walked key by key with a `json.Decoder`, so the version gate is no longer a second full Unmarshal: `format_version` — which `Encode` always writes first — is checked before the campaign section is decoded strictly, and a newer bundle still gets the "format is newer" refusal (§7). A hand-written bundle that puts `format_version` after a section this build cannot parse gets the parse error instead; that is accepted.
- **An inflate-ratio guard.** Past a 32 MiB floor, a gzipped bundle may not decode to more than 20× the compressed bytes read so far. Honest bundles sit far below it (base64 images ~1.3×, indented prose 5–10×); a bomb is refused after ~32 MiB of inflating instead of after 256 MiB. Hitting it, or the decoded cap, is a 413.
- **One bundle in flight per process, either direction.** The import slot gate drops from 2 to 1 and `ServeExport` takes the same slot: an export also builds the whole Bundle in memory (images base64-encoded) before marshalling it, and the pod has room for one of those, not two. A busy slot is 503 with `Retry-After`. Streaming the export encoder section by section was considered and left out: `json.Encoder` still marshals each value into one buffer, so it would trade a large diff for a modest saving; the gate is the bound.
- **Bad content is the client's fault.** A failure caused by the bundle's own values — an invalid voice, a planning role outside the vocabulary, a storage validation sentinel, or Postgres refusing a value (SQLSTATE class 22 or 23) — now carries `ErrInvalidBundle` and answers 400 instead of 500. The database's own message is not surfaced, since it names schema objects; the importer's context naming the bundle entry is. An images-included bundle on a composition with no blob store is now the 400 the code always intended, rather than a 500 from `WriteMapImage`.

## Amendment: import moves legacy `eleven_v3` voices onto the default model (2026-11-22, #702)

Import no longer stores every voice verbatim. An ElevenLabs voice whose settings
pin `"model_id":"eleven_v3"` is rewritten to `eleven_v4_turbo` on import
(`upgradeLegacyVoiceModel` in `internal/bundle/import.go`), the same move
migration `00059` applies to stored voices: before #702 every saved voice
recorded `eleven_v3` explicitly although no UI ever let a GM pick a model, so a
bundle exported before the switch would otherwise re-import the slower, costlier
model. Voices on any other model or provider, and voices not in the canonical
shape, are imported byte-identical. **Revisit when a model picker exists**: a
deliberate `eleven_v3` pin exported from such a UI would be silently remapped,
so the rewrite must then be gated (for example on the bundle's export date or a
format bump).

## Amendment: format v4 — Character entries, stand-in voice, Journal Entries (2026-11-28, #527)

ADR-0066 bumps `FormatVersion` to 4. Every addition is `omitempty`, so v1–v3 bundles stay valid and import unchanged.

- **A Character carries `node_id`** (its bundle-local wiki entry reference), **`standin_voice`** and **`standin_consent`**. Characters are imported after Nodes and linked through `NewCharacter.NodeID`; an unknown reference, or an entry that cannot be linked, fails the import as an invalid bundle rather than falling through to an auto-created entry. A Character with no reference (any format version) follows ADR-0008's sixth amendment: adopt, create, or stay unlinked.
- **`standin_voice` passes the same check as every imported voice** (`storage.VoiceFromJSON`) and is written through `NewCharacter.StandInVoice`.
- **Stand-in Consent is carried but never applied.** Consent belongs to a person on a deployment; an import forces it off for every Character and reports how many it reset. This is the "nothing silently coerced" rule: the exclusion is loud.
- **Journal Entries travel with the history flag**, under their Voice Session (`history.sessions[].journal[]`). Each carries two Discord User ids: `character_discord_user_id`, the bundle key of the Character it belongs to (that Character's Discord User at export), and `discord_user_id`, the speaker snapshot — whose speech it was written from. They differ once a Character has been rebound. On import the entry is attached to the imported Character with that key and the snapshot is stored verbatim, so a rebound Character keeps its old entries, hidden from its new player. `character_discord_user_id` is optional (`omitempty`, no format bump): without it the snapshot is used as the key, as hand-written and earlier v4 bundles expect. An entry whose key matches no imported Character is dropped and counted.
- **A Character must name a Discord User.** An empty `discord_user_id` fails the import as an invalid bundle. Characters that carry a `node_id` are imported before those that do not, so a Character without a reference never adopts the entry another one names. A second entry for the same (Character, session) is dropped and counted too — first wins.
- **Line Kind `standin` and the chunk mark travel verbatim.**

The import result (`ImportResult`, and the HTTP response) gains four counters: `CharacterNodes` / `character_nodes` (entries auto-created for Characters, kept out of `nodes` so the bundle's own node count still round-trips), `StandInConsentsReset` / `standin_consents_reset`, `JournalEntries` / `journal_entries` and `DroppedJournalEntries` / `dropped_journal_entries`. The web import dialog shows the reset and dropped counts when they are above zero.

**Secrets exclusion is unaffected**: none of the additions is a credential, and the bundle structs remain the allowlist.

*Amended by ADR-0069 (2026-12-02, #685; decided here, lands with slice S3): an import applies the RPC Field Caps to every text field, the History structural caps and the Plan Limits (`max_text_bytes`, `max_history_bytes`, row and blob limits) for the whole bundle before it writes anything, and the refusal names the limit it would exceed.*

## Amendment: format v5 — Scenes (2026-12-11, ADR-0072)

[ADR-0072](0072-scenes.md) bumps `FormatVersion` to 5 with a `scenes` section: each Scene with its name, note and members as Agent refs. The import creates the Scenes after the Agents and remaps the members; a ref the bundle does not carry, or a member that is not a Character NPC (the Butler), fails the import as an invalid bundle. Scenes export unconditionally, like Boards. The section is `omitempty`, so v1 to v4 bundles import unchanged. The import result gains `Scenes` / `scenes`. Which Scene is live is never exported: it is a session snapshot, not campaign data.

## Amendment: a planning thread can hold transcribed speech (2026-12-19, ADR-0074)

The v3 amendment exports threads unconditionally on the premise that a thread is the GM's prep, "not a record of what was said at the table". A Planning Call ([ADR-0074](0074-planning-call.md)) weakens that premise: what is said to the Butler in a call is stored as the thread's `user` messages, and in a call the GM opened to the whole voice channel those are other people's words, transcribed, with no speaker recorded. The format does not change and threads still export unconditionally, so a bundle exported without History can carry such speech. That is accepted for now and stated in the privacy policy. The follow-up is to mark a thread a call wrote to and put it behind the History flag.

## Amendment: format v6 — the open-call mark gates a planning thread (2026-12-19, #800, ADR-0074)

This is the follow-up the amendment above names, and it withdraws that amendment's acceptance: a bundle exported without History no longer carries a thread a call open to the whole voice channel wrote to. [ADR-0074](0074-planning-call.md) (section 6) sets a permanent mark on such a thread, `planning_thread.open_call_speech`, before the call stores its first turn there.

**What v6 adds.** One field on a planning thread, `open_call_speech` (boolean, `omitempty`). Nothing else in the format moves.

**A marked thread travels only with the History flag.** With the flag it is exported whole (title, mark and messages), still inside `campaign.planning_threads` and not under `history`. Without the flag it is left out entirely, its title included, and a Campaign whose threads are all marked writes no `planning_threads` section. The gate is the thread, not the turn: the GM's own typed turns in a marked thread stay behind with it. **Unmarked threads export unconditionally**, as since v3, and the v3 reasoning still holds for them.

**The export reads the mark after the messages.** The export's reads share no snapshot, and an open call can write to a thread for the first time while an export runs. The export therefore lists the threads, reads their messages, and lists the threads once more; the gate, the exported mark and the exported title come from that second listing. Because the call stores the mark before its first turn, every message the export read was preceded by a mark the second listing sees. A thread deleted during the export is left out, and one created during it is not in the bundle. The price is one more list query per export.

**The import restores the mark** inside the import transaction, before it replays the thread's messages, so the destination gates the thread the same way. A mark that cannot be written fails the whole import. The field is honoured whatever `format_version` the bundle states: the import reads no section by version, and gating a thread that carries the mark is the safe reading. The import result gains no counter.

**v1 to v5 bundles import unchanged**, their threads unmarked. **Older readers refuse v6:** a build that knows formats up to v5 rejects a bundle exported by this release with the "format is newer" error, the rule of decision 7. That is why the field comes with a bump although it is `omitempty`: the decoder rejects unknown fields, so without one an older build would fail on a marked thread with a parse error instead of the clear refusal. The bump also marks a change of content: the default export no longer holds every thread.

**Known and accepted.** Threads an open call wrote to before migration 00070 are not marked, because nothing recorded which earlier call was open; they still export without History, and so does such a thread after it was imported from a v5 bundle, until an operator marks it. The mark means "an open call wrote here", not "somebody other than the GM spoke", so it can gate a thread in which only the GM talked. A default export gives no sign that threads were left out; the GM learns it from the badge on the thread and the hint in the export dialog. And the exported file belongs to the GM: a hand-edited bundle can drop the field, and the import then restores the thread unmarked.

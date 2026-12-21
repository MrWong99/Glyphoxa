import assert from "node:assert/strict";
import test from "node:test";

import { OWNERSHIP, PUSH_MODES } from "../scripts/constants.mjs";
import {
  isOwnershipGMPrivate,
  mapActorToDocument,
  mapJournalEntryToDocument,
} from "../scripts/mapper.mjs";

test("isOwnershipGMPrivate fails closed when ownership is missing or below OBSERVER", () => {
  assert.equal(isOwnershipGMPrivate(undefined), true);
  assert.equal(isOwnershipGMPrivate({ default: OWNERSHIP.NONE }), true);
  assert.equal(isOwnershipGMPrivate({ default: OWNERSHIP.LIMITED }), true);
  assert.equal(isOwnershipGMPrivate({ default: OWNERSHIP.OBSERVER }), false);
  assert.equal(isOwnershipGMPrivate({ default: OWNERSHIP.OWNER }), false);
  // INHERIT falls back to parent level.
  assert.equal(isOwnershipGMPrivate({ default: OWNERSHIP.INHERIT }, OWNERSHIP.OBSERVER), false);
  assert.equal(isOwnershipGMPrivate({ default: OWNERSHIP.INHERIT }, OWNERSHIP.NONE), true);
});

test("mapJournalEntryToDocument sorts pages, preserves ownership, and wraps hidden pages as secret blocks", () => {
  const journal = {
    id: "j-thornkeep",
    name: "Thornkeep",
    ownership: { default: OWNERSHIP.OBSERVER },
    pages: [
      {
        id: "p2",
        name: "GM Plot Twist",
        type: "text",
        sort: 200,
        ownership: { default: OWNERSHIP.NONE },
        text: { content: "<p>The baron is a vampire.</p>" },
      },
      {
        id: "p1",
        name: "Public History",
        type: "text",
        sort: 100,
        ownership: { default: OWNERSHIP.INHERIT },
        text: { content: "<p>Built three centuries ago.</p>" },
      },
      {
        id: "p3",
        name: "Map Image",
        type: "image",
        sort: 300,
      },
    ],
  };

  const doc = mapJournalEntryToDocument(journal, { mode: PUSH_MODES.NODE });
  assert.equal(doc.source, "foundry");
  assert.equal(doc.kind, "journal");
  assert.equal(doc.external_id, "j-thornkeep");
  assert.equal(doc.name, "Thornkeep");
  assert.equal(doc.gm_private, false);
  assert.equal(doc.mode, "node");
  assert.ok(doc.body_html.indexOf("Public History") < doc.body_html.indexOf("GM Plot Twist"));
  assert.match(doc.body_html, /<h2>Public History<\/h2>\n<p>Built three centuries ago\.<\/p>/);
  assert.match(
    doc.body_html,
    /<section class="secret"><h2>GM Plot Twist<\/h2>\n<p>The baron is a vampire\.<\/p><\/section>/,
  );
});

test("mapJournalEntryToDocument supports Markdown pages and caps long names to 200 runes", () => {
  const longName = "Ä".repeat(250);
  const journal = {
    id: "j-md",
    name: longName,
    ownership: { default: OWNERSHIP.NONE },
    pages: [
      {
        id: "p1",
        name: "Notes",
        type: "text",
        sort: 1,
        text: { markdown: "Plain **markdown** notes." },
      },
    ],
  };

  const doc = mapJournalEntryToDocument(journal);
  assert.equal(Array.from(doc.name).length, 200);
  assert.equal(doc.gm_private, true);
  assert.equal(doc.mode, "proposal");
  assert.equal(doc.body, "Plain **markdown** notes.");
  assert.equal(doc.body_html, undefined);
});

test("mapActorToDocument maps actor_type, bio/traits, and wraps GM-only notes in secret sections", () => {
  const actor = {
    id: "a-bart",
    name: "Bart the Innkeeper",
    type: "npc",
    ownership: { default: OWNERSHIP.OBSERVER },
    system: {
      details: {
        biography: { value: "<p>Runs the Golden Griffin.</p>" },
        trait: "Gruff but fair.",
        privateNotes: "<p>Secretly works for the thieves guild.</p>",
      },
    },
  };

  const doc = mapActorToDocument(actor, { mode: PUSH_MODES.PROPOSAL });
  assert.equal(doc.source, "foundry");
  assert.equal(doc.kind, "actor");
  assert.equal(doc.external_id, "a-bart");
  assert.equal(doc.actor_type, "npc");
  assert.equal(doc.gm_private, false);
  assert.equal(doc.mode, "proposal");
  assert.match(doc.body_html, /<p>Runs the Golden Griffin\.<\/p>/);
  assert.match(doc.body_html, /<h2>Personality<\/h2>\nGruff but fair\./);
  assert.match(
    doc.body_html,
    /<section class="secret"><h2>GM Notes<\/h2>\n<p>Secretly works for the thieves guild\.<\/p><\/section>/,
  );
});

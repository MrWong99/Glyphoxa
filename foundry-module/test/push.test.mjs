import assert from "node:assert/strict";
import test from "node:test";

import { OWNERSHIP, PUSH_MODES } from "../scripts/constants.mjs";
import { registerSelectivePushHooks, sendSelectedDocument } from "../scripts/push.mjs";

function makeNotify() {
  const log = { info: [], warn: [], error: [] };
  return {
    log,
    notify: {
      info: (m) => log.info.push(m),
      warn: (m) => log.warn.push(m),
      error: (m) => log.error.push(m),
    },
  };
}

const localize = (key, data) => (data ? `${key}:${JSON.stringify(data)}` : key);

test("sendSelectedDocument enforces GM-only gating, config presence, and non-empty body", async () => {
  const pushed = [];
  const journal = {
    id: "j1",
    name: "Tavern Lore",
    ownership: { default: OWNERSHIP.OBSERVER },
    pages: [{ type: "text", name: "Main", text: { content: "<p>Hello</p>" } }],
  };

  // Non-GM player refused.
  const n1 = makeNotify();
  await sendSelectedDocument(journal, "journal", {
    isGM: () => false,
    getClient: () => ({ pushDocument: async (d) => pushed.push(d) }),
    getPushMode: () => PUSH_MODES.PROPOSAL,
    notify: n1.notify,
    localize,
  });
  assert.equal(pushed.length, 0);
  assert.deepEqual(n1.log.warn, ["GLYPHOXA.Notifications.GMOnly"]);

  // Unconfigured client warns cleanly.
  const n2 = makeNotify();
  await sendSelectedDocument(journal, "journal", {
    isGM: () => true,
    getClient: () => null,
    getPushMode: () => PUSH_MODES.PROPOSAL,
    notify: n2.notify,
    localize,
  });
  assert.deepEqual(n2.log.warn, ["GLYPHOXA.Notifications.NotConfigured"]);

  // Empty document warns and does not send.
  const n3 = makeNotify();
  await sendSelectedDocument(
    { id: "j-empty", name: "Blank", pages: [] },
    "journal",
    {
      isGM: () => true,
      getClient: () => ({ pushDocument: async (d) => pushed.push(d) }),
      getPushMode: () => PUSH_MODES.PROPOSAL,
      notify: n3.notify,
      localize,
    },
  );
  assert.equal(pushed.length, 0);
  assert.equal(n3.log.warn.length, 1);
  assert.match(n3.log.warn[0], /EmptyDocument/);
});

test("sendSelectedDocument pushes ONE selected document and reports proposal/created/updated status", async () => {
  const pushed = [];
  const journal = {
    id: "j1",
    name: "Tavern Lore",
    ownership: { default: OWNERSHIP.OBSERVER },
    pages: [{ type: "text", name: "Main", text: { content: "<p>Warm hearth.</p>" } }],
  };

  for (const [status, wantKey, mode] of [
    ["proposed", "SentProposal", PUSH_MODES.PROPOSAL],
    ["created", "SentNodeCreated", PUSH_MODES.NODE],
    ["updated", "SentNodeUpdated", PUSH_MODES.NODE],
  ]) {
    const n = makeNotify();
    await sendSelectedDocument(journal, "journal", {
      isGM: () => true,
      getClient: () => ({
        pushDocument: async (d) => {
          pushed.push(d);
          return { status };
        },
      }),
      getPushMode: () => mode,
      notify: n.notify,
      localize,
    });
    assert.equal(n.log.info.length, 1);
    assert.ok(n.log.info[0].includes(wantKey), `got ${n.log.info[0]}, want ${wantKey}`);
  }
  assert.equal(pushed.length, 3);
  assert.equal(pushed[0].mode, "proposal");
  assert.equal(pushed[1].mode, "node");
});

test("registerSelectivePushHooks wires v13/v14 AppV2 headers and directory context menus strictly for GMs", async () => {
  const registered = new Map();
  const sent = [];
  let gm = true;

  const journalDoc = { id: "j-42", documentName: "JournalEntry", name: "Note" };
  const actorDoc = { id: "a-7", documentName: "Actor", name: "NPC" };

  registerSelectivePushHooks({
    hooks: {
      on(name, fn) {
        registered.set(name, fn);
      },
    },
    isGM: () => gm,
    getJournalById: (id) => (id === "j-42" ? journalDoc : null),
    getActorById: (id) => (id === "a-7" ? actorDoc : null),
    localize,
    onSend: async (doc, kind) => sent.push({ id: doc.id, kind }),
  });

  // AppV2 header controls on JournalEntry and Actor (GM sees button, non-GM does not).
  const headerHook = registered.get("getHeaderControlsApplicationV2");
  assert.ok(headerHook);
  const gmControls = [];
  headerHook({ document: journalDoc }, gmControls);
  assert.equal(gmControls.length, 1);
  assert.equal(gmControls[0].action, "glyphoxa-send");
  gmControls[0].onClick();

  // Duplicate invocation does not add a second button.
  headerHook({ document: journalDoc }, gmControls);
  assert.equal(gmControls.length, 1);

  // Unrelated document type (e.g. Scene/Item) gets no button.
  const itemControls = [];
  headerHook({ document: { id: "i-1", documentName: "Item" } }, itemControls);
  assert.equal(itemControls.length, 0);

  // Non-GM player gets no button.
  gm = false;
  const playerControls = [];
  headerHook({ document: actorDoc }, playerControls);
  assert.equal(playerControls.length, 0);

  // Directory context menu invokes callback only for the single targeted ID
  // (works for both v14 HTMLElement and v13 jQuery-wrapped [HTMLElement]).
  gm = true;
  const ctxOptions = [];
  registered.get("getActorContextOptions")(null, ctxOptions);
  assert.equal(ctxOptions.length, 1);
  assert.equal(ctxOptions[0].condition(), true);
  ctxOptions[0].callback({ dataset: { entryId: "a-7" } });
  ctxOptions[0].callback([{ dataset: { documentId: "a-7" } }]);

  assert.deepEqual(sent, [
    { id: "j-42", kind: "journal" },
    { id: "a-7", kind: "actor" },
    { id: "a-7", kind: "actor" },
  ]);
});

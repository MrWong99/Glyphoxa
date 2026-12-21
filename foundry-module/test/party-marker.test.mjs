import assert from "node:assert/strict";
import test from "node:test";

import { BridgeError } from "../scripts/client.mjs";
import { PartyMarkerSyncController } from "../scripts/party-marker.mjs";

function makeFakeTimers() {
  let nextId = 1;
  const tasks = new Map();
  return {
    setTimeoutFn(fn, ms) {
      const id = nextId++;
      tasks.set(id, { fn, ms });
      return id;
    },
    clearTimeoutFn(id) {
      tasks.delete(id);
    },
    pendingCount() {
      return tasks.size;
    },
    flushAll() {
      const copy = Array.from(tasks.entries());
      tasks.clear();
      for (const [, task] of copy) {
        task.fn();
      }
    },
  };
}

test("PartyMarkerSyncController respects opt-in toggle and GM-only gating", () => {
  const sent = [];
  const timers = makeFakeTimers();
  let enabled = false;
  let responsibleGM = true;

  const ctrl = new PartyMarkerSyncController({
    getClient: () => ({
      setPartyMarker: async (p) => {
        sent.push(p);
        return { session_id: "s1" };
      },
    }),
    isEnabled: () => enabled,
    isResponsibleGM: () => responsibleGM,
    getPartyTokenConfig: () => ({ partyTokenActorId: "", partyTokenName: "Party" }),
    ...timers,
  });

  const scene = { id: "sc1", active: true, width: 1000, height: 1000, grid: { size: 100 }, tokens: [] };

  // Disabled -> sends nothing.
  ctrl.handleSceneActive(scene, { immediate: true });
  assert.equal(sent.length, 0);

  // Enabled but not responsible GM -> sends nothing.
  enabled = true;
  responsibleGM = false;
  ctrl.handleSceneActive(scene, { immediate: true });
  assert.equal(sent.length, 0);

  // Enabled and responsible GM -> sends scene external_id.
  responsibleGM = true;
  ctrl.handleSceneActive(scene, { immediate: true });
  assert.deepEqual(sent, [{ externalSource: "foundry", externalId: "sc1" }]);
});

test("PartyMarkerSyncController debounces rapid token moves and deduplicates identical payloads", async () => {
  const sent = [];
  const timers = makeFakeTimers();

  const ctrl = new PartyMarkerSyncController({
    getClient: () => ({
      setPartyMarker: async (p) => {
        sent.push(p);
        return { session_id: "s1", ...p };
      },
    }),
    isEnabled: () => true,
    isResponsibleGM: () => true,
    getPartyTokenConfig: () => ({ partyTokenActorId: "", partyTokenName: "Party" }),
    getDebounceMs: () => 500,
    ...timers,
  });

  const scene = { id: "sc1", active: true, width: 1000, height: 1000, padding: 0, grid: { size: 100 } };
  const partyToken = { name: "Party", x: 150, y: 250, width: 1, height: 1, parent: scene };
  const goblinToken = { name: "Goblin", x: 150, y: 250, width: 1, height: 1, parent: scene };

  // Non-movement update and non-party token are ignored.
  ctrl.handleTokenUpdate(partyToken, { elevation: 10 });
  ctrl.handleTokenUpdate(goblinToken, { x: 200, y: 300 });
  assert.equal(timers.pendingCount(), 0);

  // Rapid movement drags coalesce into ONE debounced request with final coordinates.
  ctrl.handleTokenUpdate({ ...partyToken, x: 100, y: 100 }, { x: 100, y: 100 });
  ctrl.handleTokenUpdate({ ...partyToken, x: 250, y: 350 }, { x: 250, y: 350 });
  ctrl.handleTokenUpdate({ ...partyToken, x: 450, y: 750 }, { x: 450, y: 750 });
  assert.equal(timers.pendingCount(), 1);
  assert.equal(sent.length, 0);

  timers.flushAll();
  await Promise.resolve();
  assert.deepEqual(sent, [{ externalSource: "foundry", externalId: "sc1", x: 0.5, y: 0.8 }]);

  // Identical payload is deduplicated.
  ctrl.handleTokenUpdate({ ...partyToken, x: 450, y: 750 }, { x: 450, y: 750 });
  timers.flushAll();
  await Promise.resolve();
  assert.equal(sent.length, 1);

  // Explicit syncNow bypasses deduplication.
  scene.tokens = [{ ...partyToken, x: 450, y: 750 }];
  await ctrl.syncNow(scene);
  assert.equal(sent.length, 2);
});

test("PartyMarkerSyncController handles 409 no_active_session and 404 map_not_found quietly", async () => {
  const quiet = [];
  const errors = [];

  for (const code of ["no_active_session", "map_not_found"]) {
    const ctrl = new PartyMarkerSyncController({
      getClient: () => ({
        setPartyMarker: async () => {
          throw new BridgeError("expected quiet error", { status: code === "no_active_session" ? 409 : 404, code });
        },
      }),
      isEnabled: () => true,
      isResponsibleGM: () => true,
      getPartyTokenConfig: () => ({ partyTokenActorId: "", partyTokenName: "" }),
      onQuietNotice: (c) => quiet.push(c),
      onError: (e) => errors.push(e),
    });

    await ctrl.syncNow({ id: "sc1", active: true, width: 1000, height: 1000 });
  }

  assert.deepEqual(quiet, ["no_active_session", "map_not_found"]);
  assert.equal(errors.length, 0);
});

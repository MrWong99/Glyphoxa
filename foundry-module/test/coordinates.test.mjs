import assert from "node:assert/strict";
import test from "node:test";

import { MODULE_ID } from "../scripts/constants.mjs";
import {
  findPartyTokenOnScene,
  isPartyToken,
  normalizeTokenPosition,
  sceneExternalId,
  sceneRect,
} from "../scripts/coordinates.mjs";

test("sceneRect matches internal/foundry/maps.go padding and reciprocal arithmetic", () => {
  // Exact 2100px scene on 75px grid edge case noted in internal/foundry/maps.go.
  const scene = {
    width: 2100,
    height: 1500,
    padding: 0.25,
    grid: { size: 75 },
    background: { offsetX: 10, offsetY: -5 },
  };
  const rect = sceneRect(scene);
  assert.ok(rect);
  const inv = 1 / 75;
  assert.equal(rect.originX, Math.ceil(0.25 * 2100 * inv) * 75 - 10);
  assert.equal(rect.originY, Math.ceil(0.25 * 1500 * inv) * 75 - -5);
  assert.equal(rect.width, 2100);
  assert.equal(rect.height, 1500);
});

test("normalizeTokenPosition computes token center relative to padded scene rectangle", () => {
  const scene = {
    width: 2000,
    height: 1000,
    padding: 0.25, // 500px X pad, 250px -> ceil(2.5)*100 = 300px Y pad
    grid: { size: 100 },
  };
  // 1x1 token whose center lands exactly at scene center (originX + 1000, originY + 500):
  // originX = 500, originY = 300 -> center = (1500, 800) -> top-left = (1450, 750)
  const pos = normalizeTokenPosition(scene, { x: 1450, y: 750, width: 1, height: 1 });
  assert.deepEqual(pos, { x: 0.5, y: 0.5 });

  // 2x2 large token at top-left of scene rectangle (originX=500, originY=300):
  // center = (600, 400) -> (100/2000, 100/1000) = (0.05, 0.1)
  const large = normalizeTokenPosition(scene, { x: 500, y: 300, width: 2, height: 2 });
  assert.deepEqual(large, { x: 0.05, y: 0.1 });

  // Token dragged into canvas padding clamps cleanly to [0, 1] without -0.
  const clamped = normalizeTokenPosition(scene, { x: 0, y: 5000, width: 1, height: 1 });
  assert.deepEqual(clamped, { x: 0, y: 1 });
  assert.ok(!Object.is(clamped.x, -0));

  // Invalid scene or non-finite coordinates yield null.
  assert.equal(normalizeTokenPosition({ width: 0, height: 1000 }, { x: 10, y: 10 }), null);
  assert.equal(normalizeTokenPosition(scene, { x: Number.NaN, y: 10 }), null);
});

test("sceneExternalId supports single-level v13 scenes and multi-level v14 scenes", () => {
  assert.equal(sceneExternalId({ id: "sceneA" }), "sceneA");
  const multi = {
    id: "sceneB",
    levels: [{ id: "lvl0" }, { id: "lvl1" }],
  };
  // Primary level uses bare scene ID (matches internal/foundry/maps.go).
  assert.equal(sceneExternalId(multi, "lvl0"), "sceneB");
  // Secondary level uses "<sceneId>:<levelId>".
  assert.equal(sceneExternalId(multi, "lvl1"), "sceneB:lvl1");
  // Reads scene.activeLevel.id automatically on v14.
  assert.equal(sceneExternalId({ ...multi, activeLevel: { id: "lvl1" } }), "sceneB:lvl1");
});

test("isPartyToken and findPartyTokenOnScene respect flag > actorId > name priority", () => {
  const flagged = { name: "Scout", actorId: "a1", flags: { [MODULE_ID]: { isPartyToken: true } } };
  const byActor = { name: "Heroes", actorId: "party-actor" };
  const byName = { name: "The Party", actorId: "a2" };

  assert.equal(isPartyToken(flagged, { partyTokenActorId: "other", partyTokenName: "Other" }), true);
  assert.equal(isPartyToken(byActor, { partyTokenActorId: "party-actor", partyTokenName: "Other" }), true);
  // When actorId is configured, name alone does not match.
  assert.equal(isPartyToken(byName, { partyTokenActorId: "party-actor", partyTokenName: "The Party" }), false);
  // Case-insensitive name match when actorId is unset.
  assert.equal(isPartyToken(byName, { partyTokenName: "the party" }), true);

  const scene = { tokens: new Map([["t1", byName], ["t2", byActor]]) };
  assert.equal(findPartyTokenOnScene(scene, { partyTokenActorId: "party-actor" }), byActor);
  assert.equal(findPartyTokenOnScene(scene, { partyTokenName: "the party" }), byName);
  assert.equal(findPartyTokenOnScene(scene, { partyTokenName: "Missing" }), null);
});

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

const MODULE_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function flattenKeys(obj, prefix = "") {
  const keys = [];
  for (const [k, v] of Object.entries(obj)) {
    const full = prefix ? `${prefix}.${k}` : k;
    if (v && typeof v === "object" && !Array.isArray(v)) {
      keys.push(...flattenKeys(v, full));
    } else {
      keys.push(full);
    }
  }
  return keys.sort();
}

test("module.json is valid for Foundry VTT v13 and v14 and all referenced files exist", () => {
  const manifestPath = path.join(MODULE_ROOT, "module.json");
  const manifest = JSON.parse(fs.readFileSync(manifestPath, "utf8"));

  assert.equal(manifest.id, "glyphoxa-bridge");
  assert.match(manifest.id, /^[a-z0-9-]+$/);
  assert.equal(manifest.compatibility?.minimum, "13");
  assert.equal(manifest.compatibility?.verified, "14");
  assert.ok(Array.isArray(manifest.esmodules) && manifest.esmodules.length > 0);
  assert.ok(Array.isArray(manifest.styles) && manifest.styles.length > 0);
  assert.ok(Array.isArray(manifest.languages) && manifest.languages.length >= 2);
  assert.match(manifest.manifest, /^https:\/\//);

  for (const rel of [...manifest.esmodules, ...manifest.styles, ...manifest.languages.map((l) => l.path)]) {
    const abs = path.join(MODULE_ROOT, rel);
    assert.ok(fs.existsSync(abs), `referenced file missing: ${rel}`);
  }
});

test("EN and DE localization catalogs have identical key sets", () => {
  const en = JSON.parse(fs.readFileSync(path.join(MODULE_ROOT, "lang/en.json"), "utf8"));
  const de = JSON.parse(fs.readFileSync(path.join(MODULE_ROOT, "lang/de.json"), "utf8"));

  assert.deepEqual(flattenKeys(de), flattenKeys(en));
});

test("Foundry AI Content Policy compliance: no auto-collection hooks and bearer token is user-scoped", () => {
  const scriptsDir = path.join(MODULE_ROOT, "scripts");
  const files = fs.readdirSync(scriptsDir).filter((f) => f.endsWith(".mjs"));
  const forbiddenHooks = [
    "createJournalEntry",
    "updateJournalEntry",
    "createActor",
    "updateActor",
  ];

  for (const file of files) {
    const src = fs.readFileSync(path.join(scriptsDir, file), "utf8");
    for (const hook of forbiddenHooks) {
      assert.ok(
        !src.includes(`"${hook}"`) && !src.includes(`'${hook}'`),
        `${file} must not register automatic document hook ${hook} (Foundry AI Content Policy)`,
      );
    }
  }

  // Bearer token MUST be stored in scope "user" (never "world") so players
  // cannot read the GM's glx_ secret from game.data.settings.
  const settingsSrc = fs.readFileSync(path.join(scriptsDir, "settings.mjs"), "utf8");
  const tokenBlock = settingsSrc.match(/BEARER_TOKEN,\s*\{[\s\S]*?\}/);
  assert.ok(tokenBlock, "BEARER_TOKEN registration block not found in settings.mjs");
  assert.match(tokenBlock[0], /scope:\s*"user"/);
  assert.match(tokenBlock[0], /config:\s*false/);
});

test("README records package listing decision and code attestation owner (#730)", () => {
  const readme = fs.readFileSync(path.join(MODULE_ROOT, "README.md"), "utf8");
  assert.match(readme, /manifest[- ]URL only/i);
  assert.match(readme, /MrWong99/);
  assert.match(readme, /AI Content Policy/i);
});

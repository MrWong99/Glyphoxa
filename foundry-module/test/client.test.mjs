import assert from "node:assert/strict";
import test from "node:test";

import { BridgeError, GlyphoxaBridgeClient, normalizeBaseUrl } from "../scripts/client.mjs";

function mockResponse(status, body, headers = {}) {
  const hdr = new Map(Object.entries(headers).map(([k, v]) => [k.toLowerCase(), v]));
  return {
    ok: status >= 200 && status < 300,
    status,
    headers: { get: (k) => hdr.get(k.toLowerCase()) ?? null },
    text: async () => (body === undefined ? "" : JSON.stringify(body)),
  };
}

test("normalizeBaseUrl validates protocol and trims trailing slashes", () => {
  assert.equal(normalizeBaseUrl("https://glyphoxa.example.com/"), "https://glyphoxa.example.com");
  assert.equal(normalizeBaseUrl("  http://localhost:8080/sub/// "), "http://localhost:8080/sub");
  assert.equal(normalizeBaseUrl("https://glyphoxa.example.com/?foo=1#bar"), "https://glyphoxa.example.com");

  for (const bad of ["", "   ", "not-a-url", "javascript:alert(1)", "file:///etc/passwd"]) {
    assert.throws(() => normalizeBaseUrl(bad), (err) => err instanceof BridgeError && err.code === "invalid_base_url");
  }
});

test("pair calls POST /api/bridge/v1/pair without Authorization and with credentials=omit", async () => {
  const calls = [];
  const client = new GlyphoxaBridgeClient({
    baseUrl: "https://glyphoxa.example.com/",
    fetchImpl: async (url, init) => {
      calls.push({ url, init });
      return mockResponse(200, {
        token: "glx_abcdefghijklmnopqrstuvwxyz0123456789",
        token_id: "tok-1",
        campaign_id: "camp-1",
        name: "Foundry GM",
        visibility: "gm",
        scopes: ["map:write", "kg:write"],
      });
    },
  });

  const res = await client.pair(" ABCD-EFGH-JKLM ");
  assert.equal(res.token, "glx_abcdefghijklmnopqrstuvwxyz0123456789");
  assert.equal(calls.length, 1);
  assert.equal(calls[0].url, "https://glyphoxa.example.com/api/bridge/v1/pair");
  assert.equal(calls[0].init.method, "POST");
  assert.equal(calls[0].init.credentials, "omit");
  assert.equal(calls[0].init.headers.Authorization, undefined);
  assert.deepEqual(JSON.parse(calls[0].init.body), { code: "ABCD-EFGH-JKLM" });
});

test("getStatus sends Bearer token and parses rate-limit Retry-After errors", async () => {
  const calls = [];
  const client = new GlyphoxaBridgeClient({
    baseUrl: "https://glyphoxa.example.com",
    token: "glx_1234567890abcdef",
    fetchImpl: async (url, init) => {
      calls.push({ url, init });
      return mockResponse(429, { error: "rate_limited", message: "slow down" }, { "Retry-After": "12" });
    },
  });

  await assert.rejects(
    () => client.getStatus(),
    (err) => err instanceof BridgeError && err.status === 429 && err.code === "rate_limited" && err.retryAfterSeconds === 12,
  );
  assert.equal(calls[0].url, "https://glyphoxa.example.com/api/bridge/v1/status");
  assert.equal(calls[0].init.headers.Authorization, "Bearer glx_1234567890abcdef");
  assert.equal(calls[0].init.credentials, "omit");
});

test("setPartyMarker emits exact PR #847 JSON schema and validates coordinates", async () => {
  const bodies = [];
  const client = new GlyphoxaBridgeClient({
    baseUrl: "https://glyphoxa.example.com",
    token: "glx_1234567890abcdef",
    fetchImpl: async (_url, init) => {
      bodies.push(JSON.parse(init.body));
      return mockResponse(200, { session_id: "sess-1", map_id: "map-1", x: 0.5, y: 0.25 });
    },
  });

  await client.setPartyMarker({ externalId: "scene123", x: 0.5, y: 0.25 });
  assert.deepEqual(bodies[0], {
    external_source: "foundry",
    external_id: "scene123",
    x: 0.5,
    y: 0.25,
  });

  await client.setPartyMarker({ clear: true });
  assert.deepEqual(bodies[1], { clear: true });

  await assert.rejects(
    () => client.setPartyMarker({ externalId: "scene123", x: 0.5 }),
    (err) => err instanceof BridgeError && err.code === "invalid_coordinates",
  );
  await assert.rejects(
    () => client.setPartyMarker({ externalId: "scene123", x: 1.5, y: 0.5 }),
    (err) => err instanceof BridgeError && err.code === "invalid_coordinates",
  );
  await assert.rejects(
    () => client.setPartyMarker({}),
    (err) => err instanceof BridgeError && err.code === "missing_map",
  );
});

test("pushDocument emits exact PR #847 JSON schema and rejects missing/non-glx tokens", async () => {
  const bodies = [];
  const client = new GlyphoxaBridgeClient({
    baseUrl: "https://glyphoxa.example.com",
    token: "glx_1234567890abcdef",
    fetchImpl: async (url, init) => {
      assert.equal(url, "https://glyphoxa.example.com/api/bridge/v1/documents");
      assert.equal(init.credentials, "omit");
      bodies.push(JSON.parse(init.body));
      return mockResponse(202, { status: "proposed", proposal_kind: "node", external_id: "j1" });
    },
  });

  const res = await client.pushDocument({
    kind: "journal",
    external_id: "j1",
    name: "Thornkeep",
    body_html: "<p>Ancient ruins</p>",
    gm_private: true,
    mode: "proposal",
  });
  assert.equal(res.status, "proposed");
  assert.deepEqual(bodies[0], {
    source: "foundry",
    kind: "journal",
    external_id: "j1",
    name: "Thornkeep",
    gm_private: true,
    mode: "proposal",
    body_html: "<p>Ancient ruins</p>",
  });

  const badClient = new GlyphoxaBridgeClient({
    baseUrl: "https://glyphoxa.example.com",
    token: "not-a-glx-token",
    fetchImpl: async () => mockResponse(200, {}),
  });
  await assert.rejects(
    () => badClient.pushDocument({ kind: "journal", external_id: "j1", name: "X" }),
    (err) => err instanceof BridgeError && err.code === "missing_token",
  );
});

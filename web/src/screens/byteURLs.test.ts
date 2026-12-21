import { describe, expect, it } from "vitest";
import { create } from "@bufbuild/protobuf";

import { HighlightSchema, MapSchema, NodeSchema } from "@gen/glyphoxa/management/v1/management_pb";
import { mapImageURL } from "@/screens/campaign/mapImage";
import { portraitURL } from "@/screens/campaign/NodePortrait";
import { highlightMediaURL } from "@/screens/session/highlightMedia";
import { themeAssetURL } from "@/lib/theme";

// The byte mounts (an <img>/<audio> cannot speak Connect) take the Campaign
// Scope as ?campaign= (#692): each URL names the campaign its entity belongs
// to, so the server resolves it there and not in whatever campaign is ambient.

describe("byte URLs carry the campaign", () => {
  it("a portrait names its node's campaign", () => {
    const node = create(NodeSchema, { id: "n1", campaignId: "camp-a" });
    expect(portraitURL(node)).toBe("/api/v1/knowledge/nodes/n1/portrait?v=0&campaign=camp-a");
  });

  it("a map image names the campaign it is shown in", () => {
    const map = create(MapSchema, { id: "m1" });
    expect(mapImageURL(map, "camp-a")).toBe("/api/v1/maps/m1/image?v=0&campaign=camp-a");
  });

  it("a highlight's clip, image and sound name its campaign", () => {
    const h = create(HighlightSchema, { id: "h1", campaignId: "camp-a" });
    expect(highlightMediaURL(h, "clip")).toBe("/api/v1/highlights/h1/clip?campaign=camp-a");
    expect(highlightMediaURL(h, "image")).toBe("/api/v1/highlights/h1/image?campaign=camp-a");
    expect(highlightMediaURL(h, "sound")).toBe("/api/v1/highlights/h1/sound?campaign=camp-a");
  });

  it("outside a Campaign Scope the URLs stay as they were", () => {
    expect(portraitURL(create(NodeSchema, { id: "n1" }))).toBe("/api/v1/knowledge/nodes/n1/portrait?v=0");
    expect(mapImageURL(create(MapSchema, { id: "m1" }))).toBe("/api/v1/maps/m1/image?v=0");
    expect(highlightMediaURL(create(HighlightSchema, { id: "h1" }), "clip")).toBe("/api/v1/highlights/h1/clip");
  });

  it("escapes the id it is handed", () => {
    const node = create(NodeSchema, { id: "n1", campaignId: "a&b" });
    expect(portraitURL(node)).toBe("/api/v1/knowledge/nodes/n1/portrait?v=0&campaign=a%26b");
    expect(themeAssetURL("t1", "app", { campaignId: "a&b" })).toBe("/api/v1/themes/t1/assets/app?campaign=a%26b");
  });

  it("a theme wallpaper asset carries ?campaign= for Campaign Guests and optional cache-busting ?v=", () => {
    expect(themeAssetURL("theme-1", "app", { campaignId: "camp-a" })).toBe(
      "/api/v1/themes/theme-1/assets/app?campaign=camp-a",
    );
    expect(themeAssetURL("theme-1", "session", { version: "abc123", campaignId: "camp-a" })).toBe(
      "/api/v1/themes/theme-1/assets/session?v=abc123&campaign=camp-a",
    );
    expect(themeAssetURL("theme-1", "planning")).toBe("/api/v1/themes/theme-1/assets/planning");
  });
});

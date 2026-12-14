// Tests for the graph diagram's framing: that a settled layout USES the stage it was
// given, and that "Fit" always actually fits.
//
// This is the seam worth testing because the failure it prevents is invisible to every
// other check. Both bugs it pins down shipped through a clean build and a clean type
// check: the graph settled into a box a third the size of the one on screen (the
// animation loop was closed over the stage's seed width, so it simulated and framed
// against 760x475 forever), and "Fit" on a large graph stopped at a zoom floor that
// still didn't fit, so the button visibly did nothing. Neither is expressible as a
// snapshot; both are arithmetic about a bounding box, which is what this file asserts.

import test from "node:test";
import assert from "node:assert/strict";
import {
  ALPHA_MIN,
  FIT_PAD,
  FIT_MIN_ZOOM,
  MAX_ZOOM,
  bounds,
  buildLayout,
  fitView,
  step,
  type GraphEdge,
  type GraphNode,
  type Layout,
} from "./graph";

// The real stage on the agent detail page: the content column's width cap is dropped
// there, so on an external monitor the stage is well over a thousand pixels wide
// against a height capped at 780.
const W = 1420;
const H = 780;

function node(id: string, label = "Thing", nodeType = ""): GraphNode {
  return {
    nodeId: id,
    label,
    nodeType,
    properties: {},
    updatedAt: "2026-08-04T00:00:00Z",
    metadata: {},
  };
}

function edge(id: string, from: string, to: string): GraphEdge {
  return {
    edgeId: id,
    sourceNodeId: from,
    targetNodeId: to,
    relationshipType: "KNOWS",
    properties: {},
    updatedAt: "2026-08-04T00:00:00Z",
    metadata: {},
  };
}

// A hub with `leaves` leaves, plus a second component, which is the shape most agent
// graphs actually have.
function sample(leaves: number): { nodes: GraphNode[]; edges: GraphEdge[] } {
  const nodes = [node("hub", "Person"), node("far-a", "Topic"), node("far-b", "Topic")];
  const edges = [edge("e-far", "far-a", "far-b")];
  for (let i = 0; i < leaves; i++) {
    nodes.push(node(`leaf-${i}`, i % 2 ? "Topic" : "Fact"));
    edges.push(edge(`e-${i}`, "hub", `leaf-${i}`));
  }
  return { nodes, edges };
}

// settle runs the simulation to rest the way the component does, against one fixed
// stage size for every frame.
function settle(nodes: GraphNode[], edges: GraphEdge[], w: number, h: number): Layout {
  const layout = buildLayout(nodes, edges, null, w, h);
  let frames = 0;
  while (layout.alpha > ALPHA_MIN && frames < 2000) {
    step(layout, w, h);
    frames++;
  }
  return layout;
}

test("a settled layout is shaped like the stage, not like a disc in it", () => {
  const { nodes, edges } = sample(14);
  const layout = settle(nodes, edges, W, H);
  const b = bounds(layout.nodes)!;
  const aspect = (b.maxX - b.minX) / (b.maxY - b.minY);

  // Isotropic gravity settled into a disc (aspect ~1), and a disc fitted into a 1.8:1
  // stage can only ever use the short axis: the two side bands were dead space no
  // amount of framing could reclaim. The blob must come out wider than tall, in the
  // direction the stage is long.
  // The stage is 1.82:1; the settled blob should be within reach of that, not the ~1.0
  // a disc gives.
  assert.ok(
    aspect > 1.6,
    `expected the layout to spread along the stage's long axis, got aspect ${aspect.toFixed(2)}`,
  );
  // And not overshoot it into a line.
  assert.ok(aspect < 2.2, `expected a shaped blob, not a smear: aspect ${aspect.toFixed(2)}`);
});

test("fitting a settled layout fills the stage on both axes and centers it", () => {
  const { nodes, edges } = sample(14);
  const layout = settle(nodes, edges, W, H);
  const b = bounds(layout.nodes)!;
  const v = fitView(b, W, H);

  // Screen-space box after the view transform, which is what the viewer sees.
  const x0 = b.minX * v.k + v.x;
  const x1 = b.maxX * v.k + v.x;
  const y0 = b.minY * v.k + v.y;
  const y1 = b.maxY * v.k + v.y;

  // Centered: equal margin either side, on both axes. The regression this pins down
  // put the graph in the TOP-LEFT corner, which is what framing to a stale, smaller
  // stage looks like, so the assertion is on the margins being equal, not merely on
  // the graph being inside the stage.
  assert.ok(Math.abs(x0 - (W - x1)) < 1, `left ${x0.toFixed(1)} vs right ${(W - x1).toFixed(1)}`);
  assert.ok(Math.abs(y0 - (H - y1)) < 1, `top ${y0.toFixed(1)} vs bottom ${(H - y1).toFixed(1)}`);

  // Inside the stage, with the padding respected.
  assert.ok(x0 >= FIT_PAD - 1 && x1 <= W - FIT_PAD + 1, "overflows horizontally");
  assert.ok(y0 >= FIT_PAD - 1 && y1 <= H - FIT_PAD + 1, "overflows vertically");

  // And genuinely using the room: the tight axis must come within a hair of the
  // padding, and the other must not be left as a pair of wide empty bands.
  const usedX = (x1 - x0) / (W - FIT_PAD * 2);
  const usedY = (y1 - y0) / (H - FIT_PAD * 2);
  assert.ok(Math.max(usedX, usedY) > 0.99, "the fit left slack on both axes");
  // A disc in this stage could only ever reach ~55% of the long axis. Anything near
  // that number is the empty-side-bands regression coming back.
  assert.ok(
    Math.min(usedX, usedY) > 0.85,
    `expected both axes used, got ${(usedX * 100) | 0}% x ${(usedY * 100) | 0}%`,
  );
});

test("fit against the stage on screen, not the seed size, decides where the graph sits", () => {
  // The bug, reproduced as arithmetic: the layout settles against the real stage, but
  // the framing is computed for the 760x475 box the component starts at before it has
  // measured itself. The graph lands in the top-left of the stage the viewer is
  // looking at, which is exactly what was reported.
  const { nodes, edges } = sample(14);
  const layout = settle(nodes, edges, W, H);
  const b = bounds(layout.nodes)!;

  const stale = fitView(b, 760, 475);
  const staleCx = ((b.minX + b.maxX) / 2) * stale.k + stale.x;
  const staleCy = ((b.minY + b.maxY) / 2) * stale.k + stale.y;
  assert.ok(staleCx < W / 2 - 100, "the stale fit is the top-left symptom");
  assert.ok(staleCy < H / 2 - 100, "the stale fit is the top-left symptom");

  const live = fitView(b, W, H);
  const liveCx = ((b.minX + b.maxX) / 2) * live.k + live.x;
  const liveCy = ((b.minY + b.maxY) / 2) * live.k + live.y;
  assert.ok(Math.abs(liveCx - W / 2) < 1, "a live fit centers horizontally");
  assert.ok(Math.abs(liveCy - H / 2) < 1, "a live fit centers vertically");
});

test("fit fits a graph too big for the manual zoom floor", () => {
  // A wide graph needs a zoom well under the 0.2 floor the wheel and the ± buttons
  // hold. Clamping the fit there left a chunk of the graph off-stage while the button
  // reported success, which reads as "Fit does nothing".
  const b = { minX: 0, minY: 0, maxX: 40_000, maxY: 20_000 };
  const v = fitView(b, W, H);

  assert.ok(v.k < 0.2, `expected the fit to go below the manual floor, got ${v.k}`);
  assert.ok(v.k >= FIT_MIN_ZOOM, "and not below the fit floor");
  assert.ok(b.maxX * v.k + v.x <= W - FIT_PAD + 1, "the whole graph is on stage");
  assert.ok(b.maxY * v.k + v.y <= H - FIT_PAD + 1, "the whole graph is on stage");
});

test("fit does not magnify a single node past legibility", () => {
  const layout = settle([node("only")], [], W, H);
  const v = fitView(bounds(layout.nodes)!, W, H);
  assert.equal(v.k, MAX_ZOOM);
});

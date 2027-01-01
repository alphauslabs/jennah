// Client-side shapes for an agent's graph memory, plus the pure layout math
// behind the diagram view of it (see components/GraphCanvas).
//
// The layout is a small force simulation rather than a graph library: the
// console ships four runtime dependencies, and the inspector never draws more
// than a few hundred nodes, which is well inside what a naive O(n²) repulsion
// pass can do in a frame. Everything here is deterministic: positions are
// seeded from a hash of the node id, never from Math.random, so the same page
// of memory always lays out the same way and a 5-second poll doesn't reshuffle
// the picture.
//
// Safe to import from client components (no "server-only").

// GraphNode / GraphEdge mirror the graph sections of lib/backend's
// MemoryInspection, in the camelCase shape the BFF route already normalizes to.
//
// `properties` and `metadata` are two different things and are kept apart here for
// the same reason the views label them apart: `properties` is the free-form payload
// the row carries and cannot be filtered on at all, `metadata` is its flat, filterable
// index. The diagram view uses neither; the list view renders both.
export interface GraphNode {
  nodeId: string;
  label: string;
  // The entity CLASS. See MemoryGraphNode in lib/backend: it is NOT the label,
  // which is the entity's name.
  nodeType: string;
  properties: Record<string, unknown>;
  updatedAt: string;
  metadata: Record<string, string>;
}

export interface GraphEdge {
  edgeId: string;
  sourceNodeId: string;
  targetNodeId: string;
  relationshipType: string;
  properties: Record<string, unknown>;
  updatedAt: string;
  metadata: Record<string, string>;
}

// SimNode is one node under simulation. `real` is false for a ghost: an
// endpoint referenced by a loaded edge whose node hasn't been loaded (nodes and
// edges page independently, so this is common). Ghosts are drawn faintly rather
// than dropped, because silently discarding them would make the diagram
// under-report the stored graph.
export interface SimNode {
  id: string;
  label: string;
  real: boolean;
  degree: number;
  r: number;
  x: number;
  y: number;
  vx: number;
  vy: number;
  // fx/fy pin a node in place (set by dragging). null means free.
  fx: number | null;
  fy: number | null;
}

export interface SimEdge {
  id: string;
  source: SimNode;
  target: SimNode;
  type: string;
  // curve offsets parallel edges between the same pair so they don't overlap.
  // 0 for a lone edge.
  curve: number;
}

export interface Layout {
  nodes: SimNode[];
  edges: SimEdge[];
  byId: Map<string, SimNode>;
  alpha: number;
  // Ghost endpoints drawn (nodes referenced by an edge but not loaded).
  ghosts: number;
  // Rows deliberately not drawn because the diagram caps how much it renders.
  hiddenNodes: number;
  hiddenEdges: number;
}

// Render caps. Past a few hundred nodes a force layout stops communicating
// anything anyway, and the frame cost of the O(n²) pass starts to show, so the
// diagram draws a bounded prefix and says how much it left out.
export const MAX_NODES = 300;
const MAX_GHOSTS = 150;

// Simulation constants, tuned against LINK_DIST as the unit of scale.
const LINK_DIST = 110;
const LINK_STRENGTH = 0.3;
const REPULSION = 22_000;
const MIN_DIST = 18;
const GRAVITY = 0.022;
// Widest squash the layout will apply. Past this, links get long enough horizontally
// that the diagram reads as a smear rather than a graph, so an unusually wide stage
// keeps some side margin instead of chasing every last pixel.
const MAX_SQUASH = 2.4;
// The springs and the overlap pass both work in real space and pull the ellipse back
// toward a disc, so the squash that comes out is consistently a bit rounder than the
// one asked for. Measured across hub, chain, island and dense graphs, the settled
// aspect lands ~10% short, so the ask is raised to land on the stage instead of
// short of it.
const SQUASH_DILUTION = 1.12;
const VELOCITY_DECAY = 0.6;
const ALPHA_DECAY = 0.022;
export const ALPHA_MIN = 0.004;

const TAU = Math.PI * 2;

// hashString is a stable 32-bit FNV-1a-ish hash. Used for both layout seeding
// and label coloring, so both are reproducible across reloads and machines.
export function hashString(s: string): number {
  let h = 0x811c9dc5;
  for (let i = 0; i < s.length; i++) {
    h ^= s.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return h >>> 0;
}

// labelColors maps a node label to a stable fill/stroke/ink triple, so every
// `Person` node is the same color as every other one on every render. Hues are
// spread over the wheel but pinned to one saturation/lightness pair, which
// keeps a dozen node types distinguishable without any of them shouting.
export function labelColors(label: string): {
  fill: string;
  stroke: string;
  ink: string;
} {
  if (!label) {
    return {
      fill: "var(--graph-fallback-fill, #f1f3f6)",
      stroke: "var(--graph-fallback-stroke, #aab1bb)",
      ink: "var(--graph-fallback-ink, #4b5563)",
    };
  }
  const hue = hashString(label) % 360;
  return {
    fill: `hsl(${hue} 58% var(--graph-node-fill-l, 93%))`,
    stroke: `hsl(${hue} 48% var(--graph-node-stroke-l, 46%))`,
    ink: `hsl(${hue} 55% var(--graph-node-ink-l, 26%))`,
  };
}

// seedPos places a never-before-seen node deterministically, scattered around
// the canvas center on a hash-indexed ring so the first frame isn't a pile.
// The ring is an ellipse with the stage's proportions (`sx`), matching where the
// simulation is going to put things anyway, so the first painted frame is already
// the right shape rather than a disc that visibly stretches.
function seedPos(
  id: string,
  cx: number,
  cy: number,
  sx: number,
): { x: number; y: number } {
  const h = hashString(id);
  const angle = ((h % 4096) / 4096) * TAU;
  const radius = 60 + (((h >>> 12) % 256) / 256) * 220;
  return { x: cx + Math.cos(angle) * radius * sx, y: cy + Math.sin(angle) * radius };
}

// nodeRadius grows with degree so hubs read as hubs, with a hard ceiling so one
// very connected node can't swallow the canvas.
function nodeRadius(degree: number, real: boolean): number {
  if (!real) return 11;
  return 15 + Math.min(11, Math.sqrt(degree) * 3.2);
}

// pairKey is the direction-independent key for a node pair, used to detect
// parallel edges that need fanning apart.
function pairKey(a: string, b: string): string {
  // Separated by an escaped NUL, which cannot occur in an id. Written as an escape
  // rather than as the raw byte it used to be: a literal NUL makes git classify this
  // whole file as binary, so every diff of it came out as "Bin 14841 -> 18919 bytes"
  // and grep skipped it. Same string at runtime.
  return a < b ? `${a}\u0000${b}` : `${b}\u0000${a}`;
}

// buildLayout turns one page of nodes and edges into a simulation state,
// carrying positions over from `prev` by node id. Carrying positions is what
// makes the live poll tolerable: an unchanged graph re-renders in place, and
// only genuinely new nodes move.
//
// A new node is seeded next to an already-placed neighbor when it has one, so
// an arriving node slides in beside what it connects to instead of flying in
// from a hash-random spot on the far side of the canvas.
export function buildLayout(
  rawNodes: GraphNode[],
  rawEdges: GraphEdge[],
  prev: Map<string, SimNode> | null,
  width: number,
  height: number,
): Layout {
  const cx = width / 2;
  const cy = height / 2;

  const kept = rawNodes.slice(0, MAX_NODES);
  const hiddenNodes = rawNodes.length - kept.length;
  // Every loaded node id, including ones the cap dropped: an edge pointing at a
  // dropped node is hidden, not dangling, and must not be drawn as a ghost.
  const loaded = new Set(rawNodes.map((n) => n.nodeId));

  const byId = new Map<string, SimNode>();
  const mk = (id: string, label: string, real: boolean): SimNode => ({
    id,
    label,
    real,
    degree: 0,
    r: nodeRadius(0, real),
    x: 0,
    y: 0,
    vx: 0,
    vy: 0,
    fx: null,
    fy: null,
  });

  for (const n of kept) byId.set(n.nodeId, mk(n.nodeId, n.label, true));

  let ghosts = 0;
  let hiddenEdges = 0;
  const edges: SimEdge[] = [];
  const parallel = new Map<string, number>();

  for (const e of rawEdges) {
    const ends = [e.sourceNodeId, e.targetNodeId].map((id) => {
      const found = byId.get(id);
      if (found) return found;
      // Loaded but capped away, or past the ghost budget: not drawable.
      if (loaded.has(id) || ghosts >= MAX_GHOSTS) return null;
      ghosts++;
      const ghost = mk(id, "", false);
      byId.set(id, ghost);
      return ghost;
    });
    const [source, target] = ends;
    if (!source || !target) {
      hiddenEdges++;
      continue;
    }
    const key = pairKey(source.id, target.id);
    const seen = parallel.get(key) ?? 0;
    parallel.set(key, seen + 1);
    edges.push({
      id: e.edgeId,
      source,
      target,
      type: e.relationshipType,
      // Fan the nth parallel edge out alternately either side of the chord.
      curve: seen === 0 ? 0 : (seen % 2 === 1 ? 1 : -1) * Math.ceil(seen / 2) * 0.3,
    });
    source.degree++;
    target.degree++;
  }

  const nodes = [...byId.values()];
  for (const n of nodes) n.r = nodeRadius(n.degree, n.real);

  // Adjacency, for seeding an arrival next to something it connects to.
  const neighbors = new Map<string, string[]>();
  const link = (from: string, to: string) => {
    const list = neighbors.get(from);
    if (list) list.push(to);
    else neighbors.set(from, [to]);
  };
  for (const e of edges) {
    if (e.source === e.target) continue;
    link(e.source.id, e.target.id);
    link(e.target.id, e.source.id);
  }

  const placed = new Set<string>();
  for (const n of nodes) {
    const before = prev?.get(n.id);
    if (before) {
      n.x = before.x;
      n.y = before.y;
      n.vx = before.vx;
      n.vy = before.vy;
      n.fx = before.fx;
      n.fy = before.fy;
      placed.add(n.id);
    }
  }
  for (const n of nodes) {
    if (placed.has(n.id)) continue;
    const anchor = (neighbors.get(n.id) ?? []).find((id) => placed.has(id));
    const from = anchor ? byId.get(anchor)! : null;
    if (from) {
      const h = hashString(n.id);
      const angle = ((h % 4096) / 4096) * TAU;
      n.x = from.x + Math.cos(angle) * LINK_DIST;
      n.y = from.y + Math.sin(angle) * LINK_DIST;
    } else {
      const p = seedPos(n.id, cx, cy, axisScale(width, height));
      n.x = p.x;
      n.y = p.y;
    }
    placed.add(n.id);
  }

  return {
    nodes,
    edges,
    byId,
    // A first layout runs hot. Folding new rows into a settled one only needs a
    // nudge: at this reheat a newly committed node still settles at its proper
    // spring distance from its neighbor, while the nodes already on screen move
    // ~11px median, small enough that the picture you were reading stays the
    // picture you're reading. Reheating harder (0.35 shifts them ~23px, up to
    // 55px) makes every commit visibly rearrange the graph for no benefit.
    alpha: prev && prev.size > 0 ? 0.12 : 1,
    ghosts,
    hiddenNodes,
    hiddenEdges,
  };
}

// axisScale is the factor horizontal distances are DISCOUNTED by while the layout is
// being computed, and it is the stage's aspect ratio.
//
// Repulsion and springs both measure in this squashed metric, so a pair separated
// purely horizontally has to get `scale` times further apart than a vertical pair
// before the layout considers them equally spaced. Equilibrium therefore comes out as
// an ellipse with the stage's proportions instead of a disc, which is the whole point:
// a disc fitted into a 1.8:1 stage can only ever use the short axis, and the two side
// bands it leaves are dead space no amount of framing can reclaim. Anisotropy has to
// live in the metric rather than in the gravity alone: the springs hold every link at
// one rest length in every direction, and they pull a gravity-shaped ellipse most of
// the way back to a disc.
//
// Node circles and the overlap pass stay in real space, so nothing is drawn distorted;
// only the empty room between nodes is unevenly distributed, which is what having a
// wide stage means.
function axisScale(width: number, height: number): number {
  if (!(width > 0) || !(height > 0)) return 1;
  const aspect = Math.max(1, width / height);
  return Math.min(MAX_SQUASH, aspect * SQUASH_DILUTION);
}

// step advances the simulation one tick (velocity Verlet, d3-force flavored):
// pairwise repulsion, springs along edges, a weak pull toward the center so
// disconnected components don't drift off, then integrate with damping.
export function step(layout: Layout, width: number, height: number): void {
  const { nodes, edges } = layout;
  const alpha = layout.alpha;
  const cx = width / 2;
  const cy = height / 2;
  // Horizontal separations are measured through this, so both force laws below read a
  // wide gap as a smaller one and keep pushing. `dx / sx` is the squashed distance;
  // multiplying the resulting force's x component back by sx is what turns a gradient
  // in squashed space into a displacement in real space.
  const sx = axisScale(width, height);

  for (let i = 0; i < nodes.length; i++) {
    const a = nodes[i];
    for (let j = i + 1; j < nodes.length; j++) {
      const b = nodes[j];
      let dx = (b.x - a.x) / sx;
      let dy = b.y - a.y;
      let d2 = dx * dx + dy * dy;
      if (d2 === 0) {
        // Exactly coincident nodes have no direction to separate along; nudge
        // them apart deterministically by id so the pair can't stay stuck.
        dx = (hashString(a.id) % 2 ? 1 : -1) * 0.5;
        dy = (hashString(b.id) % 2 ? 1 : -1) * 0.5;
        d2 = dx * dx + dy * dy;
      }
      const d = Math.sqrt(d2);
      const eff = Math.max(d, MIN_DIST);
      const f = (REPULSION * alpha) / (eff * eff);
      const ux = (dx / d) * sx;
      const uy = dy / d;
      a.vx -= ux * f;
      a.vy -= uy * f;
      b.vx += ux * f;
      b.vy += uy * f;
    }
  }

  for (const e of edges) {
    if (e.source === e.target) continue;
    const dx = (e.target.x - e.source.x) / sx;
    const dy = e.target.y - e.source.y;
    const d = Math.sqrt(dx * dx + dy * dy) || 1;
    // Longer rest length for hub-attached links, so a hub's ring of leaves has
    // room to spread instead of jamming against the hub's own radius.
    const rest = LINK_DIST + e.source.r + e.target.r;
    const f = ((d - rest) / d) * LINK_STRENGTH * alpha * 0.5;
    e.source.vx += dx * sx * f;
    e.source.vy += dy * f;
    e.target.vx -= dx * sx * f;
    e.target.vy -= dy * f;
  }

  // Gravity needs no scaling: the same chain rule that amplifies the x force above
  // cancels the squashed x offset here, leaving the original isotropic pull.
  for (const n of nodes) {
    n.vx += (cx - n.x) * GRAVITY * alpha;
    n.vy += (cy - n.y) * GRAVITY * alpha;
  }

  for (const n of nodes) {
    if (n.fx !== null && n.fy !== null) {
      n.x = n.fx;
      n.y = n.fy;
      n.vx = 0;
      n.vy = 0;
      continue;
    }
    n.vx *= VELOCITY_DECAY;
    n.vy *= VELOCITY_DECAY;
    n.x += n.vx;
    n.y += n.vy;
  }

  // Separate overlapping circles directly on position: cheap, and it keeps
  // labels readable in dense clusters where the springs alone would stack them.
  for (let i = 0; i < nodes.length; i++) {
    const a = nodes[i];
    for (let j = i + 1; j < nodes.length; j++) {
      const b = nodes[j];
      const min = a.r + b.r + 6;
      const dx = b.x - a.x;
      const dy = b.y - a.y;
      const d2 = dx * dx + dy * dy;
      if (d2 >= min * min || d2 === 0) continue;
      const d = Math.sqrt(d2);
      const shift = (min - d) / 2;
      const ux = (dx / d) * shift;
      const uy = (dy / d) * shift;
      if (a.fx === null) {
        a.x -= ux;
        a.y -= uy;
      }
      if (b.fx === null) {
        b.x += ux;
        b.y += uy;
      }
    }
  }

  layout.alpha = alpha * (1 - ALPHA_DECAY);
}

// bounds is the axis-aligned box covering every node (circle included), used to
// fit the view. Returns null for an empty layout.
export function bounds(
  nodes: SimNode[],
): { minX: number; minY: number; maxX: number; maxY: number } | null {
  if (nodes.length === 0) return null;
  let minX = Infinity;
  let minY = Infinity;
  let maxX = -Infinity;
  let maxY = -Infinity;
  for (const n of nodes) {
    minX = Math.min(minX, n.x - n.r);
    minY = Math.min(minY, n.y - n.r);
    maxX = Math.max(maxX, n.x + n.r);
    // Labels hang below the circle; reserve a line for them.
    maxY = Math.max(maxY, n.y + n.r + 16);
  }
  return { minX, minY, maxX, maxY };
}

// Framing constants. FIT_PAD is the breathing room left around the graph on all
// four sides.
export const FIT_PAD = 36;
export const MAX_ZOOM = 3;
// The floor for a fit is far below the floor for a manual zoom (components/GraphCanvas
// MIN_ZOOM): "Fit" that stops at a zoom which still doesn't fit is a button that
// visibly does nothing, which is exactly what a big graph used to get. A fit is allowed
// to go as small as it must; only wheel and the ± buttons hold the comfortable floor.
export const FIT_MIN_ZOOM = 0.02;

export interface ViewTransform {
  x: number;
  y: number;
  k: number;
}

// fitView frames `b` inside a width×height stage: the largest zoom at which the whole
// box fits with FIT_PAD to spare, centered on both axes. Pure, so the framing can be
// asserted on directly rather than eyeballed in a browser.
export function fitView(
  b: { minX: number; minY: number; maxX: number; maxY: number },
  width: number,
  height: number,
): ViewTransform {
  const bw = Math.max(b.maxX - b.minX, 1);
  const bh = Math.max(b.maxY - b.minY, 1);
  const k = Math.min(
    MAX_ZOOM,
    Math.max(
      FIT_MIN_ZOOM,
      Math.min((width - FIT_PAD * 2) / bw, (height - FIT_PAD * 2) / bh),
    ),
  );
  return {
    x: (width - bw * k) / 2 - b.minX * k,
    y: (height - bh * k) / 2 - b.minY * k,
    k,
  };
}

// edgeGeometry resolves one edge into the path to stroke and the point to hang
// its label on. The path stops short of the target circle so the arrowhead
// lands on the border instead of under the node.
export function edgeGeometry(e: SimEdge): { path: string; lx: number; ly: number } {
  const s = e.source;
  const t = e.target;
  if (s === t) {
    // Self-loop: a teardrop above the node, wide enough to carry a label.
    const r = s.r;
    const x0 = s.x - r * 0.5;
    const y0 = s.y - r * 0.85;
    const x1 = s.x + r * 0.5;
    const y1 = s.y - r * 0.85;
    const lift = r * 3.1;
    return {
      path: `M ${x0} ${y0} C ${s.x - lift} ${s.y - lift}, ${s.x + lift} ${s.y - lift}, ${x1} ${y1}`,
      lx: s.x,
      ly: s.y - lift * 0.86,
    };
  }

  const dx = t.x - s.x;
  const dy = t.y - s.y;
  const len = Math.sqrt(dx * dx + dy * dy) || 1;
  const ux = dx / len;
  const uy = dy / len;
  // Control point offset perpendicular to the chord, scaled by chord length so
  // parallel edges stay visibly apart at any zoom.
  const bow = e.curve * Math.min(len * 0.35, 90);
  const mx = (s.x + t.x) / 2 - uy * bow;
  const my = (s.y + t.y) / 2 + ux * bow;

  // Trim both ends along the chord direction. Approximating the curve's end
  // tangent with the chord is close enough at these bow ratios.
  const x0 = s.x + ux * s.r;
  const y0 = s.y + uy * s.r;
  const x1 = t.x - ux * (t.r + 7);
  const y1 = t.y - uy * (t.r + 7);

  return {
    path: `M ${x0} ${y0} Q ${mx} ${my} ${x1} ${y1}`,
    // Quadratic midpoint at t=0.5.
    lx: (x0 + 2 * mx + x1) / 4,
    ly: (y0 + 2 * my + y1) / 4,
  };
}

// shortId trims an opaque id for display, keeping the head and tail (which is
// where generated ids actually differ).
export function shortId(id: string, max = 18): string {
  if (id.length <= max) return id;
  const head = Math.ceil((max - 1) / 2);
  const tail = Math.floor((max - 1) / 2);
  return `${id.slice(0, head)}…${id.slice(id.length - tail)}`;
}

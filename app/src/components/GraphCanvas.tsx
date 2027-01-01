"use client";

import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import Tooltip from "@/components/Tooltip";
import {
  ALPHA_MIN,
  MAX_ZOOM,
  bounds,
  buildLayout,
  edgeGeometry,
  fitView,
  labelColors,
  shortId,
  step,
  type GraphEdge,
  type GraphNode,
  type Layout,
  type SimNode,
} from "@/lib/graph";

// Stage geometry. The height TRACKS the width instead of being a constant: the
// layout is isotropic (radial gravity, uniform repulsion), so whatever it settles
// into is roughly circular, and `fit` therefore scales that circle to the SHORTER
// axis of the stage. A fixed height turned every gain in width into empty side
// bands, on this page especially, which drops the content column's width cap, so
// the stage can be ~2000px against a 460px height and the graph ends up marooned in
// a letterbox. Giving the box a sane aspect grows the short axis, and the graph with
// it.
const STAGE_ASPECT = 1.6;
// Never shorter than the height it had when the stage was fixed, and never taller
// than a laptop viewport can show at once (the stage sits under the page header and
// the tab bar, and the toolbar must stay visible with it).
const MIN_HEIGHT = 460;
const MAX_HEIGHT = 780;
// Floor for a *manual* zoom only. A fit is allowed to go smaller (graph.FIT_MIN_ZOOM),
// and once it has, the ± buttons and the wheel must not yank the view back up to this
// floor, so the effective floor is this or the current zoom, whichever is lower.
const MIN_ZOOM = 0.2;
// Above this many edges, relationship labels are drawn only for the hovered or
// selected node's edges; printing all of them turns into a gray smear.
const EDGE_LABEL_BUDGET = 70;
// Pointer travel (px, summed on both axes) that turns a press into a drag. Below
// it the gesture stays a click, so inspecting a node doesn't pin it.
const DRAG_SLOP = 3;

interface View {
  x: number;
  y: number;
  k: number;
}

// stageHeight is the single source of truth for the stage's height, derived from its
// width. A function rather than a piece of state because every consumer (the fit, the
// simulation's centering, the seeding) already has the width in hand, which keeps the
// two from ever disagreeing about the box they are framing.
function stageHeight(width: number): number {
  return Math.round(Math.min(MAX_HEIGHT, Math.max(MIN_HEIGHT, width / STAGE_ASPECT)));
}

// clampZoom bounds a manually requested zoom. The lower bound yields to `from`, the
// zoom being left, so a graph that had to be fitted below MIN_ZOOM can still be zoomed
// out by hand from there instead of snapping back in the moment it is touched.
function clampZoom(k: number, from: number): number {
  return Math.min(MAX_ZOOM, Math.max(Math.min(MIN_ZOOM, from), k));
}

// GraphCanvas draws one page of an agent's graph memory as a node-link diagram:
// a deterministic force layout (lib/graph) rendered as SVG, pannable, zoomable,
// and draggable. It is the visual counterpart to the node/edge lists, not a
// replacement; the lists remain the only place the full property JSON and the
// paging controls live, and the only view that reads sensibly to a screen
// reader, which is why the tab keeps both.
//
// Positions are held in a ref and mutated in place by the simulation; a frame
// counter in state is what actually repaints. That keeps React out of the
// per-tick hot path while still letting the whole thing be declarative SVG.
export default function GraphCanvas({
  nodes,
  edges,
  hasMoreNodes,
  hasMoreEdges,
}: {
  nodes: GraphNode[];
  edges: GraphEdge[];
  hasMoreNodes: boolean;
  hasMoreEdges: boolean;
}) {
  const wrapRef = useRef<HTMLDivElement>(null);
  const svgRef = useRef<SVGSVGElement>(null);
  const [width, setWidth] = useState(760);
  // Seeded via lazy state initializer so the first paint always has a layout
  // without mutating refs during render.
  const [layout, setLayout] = useState<Layout>(() =>
    buildLayout(nodes, edges, null, 760, stageHeight(760)),
  );
  const layoutRef = useRef<Layout | null>(null);
  const rafRef = useRef<number | null>(null);
  // The stage's live size, mirrored out of state because the animation loop reads it
  // from a callback that outlives the render it was created in. `width` alone is not
  // enough: `tick` re-queues ITSELF, so a loop started at the seed width of 760 kept
  // simulating and auto-fitting against a 760x475 box for its whole run, no matter how
  // wide the stage actually got. That is what parked the graph in the top-left corner
  // of the real stage on every first load: the box being centered in and framed to was
  // a box a third the size of the one on screen.
  const geomRef = useRef({ w: 760, h: stageHeight(760) });
  // Bumped once per simulated frame purely to trigger a repaint.
  const [, setFrame] = useState(0);
  const [view, setView] = useState<View>({ x: 0, y: 0, k: 1 });
  const [selected, setSelected] = useState<string | null>(null);
  const [hovered, setHovered] = useState<string | null>(null);
  // Once the viewer pans or zooms, stop auto-fitting: refitting under them would
  // yank the view away from whatever they were looking at.
  const userMoved = useRef(false);
  const [hasMoved, setHasMoved] = useState(false);
  // True only while the first layout is still organizing. During that stretch the
  // view refits every frame, so the framing eases along with the nodes instead of
  // snapping once at the end. It latches off at the first settle and stays off:
  // later reheats (a poll bringing new nodes) and node drags must never move the
  // view under the viewer. Fit and a resize still refit on demand.
  const autoFitting = useRef(true);
  const viewRef = useRef(view);
  useLayoutEffect(() => {
    layoutRef.current = layout;
  }, [layout]);
  useLayoutEffect(() => {
    viewRef.current = view;
  }, [view]);
  const dragRef = useRef<{
    node: SimNode;
    moved: boolean;
    sx: number;
    sy: number;
  } | null>(null);
  const panRef = useRef<{ sx: number; sy: number; from: View } | null>(null);
  // A pointerup always fires a click afterwards. This records whether the
  // gesture that just ended actually moved something, so finishing a drag or a
  // pan doesn't also toggle the selection.
  const gestureMoved = useRef(false);

  // Track the container width so the canvas fills the card at any breakpoint.
  useLayoutEffect(() => {
    const el = wrapRef.current;
    if (!el) return;
    const obs = new ResizeObserver(([entry]) => {
      const w = Math.max(320, Math.round(entry.contentRect.width));
      // Published to the loop immediately, not on the re-render this schedules: a frame
      // can land between the two, and it must simulate against the size on screen.
      geomRef.current = { w, h: stageHeight(w) };
      setWidth((prev) => (Math.abs(prev - w) > 1 ? w : prev));
    });
    obs.observe(el);
    return () => obs.disconnect();
  }, []);

  // fit takes no size: it reads the stage's own, so it cannot be handed a stale one.
  const fit = useCallback(() => {
    const layout = layoutRef.current;
    if (!layout) return;
    const b = bounds(layout.nodes);
    if (!b) return;
    const { w, h } = geomRef.current;
    setView(fitView(b, w, h));
  }, []);

  const tick = useCallback(() => {
    const layout = layoutRef.current;
    if (!layout) {
      rafRef.current = null;
      return;
    }
    const { w, h } = geomRef.current;
    step(layout, w, h);
    // Refit *during* the animation, not after it. Fitting once on settle was a
    // visible snap: the graph organized itself and then the whole view jumped.
    if (autoFitting.current && !userMoved.current) fit();
    setFrame((f) => f + 1);
    if (layout.alpha > ALPHA_MIN || dragRef.current) {
      rafRef.current = requestAnimationFrame(tick);
      return;
    }
    // Settled. The view is already framed, so there is nothing to jump to; hand
    // it over to the viewer for good.
    rafRef.current = null;
    autoFitting.current = false;
  }, [fit]);

  const kick = useCallback(
    (alpha: number) => {
      const layout = layoutRef.current;
      if (!layout) return;
      layout.alpha = Math.max(layout.alpha, alpha);
      if (rafRef.current === null) rafRef.current = requestAnimationFrame(tick);
    },
    [tick],
  );

  // Rebuild only when the *set* of rows changes. A poll hands back fresh objects
  // every 5 seconds even when nothing was committed; rebuilding on identity
  // would restart the layout on every tick.
  const signature = useMemo(
    () =>
      `${nodes.map((n) => `${n.nodeId}:${n.label}`).join(",")}|${edges
        .map((e) => e.edgeId)
        .join(",")}`,
    [nodes, edges],
  );

  // Rebuild when the *set* of rows changes, then start (or reheat) the simulation.
  const sigRef = useRef<string>(signature);
  useEffect(() => {
    if (sigRef.current !== signature) {
      sigRef.current = signature;
      const prev = layoutRef.current;
      const next = buildLayout(
        nodes,
        edges,
        prev ? new Map(prev.nodes.map((n) => [n.id, n])) : null,
        geomRef.current.w,
        geomRef.current.h,
      );
      layoutRef.current = next;
      setLayout(next);
      kick(next.alpha);
      return;
    }
    kick(layoutRef.current?.alpha ?? 1);
  }, [signature, nodes, edges, kick]);

  useEffect(() => {
    if (!userMoved.current) fit();
  }, [width, fit]);

  useEffect(() => {
    return () => {
      if (rafRef.current !== null) cancelAnimationFrame(rafRef.current);
      // Cleared, not just cancelled. `kick` treats a non-null rafRef as "a frame is
      // already queued" and declines to queue another, so leaving a cancelled id behind
      // wedges the simulation shut for the rest of the component's life, which is what
      // happened on every StrictMode remount in dev: the graph froze at its seed
      // positions with the layout still hot.
      rafRef.current = null;
    };
  }, []);

  // Zoom on wheel, anchored at the cursor. Registered by hand because React's
  // onWheel is passive, and this must preventDefault to stop the surrounding
  // memory panel from scrolling out from under the diagram.
  useEffect(() => {
    const el = svgRef.current;
    if (!el) return;
    const onWheel = (ev: WheelEvent) => {
      ev.preventDefault();
      const rect = el.getBoundingClientRect();
      const sx = ev.clientX - rect.left;
      const sy = ev.clientY - rect.top;
      const cur = viewRef.current;
      const factor = Math.exp(-ev.deltaY * 0.0015);
      const k = clampZoom(cur.k * factor, cur.k);
      if (k === cur.k) return;
      userMoved.current = true;
      setHasMoved(true);
      setView({
        k,
        x: sx - ((sx - cur.x) * k) / cur.k,
        y: sy - ((sy - cur.y) * k) / cur.k,
      });
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    return () => el.removeEventListener("wheel", onWheel);
  }, []);

  const toWorld = useCallback((clientX: number, clientY: number) => {
    const rect = svgRef.current!.getBoundingClientRect();
    const v = viewRef.current;
    return {
      x: (clientX - rect.left - v.x) / v.k,
      y: (clientY - rect.top - v.y) / v.k,
    };
  }, []);

  const onNodePointerDown = useCallback(
    (ev: React.PointerEvent, node: SimNode) => {
      ev.stopPropagation();
      // Capture on the node itself, NOT on the svg. A captured pointer makes the
      // browser retarget the following click/dblclick to the capturing element,
      // so capturing on the svg silently swallows this node's own click and
      // handlers, with no selecting the node at all. Capturing here keeps them, and
      // pointerup/pointermove still bubble up to the svg's handlers.
      ev.currentTarget.setPointerCapture(ev.pointerId);
      // Deliberately does NOT pin yet: a press is a click until it travels, and
      // clicking a node to read its properties shouldn't freeze it in place.
      // The pin is set on the first move past the threshold, in onPointerMove.
      dragRef.current = { node, moved: false, sx: ev.clientX, sy: ev.clientY };
      gestureMoved.current = false;
    },
    [],
  );

  const onPointerDown = useCallback((ev: React.PointerEvent) => {
    svgRef.current?.setPointerCapture(ev.pointerId);
    panRef.current = { sx: ev.clientX, sy: ev.clientY, from: viewRef.current };
    gestureMoved.current = false;
  }, []);

  const onPointerMove = useCallback(
    (ev: React.PointerEvent) => {
      const drag = dragRef.current;
      if (drag) {
        // Below the threshold this is still a click in progress, so leave the
        // node unpinned and let the simulation keep owning it.
        if (!drag.moved) {
          if (Math.abs(ev.clientX - drag.sx) + Math.abs(ev.clientY - drag.sy) <= DRAG_SLOP) {
            return;
          }
          drag.moved = true;
          gestureMoved.current = true;
        }
        const p = toWorld(ev.clientX, ev.clientY);
        drag.node.fx = p.x;
        drag.node.fy = p.y;
        kick(0.15);
        return;
      }
      const pan = panRef.current;
      if (!pan) return;
      const dx = ev.clientX - pan.sx;
      const dy = ev.clientY - pan.sy;
      if (Math.abs(dx) + Math.abs(dy) > 2) {
        userMoved.current = true;
        setHasMoved(true);
        gestureMoved.current = true;
      }
      setView({ ...pan.from, x: pan.from.x + dx, y: pan.from.y + dy });
    },
    [kick, toWorld],
  );

  const onPointerUp = useCallback(() => {
    // A dragged node stays pinned rather than springing back, so a layout you
    // arranged by hand survives. Released via the selected node's Unpin button,
    // or wholesale via Re-layout.
    dragRef.current = null;
    panRef.current = null;
  }, []);

  const resetLayout = useCallback(() => {
    const layout = layoutRef.current;
    if (!layout) return;
    for (const n of layout.nodes) {
      n.fx = null;
      n.fy = null;
    }
    userMoved.current = false;
    setHasMoved(false);
    // Re-layout is a fresh load, so let the framing track it again.
    autoFitting.current = true;
    kick(1);
  }, [kick]);

  const zoomBy = useCallback((factor: number) => {
    const cur = viewRef.current;
    const k = clampZoom(cur.k * factor, cur.k);
    if (k === cur.k) return;
    userMoved.current = true;
    setHasMoved(true);
    const cx = geomRef.current.w / 2;
    const cy = geomRef.current.h / 2;
    setView({
      k,
      x: cx - ((cx - cur.x) * k) / cur.k,
      y: cy - ((cy - cur.y) * k) / cur.k,
    });
  }, []);

  const height = stageHeight(width);
  const active = hovered ?? selected;
  // Ids adjacent to the active node, for the focus dimming.
  const adjacent = useMemo(() => {
    if (!layout || !active) return null;
    const set = new Set<string>([active]);
    for (const e of layout.edges) {
      if (e.source.id === active) set.add(e.target.id);
      else if (e.target.id === active) set.add(e.source.id);
    }
    return set;
  }, [layout, active]);

  const showAllEdgeLabels = (layout?.edges.length ?? 0) <= EDGE_LABEL_BUDGET;
  const selectedNode = selected && layout ? (layout.byId.get(selected) ?? null) : null;
  const selectedRow = selected ? nodes.find((n) => n.nodeId === selected) : undefined;
  const selectedEdges = selected && layout
    ? layout.edges.filter((e) => e.source.id === selected || e.target.id === selected)
    : [];
  const pinned = layout?.nodes.some((n) => n.fx !== null) ?? false;

  if (!layout || layout.nodes.length === 0) {
    return <p className="muted mem-empty">No graph nodes or edges to draw.</p>;
  }

  // What the picture is *not* showing, stated plainly. A diagram silently
  // missing a third of the graph is worse than a list.
  const caveats: string[] = [];
  if (hasMoreNodes || hasMoreEdges) {
    caveats.push(
      "this is one page of the graph; more is stored, loadable from the lists view",
    );
  }
  if (layout.hiddenNodes > 0) {
    caveats.push(`${layout.hiddenNodes} loaded nodes not drawn (render cap)`);
  }
  if (layout.hiddenEdges > 0) {
    caveats.push(`${layout.hiddenEdges} edges not drawn`);
  }
  if (layout.ghosts > 0) {
    caveats.push(
      `${layout.ghosts} endpoint${layout.ghosts === 1 ? "" : "s"} shown hollow: referenced by an edge but not in the loaded nodes`,
    );
  }

  return (
    // The stage height is computed here, so the side panel is told about it rather
    // than repeating the number in CSS: it scrolls to exactly the stage's height, and
    // the two stay level at every width.
    <div
      className="mem-canvas"
      style={{ "--mem-stage-h": `${height}px` } as React.CSSProperties}
    >
      <div className="mem-canvas-bar">
        <div className="mem-canvas-tools">
          <Tooltip content="Zoom out">
            <button className="btn small" type="button" aria-label="Zoom out" onClick={() => zoomBy(1 / 1.3)}>
              −
            </button>
          </Tooltip>
          <Tooltip content="Zoom in">
            <button className="btn small" type="button" aria-label="Zoom in" onClick={() => zoomBy(1.3)}>
              +
            </button>
          </Tooltip>
          <Tooltip content="Fit the whole graph in view">
            <button
              className="btn small"
              type="button"
              onClick={() => {
                userMoved.current = false;
                setHasMoved(false);
                fit();
              }}
            >
              Fit
            </button>
          </Tooltip>
          <Tooltip content="Release every pinned node and lay the graph out again">
            <span
              className="tooltip-trigger-wrap"
              tabIndex={!pinned && layout.alpha <= ALPHA_MIN && !hasMoved ? 0 : undefined}
            >
              <button
                className="btn small"
                type="button"
                onClick={resetLayout}
                disabled={!pinned && layout.alpha <= ALPHA_MIN && !hasMoved}
              >
                Re-layout
              </button>
            </span>
          </Tooltip>
        </div>
        <span className="muted mem-canvas-hint">
          Click a node to inspect it · drag to pin it in place · scroll to zoom
        </span>
      </div>

      <div className="mem-canvas-stage" ref={wrapRef}>
        <svg
          ref={svgRef}
          className="mem-canvas-svg"
          width={width}
          height={height}
          role="img"
          aria-label={`Graph diagram: ${layout.nodes.length} nodes, ${layout.edges.length} edges. The lists view has the same data as text.`}
          onPointerDown={onPointerDown}
          onPointerMove={onPointerMove}
          onPointerUp={onPointerUp}
          onPointerCancel={onPointerUp}
          onClick={() => {
            if (!gestureMoved.current) setSelected(null);
          }}
        >
          <defs>
            {/* Two arrowheads rather than one recolored per edge: a marker can't
                inherit the referencing path's stroke, and CSS custom properties
                don't resolve inside SVG presentation attributes, so the
                highlight color goes through `style`. */}
            <marker
              id="jnh-arrow"
              viewBox="0 0 10 10"
              refX="9"
              refY="5"
              markerWidth="6"
              markerHeight="6"
              orient="auto-start-reverse"
            >
              <path d="M 0 1 L 10 5 L 0 9 z" style={{ fill: "var(--graph-arrow)" }} />
            </marker>
            <marker
              id="jnh-arrow-hi"
              viewBox="0 0 10 10"
              refX="9"
              refY="5"
              markerWidth="6"
              markerHeight="6"
              orient="auto-start-reverse"
            >
              <path d="M 0 1 L 10 5 L 0 9 z" style={{ fill: "var(--accent-strong)" }} />
            </marker>
          </defs>

          <g transform={`translate(${view.x} ${view.y}) scale(${view.k})`}>
            {layout.edges.map((e) => {
              const geo = edgeGeometry(e);
              const on = active ? e.source.id === active || e.target.id === active : false;
              const dim = Boolean(active) && !on;
              return (
                <g key={e.id} className={`mem-edge-g ${on ? "is-on" : ""} ${dim ? "is-dim" : ""}`}>
                  <path
                    d={geo.path}
                    fill="none"
                    style={{ stroke: on ? "var(--accent-strong)" : "var(--graph-edge)" }}
                    strokeWidth={on ? 2 : 1.3}
                    markerEnd={on ? "url(#jnh-arrow-hi)" : "url(#jnh-arrow)"}
                  />
                  {e.type && (showAllEdgeLabels || on) && (
                    <text
                      className="mem-edge-label"
                      x={geo.lx}
                      y={geo.ly}
                      textAnchor="middle"
                      dominantBaseline="middle"
                    >
                      {e.type}
                    </text>
                  )}
                </g>
              );
            })}

            {layout.nodes.map((n) => {
              const c = labelColors(n.label);
              const dim = adjacent ? !adjacent.has(n.id) : false;
              const isSel = selected === n.id;
              return (
                <g
                  key={n.id}
                  className={`mem-node ${dim ? "is-dim" : ""} ${isSel ? "is-sel" : ""}`}
                  transform={`translate(${n.x} ${n.y})`}
                  onPointerDown={(ev) => onNodePointerDown(ev, n)}
                  onPointerEnter={() => setHovered(n.id)}
                  onPointerLeave={() => setHovered((h) => (h === n.id ? null : h))}
                  onClick={(ev) => {
                    ev.stopPropagation();
                    if (gestureMoved.current) return;
                    setSelected((cur) => (cur === n.id ? null : n.id));
                  }}
                >
                  <title>
                    {`${n.label || "(no label)"} - ${n.id}${n.real ? "" : " (not loaded)"}`}
                  </title>
                  {isSel && <circle className="mem-node-ring" r={n.r + 5} />}
                  <circle
                    r={n.r}
                    style={{
                      fill: n.real ? c.fill : "var(--card)",
                      stroke: n.real ? c.stroke : "var(--graph-edge)",
                    }}
                    strokeWidth={n.real ? 1.6 : 1.2}
                    strokeDasharray={n.real ? undefined : "3 3"}
                  />
                  {n.fx !== null && (
                    <circle className="mem-node-pin" r={2.6} cx={n.r * 0.62} cy={-n.r * 0.62} />
                  )}
                  <text
                    className="mem-node-label"
                    y={n.r + 12}
                    textAnchor="middle"
                    style={{ fill: n.real ? c.ink : "var(--muted)" }}
                  >
                    {n.label || shortId(n.id, 14)}
                  </text>
                </g>
              );
            })}
          </g>
        </svg>
      </div>

      <div className="mem-canvas-side">
        {selectedNode ? (
          <>
            <div className="mem-item-head">
              {selectedNode.label && <span className="mem-tool">{selectedNode.label}</span>}
              <code className="mem-id">{shortId(selectedNode.id, 28)}</code>
            </div>
            {selectedNode.fx !== null && (
              // The only per-node way to release a pin (Re-layout releases all).
              // A hidden double-click gesture used to do this as well; it was
              // dropped as a redundant, undiscoverable binding on an element
              // whose primary interaction is dragging.
              <Tooltip content="Let the layout move this node again">
                <button
                  className="btn small"
                  type="button"
                  onClick={() => {
                    selectedNode.fx = null;
                    selectedNode.fy = null;
                    kick(0.2);
                  }}
                >
                  Unpin
                </button>
              </Tooltip>
            )}
            {!selectedNode.real && (
              <p className="muted mem-canvas-note">
                This node is referenced by an edge but isn’t in the loaded nodes.
              </p>
            )}
            {selectedRow && Object.keys(selectedRow.properties ?? {}).length > 0 && (
              <pre className="mem-pre">{JSON.stringify(selectedRow.properties, null, 2)}</pre>
            )}
            <p className="mem-canvas-subhead">
              {selectedEdges.length} edge{selectedEdges.length === 1 ? "" : "s"}
            </p>
            <ul className="mem-canvas-edges">
              {selectedEdges.map((e) => {
                const out = e.source.id === selectedNode.id;
                const other = out ? e.target : e.source;
                return (
                  <li key={e.id}>
                    <span className="mem-arrow" aria-hidden="true">
                      {out ? "→" : "←"}
                    </span>{" "}
                    <span className="mem-canvas-rel">{e.type || "(untyped)"}</span>{" "}
                    <button
                      className="mem-canvas-jump"
                      type="button"
                      onClick={() => setSelected(other.id)}
                    >
                      {other.label || shortId(other.id, 14)}
                    </button>
                  </li>
                );
              })}
            </ul>
          </>
        ) : (
          <p className="muted mem-canvas-note">
            Click a node to see its properties and connections. Hover to isolate its
            neighborhood.
          </p>
        )}
      </div>

      {caveats.length > 0 && (
        <p className="muted mem-canvas-caveat">
          Showing {layout.nodes.length} node{layout.nodes.length === 1 ? "" : "s"} and{" "}
          {layout.edges.length} edge{layout.edges.length === 1 ? "" : "s"}:{" "}
          {caveats.join("; ")}.
        </p>
      )}
    </div>
  );
}

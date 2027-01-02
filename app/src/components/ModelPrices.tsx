"use client";

import { useEffect, useRef, useState } from "react";
import FormDialog from "@/components/FormDialog";
import LocalTime from "@/components/LocalTime";
import { showToast } from "@/lib/toast";
import {
  GATEWAY_PRICING_DEFAULTS_URL,
  GATEWAY_PRICING_DOCS_URL,
  emptyPriceForm,
  formatRate,
  parsePriceForm,
  priceFormFrom,
  type GatewayPrice,
  type GatewayPriceChange,
  type GatewayPriceResolution,
  type GatewayPriceTerms,
  type PriceForm,
} from "@/lib/gateway";

const SOURCES: Record<GatewayPriceResolution["source"], string> = {
  enterprise: "your enterprise's price",
  server: "the server's configuration",
  built_in: "the built-in list price",
  none: "",
};

// ModelPrices manages the enterprise's own model prices. addModel opens the form
// for that model. prices is null when they could not be loaded.
export default function ModelPrices({
  prices,
  onPrices,
  addModel,
  canSet,
  canDelete,
}: {
  prices: GatewayPrice[] | null;
  onPrices: (next: GatewayPrice[]) => void;
  addModel: string;
  canSet: boolean;
  canDelete: boolean;
}) {
  const existing = addModel ? prices?.find((p) => p.pattern === addModel.toLowerCase()) : undefined;
  const [pattern, setPattern] = useState(existing?.pattern ?? addModel);
  const [editing, setEditing] = useState(existing !== undefined);
  const [dialogOpen, setDialogOpen] = useState(Boolean(addModel && canSet));
  const [dialogError, setDialogError] = useState("");
  const [form, setForm] = useState<PriceForm>(existing ? priceFormFrom(existing.terms) : emptyPriceForm);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [saved, setSaved] = useState("");
  const [confirming, setConfirming] = useState("");

  const [model, setModel] = useState("");
  const [checked, setChecked] = useState<{ model: string; result: GatewayPriceResolution } | null>(null);
  const [checkError, setCheckError] = useState("");

  const [history, setHistory] = useState<GatewayPriceChange[] | null>(null);
  const [historyError, setHistoryError] = useState("");

  const patternInput = useRef<HTMLInputElement>(null);
  const rateInput = useRef<HTMLInputElement>(null);
  useEffect(() => {
    if (!dialogOpen) return;
    if (editing || Boolean(patternInput.current?.value.trim())) {
      rateInput.current?.focus();
    } else {
      patternInput.current?.focus();
    }
  }, [dialogOpen, editing]);

  function openAdd() {
    setConfirming("");
    setPattern("");
    setForm(emptyPriceForm);
    setEditing(false);
    setDialogError("");
    setError("");
    setSaved("");
    setDialogOpen(true);
  }

  function edit(p: GatewayPrice | null) {
    setConfirming("");
    setPattern(p?.pattern ?? "");
    setForm(p ? priceFormFrom(p.terms) : emptyPriceForm);
    setEditing(p !== null);
    setDialogError("");
    setError("");
    setSaved("");
    setDialogOpen(p !== null);
  }

  function closeDialog() {
    setDialogError("");
    setDialogOpen(false);
  }

  // Reloads what a change made stale: the list, the history if it is open, and
  // the last check.
  async function reload() {
    setChecked(null);
    const res = await fetch(`/api/gateway/prices${history ? "?history=1" : ""}`);
    if (!res.ok) throw new Error("reload failed");
    const data = (await res.json()) as { prices: GatewayPrice[]; history: GatewayPriceChange[] };
    onPrices(data.prices);
    if (history) setHistory(data.history);
  }

  async function change(
    req: () => Promise<Response>,
    failed: string,
    done: () => void,
    onFailure: (msg: string) => void = setError,
  ) {
    setError("");
    setDialogError("");
    setSaved("");
    setBusy(true);
    try {
      const res = await req();
      if (!res.ok) {
        const body = (await res.json().catch(() => ({}))) as { message?: string };
        onFailure(body.message || failed);
        return;
      }
      done();
      await reload().catch(() => setError("The change was saved, but the list could not be reloaded. Reload the page."));
    } catch {
      onFailure(failed);
    } finally {
      setBusy(false);
    }
  }

  function save(e: React.FormEvent) {
    e.preventDefault();
    if (busy) return;
    const name = pattern.trim();
    if (!editing && prices?.some((p) => p.pattern.toLowerCase() === name.toLowerCase())) {
      setSaved("");
      setDialogError(`A price for "${name}" already exists. Use Edit to change it.`);
      return;
    }
    const parsed = parsePriceForm(form);
    if ("error" in parsed) {
      setSaved("");
      setDialogError(parsed.error);
      return;
    }
    const wasEdit = editing;
    void change(
      () =>
        fetch("/api/gateway/prices", {
          method: "PUT",
          headers: { "Content-Type": "application/json" },
          body: JSON.stringify({ pattern: name, terms: parsed.terms }),
        }),
      "Failed to save the price.",
      () => {
        edit(null);
        setSaved(`Saved the price of ${name}.`);
        showToast(wasEdit ? `Updated price for ${name}` : `Added price for ${name}`);
      },
      setDialogError,
    );
  }

  function remove(p: GatewayPrice) {
    void change(
      () => fetch(`/api/gateway/prices?pattern=${encodeURIComponent(p.pattern)}`, { method: "DELETE" }),
      `Failed to delete the price of ${p.pattern}.`,
      () => {
        setConfirming("");
        if (editing && pattern === p.pattern) edit(null);
        showToast(`Deleted price for ${p.pattern}`);
      },
    );
  }

  async function check(e: React.FormEvent) {
    e.preventDefault();
    const name = model.trim();
    setCheckError("");
    setChecked(null);
    try {
      const res = await fetch(`/api/gateway/prices/resolve?model=${encodeURIComponent(name)}`);
      if (!res.ok) throw new Error("check failed");
      setChecked({ model: name, result: (await res.json()) as GatewayPriceResolution });
    } catch {
      setCheckError("The price could not be checked. Try again.");
    }
  }

  async function showHistory() {
    setHistoryError("");
    try {
      const res = await fetch("/api/gateway/prices?history=1");
      if (!res.ok) throw new Error("history failed");
      setHistory(((await res.json()) as { history: GatewayPriceChange[] }).history);
    } catch {
      setHistoryError("The change history could not be loaded. Try again.");
    }
  }

  const field = (id: keyof PriceForm, label: string, placeholder: string, required = false) => (
    <div className="gw-field">
      <label htmlFor={`price-${id}`}>{label}</label>
      <input
        id={`price-${id}`}
        ref={id === "input" ? rateInput : undefined}
        type="number"
        min="0"
        step="any"
        className="gw-input"
        required={required}
        placeholder={placeholder}
        value={form[id]}
        onChange={(e) => setForm({ ...form, [id]: e.target.value })}
      />
    </div>
  );

  return (
    <div>
      <section className="card">
        <div className="gw-card-head">
          <h2>Model prices</h2>
          {canSet && (
            <button type="button" className="btn primary small" disabled={busy} onClick={openAdd}>
              Add price
            </button>
          )}
        </div>
        <p className="muted" style={{ marginTop: 0 }}>
          USD budgets and spend resolve prices in order: your enterprise overrides here first, then the
          server&apos;s configuration, and finally Jennah&apos;s{" "}
          <a href={GATEWAY_PRICING_DEFAULTS_URL} target="_blank" rel="noreferrer">
            built-in default list prices
          </a>{" "}
          (curated rules plus an embedded catalog of public list prices across major providers). Add an override for an unpriced model
          or a negotiated rate. Changes apply to usage recorded from then on, in USD per 1M tokens. See the{" "}
          <a href={GATEWAY_PRICING_DOCS_URL} target="_blank" rel="noreferrer">
            model prices guide
          </a>{" "}
          for details.
        </p>

        {error && <div className="gw-error" role="alert">{error}</div>}
        {saved && <p role="status">{saved}</p>}

        {prices === null ? (
          <p className="gw-error" role="alert">Model prices could not be loaded. Reload the page to try again.</p>
        ) : prices.length === 0 ? (
          <p className="muted">
            No enterprise price overrides yet. Traffic uses server and built-in default list prices (use{" "}
            <strong>Check a model</strong> below to look up any model&apos;s active rate).
          </p>
        ) : (
          <div className="gw-table-wrap">
            <table className="gw-table">
              <thead>
                <tr>
                  <th>Model</th>
                  <th className="gw-num">Input</th>
                  <th className="gw-num">Cached input</th>
                  <th className="gw-num">Cache write</th>
                  <th className="gw-num">Output</th>
                  <th>Long prompts</th>
                  <th>Updated</th>
                  {canDelete && <th>Actions</th>}
                </tr>
              </thead>
              <tbody>
                {prices.map((p) => (
                  <tr key={p.pattern}>
                    <td style={{ whiteSpace: "nowrap" }}><code>{p.pattern}</code></td>
                    <td className="gw-num">{formatRate(p.terms.rates.inputMicros)}</td>
                    <td className="gw-num">{formatRate(p.terms.rates.cachedInputMicros || p.terms.rates.inputMicros)}</td>
                    <td className="gw-num">{formatRate(p.terms.rates.cacheWriteInputMicros || p.terms.rates.inputMicros)}</td>
                    <td className="gw-num">{formatRate(p.terms.rates.outputMicros)}</td>
                    <td>{longPrompts(p.terms) || "-"}</td>
                    <td style={{ whiteSpace: "nowrap" }}><LocalTime iso={p.updatedAt} /></td>
                    {canDelete && (
                      <td>
                        {confirming === p.pattern ? (
                          <>
                            <div style={{ fontSize: 12.5, marginBottom: 6 }}>
                              The server&apos;s price applies again. A model it has no price for can be refused
                              under a USD budget.
                            </div>
                            <button type="button" className="btn small danger" disabled={busy} onClick={() => remove(p)}>
                              {busy ? "Deleting..." : `Delete ${p.pattern}`}
                            </button>{" "}
                            <button type="button" className="btn small" disabled={busy} onClick={() => setConfirming("")}>
                              Cancel
                            </button>
                          </>
                        ) : (
                          <>
                            {canSet && (
                              <>
                                <button
                                  type="button"
                                  className="btn small"
                                  disabled={busy}
                                  aria-label={`Edit ${p.pattern}`}
                                  onClick={() => edit(p)}
                                >
                                  Edit
                                </button>{" "}
                              </>
                            )}
                            <button
                              type="button"
                              className="btn small danger"
                              disabled={busy}
                              aria-label={`Delete ${p.pattern}`}
                              onClick={() => setConfirming(p.pattern)}
                            >
                              Delete
                            </button>
                          </>
                        )}
                      </td>
                    )}
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )}
      </section>

      {canSet && dialogOpen && (
        <FormDialog
          title={editing ? `Edit ${pattern}` : "Add a price"}
          subtitle="Rates are in USD per 1M tokens and apply to usage recorded from then on."
          size="wide"
          busy={busy && !confirming}
          onClose={closeDialog}
        >
          {dialogError && <div className="gw-error" role="alert">{dialogError}</div>}
          <form onSubmit={save}>
            <div className="gw-form-grid">
              <div className="gw-field">
                <label htmlFor="price-pattern">Model name or pattern</label>
                <input
                  id="price-pattern"
                  ref={patternInput}
                  className="gw-input"
                  required
                  readOnly={editing}
                  placeholder="gpt-6.2-sol or our-vllm-*"
                  value={pattern}
                  onChange={(e) => setPattern(e.target.value)}
                />
              </div>
              {field("input", "Input", "1.80", true)}
              {field("output", "Output", "14.40", true)}
              {field("cached", "Cached input (optional)", "same as input")}
              {field("cacheWrite", "Cache write (optional)", "same as input")}
            </div>
            <p className="muted" style={{ fontSize: 13 }}>
              Some models cost more for long prompts. Fill these in only if yours does.
            </p>
            <div className="gw-form-grid">
              {field("longAbove", "Above this many input tokens", "200000")}
              {field("longInput", "Long-prompt input", "4.00")}
              {field("longOutput", "Long-prompt output", "18.00")}
              {field("longCached", "Long-prompt cached input", "same as input")}
              {field("longCacheWrite", "Long-prompt cache write", "same as input")}
            </div>
            <p className="muted" style={{ fontSize: 13, marginBottom: 0 }}>
              An exact name also covers that model&apos;s dated versions. In a pattern, <code>*</code> matches any
              characters. An exact name wins over a pattern.
            </p>
            <div className="form-dialog-actions">
              <button type="button" className="btn small" disabled={busy && !confirming} onClick={closeDialog}>
                Cancel
              </button>
              <button type="submit" className="btn primary small" disabled={busy || !pattern.trim()}>
                {busy && !confirming ? "Saving…" : "Save price"}
              </button>
            </div>
          </form>
        </FormDialog>
      )}

      <section className="card">
        <h2>Check a model</h2>
        <form onSubmit={check} className="gw-filters">
          <input
            className="gw-input"
            aria-label="Model to check"
            required
            placeholder="gpt-6.2-sol"
            value={model}
            onChange={(e) => setModel(e.target.value)}
          />
          <button type="submit" className="btn small" disabled={!model.trim()}>
            Check price
          </button>
        </form>
        {checkError && <div className="gw-error" role="alert">{checkError}</div>}
        {checked && (
          <div role="status">
            {checked.result.terms ? (
              <>
                <p style={{ margin: 0 }}>
                  <code>{checked.model}</code> costs <strong>{describe(checked.result.terms)}</strong>, from{" "}
                  {SOURCES[checked.result.source]} for <code>{checked.result.pattern}</code>.
                </p>
                {checked.result.serverTerms && (
                  <p className="muted" style={{ marginBottom: 0 }}>
                    It replaces the server&apos;s price: {describe(checked.result.serverTerms)}.
                  </p>
                )}
              </>
            ) : (
              <p style={{ margin: 0 }}>
                <code>{checked.model}</code> has no price, so calls to it can be refused under a USD budget.
              </p>
            )}
          </div>
        )}
      </section>

      <section className="card">
        <h2>Change history</h2>
        {historyError && <div className="gw-error" role="alert">{historyError}</div>}
        {history === null ? (
          <button type="button" className="btn small" onClick={showHistory}>
            Show history
          </button>
        ) : history.length === 0 ? (
          <p className="muted" style={{ margin: 0 }}>No changes yet.</p>
        ) : (
          <>
            <p className="muted" style={{ marginTop: 0, fontSize: 13 }}>The newest 100 changes.</p>
            <div className="gw-table-wrap">
              <table className="gw-table">
                <thead>
                  <tr>
                    <th>Changed</th>
                    <th>Model</th>
                    <th>Before</th>
                    <th>After</th>
                    <th>Changed by</th>
                  </tr>
                </thead>
                <tbody>
                  {history.map((c) => (
                    <tr key={c.changeId}>
                      <td style={{ whiteSpace: "nowrap" }}><LocalTime iso={c.changedAt} /></td>
                      <td style={{ whiteSpace: "nowrap" }}><code>{c.pattern}</code></td>
                      <td>{c.before ? describe(c.before) : "no price"}</td>
                      <td>{c.after ? describe(c.after) : "deleted"}</td>
                      <td>{c.changedBy}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          </>
        )}
      </section>
    </div>
  );
}

function describe(t: GatewayPriceTerms): string {
  const { inputMicros, outputMicros, cachedInputMicros, cacheWriteInputMicros } = t.rates;
  const parts = [`${formatRate(inputMicros)} input`, `${formatRate(outputMicros)} output`];
  if (cachedInputMicros > 0) parts.push(`${formatRate(cachedInputMicros)} cached input`);
  if (cacheWriteInputMicros > 0) parts.push(`${formatRate(cacheWriteInputMicros)} cache write`);
  const long = longPrompts(t);
  return parts.join(", ") + (long ? ` (${long})` : "");
}

function longPrompts(t: GatewayPriceTerms): string {
  const l = t.longRates;
  if (!l) return "";
  const cached = l.cachedInputMicros > 0 ? `, ${formatRate(l.cachedInputMicros)} cached input` : "";
  const cacheWrite = l.cacheWriteInputMicros > 0 ? `, ${formatRate(l.cacheWriteInputMicros)} cache write` : "";
  return `above ${t.longAboveTokens.toLocaleString("en-US")} tokens: ${formatRate(l.inputMicros)} input, ${formatRate(l.outputMicros)} output${cached}${cacheWrite}`;
}


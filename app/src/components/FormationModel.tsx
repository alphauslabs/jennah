"use client";

import { useState, useTransition } from "react";
import { useRouter } from "next/navigation";
import CopyBlock from "@/components/CopyBlock";
import ConfirmDialog from "@/components/ConfirmDialog";
import Select from "@/components/Select";
import type { BedrockSetup, FormationModel as Model, FormationProvider, FormationModelView } from "@/lib/backend";

// FormationModel is the settings section for the enterprise's own formation model
// (add-byo-formation-model). Rendered only for a root or administrator: the
// backend authorizes every one of these calls by that live role, so anyone else
// would be refused, and the setup values it shows grant access to the
// enterprise's own account.
//
// Three steps, in the order a customer meets them: prepare shows the values to
// grant access with, set checks the model with one real formation call and saves
// it only if that works (a failure names the step), and remove asks first.

function label(m: Model): string {
  if (m.provider === "bedrock") return `bedrock:${m.region}/${m.model}`;
  if (m.provider === "anthropic") return m.inferenceGeo ? `anthropic:${m.inferenceGeo}/${m.model}` : `anthropic:${m.model}`;
  if (m.provider === "openai_compatible") {
    let host = m.baseUrl;
    try {
      const u = new URL(m.baseUrl);
      if (u.host) host = u.host;
    } catch {
      // Fall back to the raw base URL when unparseable.
    }
    return `openai_compat:${host}/${m.model}`;
  }
  return `vertex:${m.project}/${m.location}/${m.model}`;
}

function trustPolicy(s: BedrockSetup): string {
  return JSON.stringify(
    {
      Version: "2012-10-17",
      Statement: [
        {
          Effect: "Allow",
          Principal: { AWS: s.principalArn },
          Action: "sts:AssumeRole",
          Condition: { StringEquals: { "sts:ExternalId": s.externalId } },
        },
      ],
    },
    null,
    2,
  );
}

// The step names a failed check reports, in words an administrator acts on, in the
// provider's own terms.
const STEP_HELP: Record<string, string> = {
  access:
    "Check that the role still exists (for example, that its CloudFormation stack was not deleted) and that its trust policy names Jennah's principal with your external ID.",
  model: "Check the model is enabled in that region, its id, and its settings.",
  answer: "Choose a model that supports structured output.",
};
const ANTHROPIC_STEP_HELP: Record<string, string> = {
  access:
    "Check that the API key is still active in the Claude Console and that its workspace may use the model. If it was revoked, set the model again with a new key.",
  model: "Check the model id, that your workspace may use it, its settings, and your organization's credit balance.",
  answer: "Choose a model that supports structured output.",
};
const OPENAI_STEP_HELP: Record<string, string> = {
  access:
    "Check that the endpoint is reachable from Jennah and that the API key (if required) is valid.",
  model: "Check the base URL, the model id, and its settings.",
  answer: "Choose a model that supports OpenAI JSON Schema structured output.",
};

function stepHelp(provider: FormationProvider, step: string): string | undefined {
  const table =
    provider === "anthropic" ? ANTHROPIC_STEP_HELP : provider === "openai_compatible" ? OPENAI_STEP_HELP : STEP_HELP;
  return table[step];
}

// DEFAULT_BEDROCK_MODEL is the inference profile for the model the role template
// (deploy/byo/bedrock-role.yaml) grants by default.
const DEFAULT_BEDROCK_MODEL = "global.anthropic.claude-sonnet-5-5";
const DEFAULT_ANTHROPIC_MODEL = "claude-sonnet-5-5";

function defaultModel(p: FormationProvider | null): string {
  return p === "anthropic" ? DEFAULT_ANTHROPIC_MODEL : p === "bedrock" ? DEFAULT_BEDROCK_MODEL : "";
}

// Required marks a required field's label.
function Required() {
  return (
    <span aria-hidden="true" style={{ color: "var(--danger, #b3261e)" }}>
      {" "}*
    </span>
  );
}

function stepOf(message: string): string {
  const m = /at the (access|model|answer) step/.exec(message);
  return m ? m[1] : "";
}

export default function FormationModel({
  initial,
  planIncludesIt,
  billingHref,
}: {
  initial: FormationModelView;
  planIncludesIt: boolean;
  billingHref?: string;
}) {
  const router = useRouter();
  const current = initial.model;
  // The provider being SET UP, not the one in use: the status above says that.
  // Null until the administrator picks one, so with no model set nothing reads as
  // already chosen. With a model set, it starts on that model's provider.
  const [provider, setProvider] = useState<FormationProvider | null>(current?.provider ?? null);
  const [bedrock, setBedrock] = useState<BedrockSetup | null>(initial.bedrockSetup);
  const [bedrockAmbient, setBedrockAmbient] = useState(current?.provider === "bedrock" && current.roleArn === "");
  const [vertexSA, setVertexSA] = useState(initial.vertexServiceAccount);
  const [form, setForm] = useState({
    roleArn: current?.roleArn ?? "",
    region: current?.region ?? "",
    project: current?.project ?? "",
    location: current?.location ?? "",
    baseUrl: current?.baseUrl ?? "",
    // Pre-filled with the model the CloudFormation template grants by default, so
    // an administrator who launched the stack unchanged can submit as is. Editable:
    // it must be a model the role may invoke.
    // Filled with the chosen provider's default model when one is picked.
    model: current?.model ?? "",
    inferenceGeo: current?.inferenceGeo ?? "",
    // Write-only: never pre-filled, cleared after every save, and sent only when
    // something was typed. Empty keeps the key already set.
    apiKey: "",
    thinkingLevel: current?.thinkingLevel ?? "",
    maxOutputTokens: current?.maxOutputTokens ? String(current.maxOutputTokens) : "",
  });
  // A key is already stored only when the current model is a Claude API model:
  // switching from Bedrock always needs one.
  const keyStored = current?.provider === "anthropic" && current.apiKeyHint !== "";
  const openAIKeyStored = current?.provider === "openai_compatible" && current.apiKeyHint !== "";
  const [busy, setBusy] = useState<"" | "prepare" | "set" | "remove" | "check">("");
  // After a save or remove succeeds, the page re-reads the stored model. That
  // re-read runs as a transition, and the section stays busy until it lands:
  // otherwise the old state shows, idle, between the server's answer and the new
  // state, which reads as if nothing happened.
  const [refreshing, startRefresh] = useTransition();
  const [settled, setSettled] = useState<"" | "set" | "remove">("");
  const working = busy !== "" || refreshing;
  const [checked, setChecked] = useState<{ ok: boolean; step: string; message: string } | null>(null);
  const [error, setError] = useState<{ text: string; help?: string } | null>(null);

  // The Claude API and OpenAI-compatible endpoints have nothing to prepare.
  const prepared =
    provider === null
      ? false
      : provider === "anthropic" || provider === "openai_compatible"
        ? true
        : provider === "bedrock"
          ? bedrock !== null || bedrockAmbient
          : vertexSA !== "";

  function chooseProvider(p: FormationProvider) {
    if (p === provider) return;
    setProvider(p);
    setError(null);
    // Swap a default model for the other provider's default; keep anything typed.
    setForm((f) => ({
      ...f,
      model: f.model === "" || f.model === defaultModel(provider) ? (current?.provider === p ? current.model : defaultModel(p)) : f.model,
      apiKey: "",
    }));
  }

  async function call(method: string, body?: unknown) {
    const res = await fetch("/api/formation-model", {
      method,
      headers: { "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    const j = await res.json().catch(() => ({}));
    return { res, j };
  }

  async function prepare() {
    setBusy("prepare");
    setError(null);
    try {
      if (provider === null) return;
      const { res, j } = await call("POST", { action: "prepare", provider });
      if (!res.ok) {
        setError({ text: j.message || "Could not prepare the setup values." });
        return;
      }
      if (provider === "bedrock") {
        if (j.bedrock) {
          setBedrock(j.bedrock);
          setBedrockAmbient(false);
        } else {
          setBedrockAmbient(true);
        }
      } else {
        setVertexSA(j.vertexServiceAccount);
      }
    } catch {
      setError({ text: "Could not prepare the setup values." });
    } finally {
      setBusy("");
    }
  }

  async function save(e: React.FormEvent) {
    e.preventDefault();
    setBusy("set");
    setError(null);
    try {
      const { res, j } = await call("PUT", {
        provider,
        ...form,
        maxOutputTokens: form.maxOutputTokens ? Number(form.maxOutputTokens) : 0,
      });
      if (!res.ok) {
        const message: string = j.message || "Could not save the formation model.";
        const step = j.reason === "FORMATION_MODEL_PROBE_FAILED" ? stepOf(message) : "";
        setError({ text: message, help: provider ? stepHelp(provider, step) : undefined });
        return;
      }
      setForm((f) => ({ ...f, apiKey: "" }));
      setSettled("set");
      startRefresh(() => router.refresh());
    } catch {
      setError({ text: "Could not save the formation model." });
    } finally {
      // The key leaves this component's state whether the save worked or not.
      setForm((f) => ({ ...f, apiKey: "" }));
      setBusy("");
    }
  }

  // check runs the same check a save runs, against the model as it is set, and
  // changes nothing: the way to find out why formations are failing.
  async function check() {
    setBusy("check");
    setError(null);
    setChecked(null);
    try {
      const { res, j } = await call("POST", { action: "check" });
      if (!res.ok) {
        setError({ text: j.message || "Could not check the formation model." });
        return;
      }
      setChecked({ ok: j.ok === true, step: j.step || "", message: j.message || "" });
    } catch {
      setError({ text: "Could not check the formation model." });
    } finally {
      setBusy("");
    }
  }

  const [confirmRemove, setConfirmRemove] = useState(false);

  async function executeRemove() {
    setConfirmRemove(false);
    setBusy("remove");
    setError(null);
    try {
      const { res, j } = await call("DELETE");
      if (!res.ok) {
        setError({ text: j.message || "Could not remove the formation model." });
        return;
      }
      setSettled("remove");
      startRefresh(() => router.refresh());
    } catch {
      setError({ text: "Could not remove the formation model." });
    } finally {
      setBusy("");
    }
  }

  function remove() {
    setConfirmRemove(true);
  }

  const set = (k: keyof typeof form) => (e: React.ChangeEvent<HTMLInputElement | HTMLSelectElement>) =>
    setForm({ ...form, [k]: e.target.value });

  return (
    <div className="stack">
      {/* The status, first and unmistakable: which model formation runs on right
          now. Everything below it is how to change that. */}
      <div className="row">
        <div>
          <div style={{ display: "flex", alignItems: "center", gap: 8, flexWrap: "wrap" }}>
            <span style={{ fontWeight: 600 }}>Status</span>
            {current ? (
              <span className="tag tag-active">Your own model</span>
            ) : (
              <span className="tag">Default: Jennah&apos;s model</span>
            )}
            {current && !planIncludesIt ? <span className="tag">Formations refused: plan</span> : null}
          </div>
          {current ? (
            <p className="muted" style={{ margin: "6px 0 0" }}>
              Formation runs on <code>{label(current)}</code>. Thinking{" "}
              {current.thinkingLevel || "provider default"}, output bound{" "}
              {current.maxOutputTokens || "provider default"}
              {current.updatedBy ? `, set by ${current.updatedBy}` : ""}
              {current.apiKeyHint ? <>, API key <code>…{current.apiKeyHint}</code></> : null}. These formations
              consume no formation units.
            </p>
          ) : (
            <p className="muted" style={{ margin: "6px 0 0" }}>
              {billingHref
                ? "Formation runs on the model Jennah provides, and consumes formation units. You can run it on your own model in Amazon Bedrock or on the Claude API instead."
                : "Formation runs on the deployment's default model (or is disabled until configured). You can run it on your own model in Amazon Bedrock, on the Claude API, or on an OpenAI-compatible endpoint."}
            </p>
          )}
        </div>
        {current ? (
          <div style={{ display: "flex", gap: 8, flexShrink: 0 }}>
            <button className="btn small" type="button" onClick={check} disabled={working} style={{ whiteSpace: "nowrap" }}>
              {busy === "check" ? "Checking…" : "Check now"}
            </button>
            <button className="btn danger small" type="button" onClick={remove} disabled={working} style={{ whiteSpace: "nowrap" }}>
              {busy === "remove" ? "Removing…" : refreshing && settled === "remove" ? "Removed. Updating…" : "Remove"}
            </button>
          </div>
        ) : null}
      </div>

      {checked &&
        (checked.ok ? (
          <p style={{ margin: 0 }}>
            <span className="tag tag-active">Works</span>{" "}
            <span className="muted">Connection verified. Test calls are billed by your model provider.</span>
          </p>
        ) : (
          <div className="auth-error" role="alert">
            Verification failed at the <strong>{checked.step}</strong> step. Formations will fail
            until resolved and do not fall back to Jennah&apos;s default model.
            <div style={{ marginTop: 8 }}>{checked.message}</div>
            {current && stepHelp(current.provider, checked.step) ? (
              <div style={{ marginTop: 8 }}>{stepHelp(current.provider, checked.step)}</div>
            ) : null}
          </div>
        ))}

      {!planIncludesIt ? (
        <p className="muted" style={{ margin: 0 }}>
          Your plan doesn&apos;t include your own formation model. It&apos;s included in
          Pro, Scale, Team, and Enterprise.
          {billingHref ? (
            <>
              {" "}
              <a href={billingHref}>See your plan</a>.
            </>
          ) : null}
          {current ? " Until then, formations are refused; remove the model to use Jennah's." : ""}
        </p>
      ) : (
        <>
          {error && (
            <div className="auth-error" role="alert">
              {error.text}
              {error.help ? <div style={{ marginTop: 8 }}>{error.help}</div> : null}
            </div>
          )}

          {/* Bedrock or the Claude API. Vertex is built but deferred
              (add-byo-vertex-formation-model), so it is not offered; the rest of
              this component still handles a vertex model, so a configured one
              renders correctly. */}
          {provider !== "vertex" ? (
            <fieldset role="radiogroup" style={{ border: 0, padding: 0, margin: 0 }}>
              <legend style={{ fontWeight: 600, marginBottom: 6 }}>
                {current ? "Provider" : "Use your own model on"}
              </legend>
              <div style={{ display: "flex", gap: 16, flexWrap: "wrap" }}>
                {(
                  [
                    ["bedrock", "Amazon Bedrock", "in your AWS account, through an IAM role"],
                    ["anthropic", "Claude API", "with an API key from your Anthropic organization"],
                    ...(!billingHref || current?.provider === "openai_compatible"
                      ? ([["openai_compatible", "OpenAI-compatible", "agentgateway, vLLM, SGLang, Ollama, or OpenAI"]] as const)
                      : []),
                  ] as const
                ).map(([p, name, how]) => (
                  <label key={p} style={{ display: "flex", gap: 6, alignItems: "baseline", cursor: "pointer" }}>
                    {/* autoComplete off: a browser restoring a radio on reload would
                        show a provider as chosen that the page never chose. */}
                    <input type="radio" name="formation-provider" checked={provider === p}
                      onChange={() => chooseProvider(p)} disabled={working} autoComplete="off" />
                    <span>
                      <strong>{name}</strong> <span className="muted">{how}</span>
                    </span>
                  </label>
                ))}
              </div>
            </fieldset>
          ) : null}

          {provider !== null && (
            <div>
              <h3 style={{ margin: "8px 0" }}>1. Grant access</h3>
              {provider === "anthropic" ? (
                <p className="muted" style={{ marginTop: 0 }}>
                  Create an API key in the{" "}
                  <a href="https://platform.claude.com/" target="_blank" rel="noreferrer">Claude Console</a>, preferably
                  in a dedicated workspace with a spend limit. Ensure the workspace has access to your selected model.
                  After saving, only the last four characters of the key are displayed.
                </p>
              ) : provider === "openai_compatible" ? (
                <p className="muted" style={{ marginTop: 0 }}>
                  Point Jennah at any OpenAI-compatible <code>/chat/completions</code> endpoint that supports JSON
                  Schema structured outputs (such as <code>agentgateway</code>, vLLM, SGLang, Ollama, or OpenAI).
                  Leave the API key empty for keyless local or in-VPC endpoints; when supplied, only the last four
                  characters are displayed after saving.
                </p>
              ) : !prepared ? (
                <button className="btn" type="button" onClick={prepare} disabled={working}>
                  {busy === "prepare" ? "Preparing…" : "Show access configuration values"}
                </button>
              ) : provider === "bedrock" && bedrockAmbient && !bedrock ? (
                <p className="muted" style={{ marginTop: 0 }}>
                  This deployment uses its ambient AWS IAM role (IRSA, EKS Pod Identity, ECS task role, or EC2 instance
                  profile). Grant <code>bedrock:InvokeModel</code> to that role and leave Role ARN empty below.
                </p>
              ) : provider === "bedrock" && bedrock ? (
                <>
                  {bedrock.launchStackUrl ? (
                    <div style={{ marginBottom: 12 }}>
                      <p className="muted" style={{ marginTop: 0 }}>
                        Create the IAM role using Jennah&apos;s CloudFormation template, which pre-fills
                        your external ID. After creating the stack, copy the <code>RoleArn</code> output
                        into the field below.
                      </p>
                      <a className="btn primary" href={bedrock.launchStackUrl} target="_blank" rel="noreferrer">
                        Launch stack in AWS →
                      </a>
                    </div>
                  ) : null}
                  <p className="muted" style={{ marginTop: 0 }}>
                    {bedrock.launchStackUrl ? "Or create it yourself: c" : "C"}reate a role in your AWS account with this trust policy, and allow it{" "}
                    <code>bedrock:InvokeModel</code> on your model. External ID{" "}
                    <code>{bedrock.externalId}</code>; calls use the session name{" "}
                    <code>{bedrock.sessionName}</code>.
                  </p>
                  <CopyBlock code={trustPolicy(bedrock)} wrap />
                </>
              ) : (
                <>
                  <p className="muted" style={{ marginTop: 0 }}>
                    Grant this service account <code>roles/aiplatform.user</code> in the project
                    that serves your model:
                  </p>
                  <CopyBlock code={vertexSA} wrap />
                </>
              )}
            </div>

          )}

          {prepared && (
            <form onSubmit={save}>
              <h3 style={{ margin: "8px 0" }}>2. Set the model</h3>
              <div className="agent-create-fields" style={{ alignItems: "flex-start" }}>
                {provider === "anthropic" ? (
                  <>
                    <label className="field">
                      <span className="field-label">API key{keyStored ? null : <Required />}</span>
                      <input className="input" type="password" value={form.apiKey} onChange={set("apiKey")}
                        autoComplete="off" spellCheck={false} name="anthropic-api-key"
                        placeholder={keyStored ? `…${current?.apiKeyHint} (leave empty to keep it)` : "sk-ant-…"}
                        required={!keyStored} />
                      <span className="muted" style={{ fontSize: 12 }}>
                        {keyStored
                          ? "Leave empty to keep the key that is set. A new key replaces it, and the old one is destroyed."
                          : "Never shown again once saved."}
                      </span>
                    </label>
                    <label className="field">
                      <span className="field-label">Inference geography</span>
                      <Select
                        aria-label="Inference geography"
                        value={form.inferenceGeo}
                        onChange={(v) => setForm((f) => ({ ...f, inferenceGeo: v }))}
                        options={[
                          { value: "", label: "API default" },
                          { value: "us", label: "United States (us)" },
                        ]}
                      />
                      <span className="muted" style={{ fontSize: 12 }}>
                        Where the Claude API runs inference for every formation.
                      </span>
                    </label>
                  </>
                ) : provider === "openai_compatible" ? (
                  <>
                    <label className="field">
                      <span className="field-label">Base URL<Required /></span>
                      <input className="input" type="url" value={form.baseUrl} onChange={set("baseUrl")}
                        placeholder="http://agentgateway:3000/v1" required />
                      <span className="muted" style={{ fontSize: 12 }}>
                        OpenAI-compatible base URL (<code>http://</code> or <code>https://</code>, without <code>/chat/completions</code>).
                      </span>
                    </label>
                    <label className="field">
                      <span className="field-label">API key</span>
                      <input className="input" type="password" value={form.apiKey} onChange={set("apiKey")}
                        autoComplete="off" spellCheck={false} name="openai-api-key"
                        placeholder={openAIKeyStored ? `…${current?.apiKeyHint} (leave empty to keep it)` : "Optional for keyless endpoints"} />
                      <span className="muted" style={{ fontSize: 12 }}>
                        {openAIKeyStored
                          ? "Leave empty to keep the key that is set. A new key replaces it."
                          : "Optional for local or in-VPC endpoints. Never shown again once saved."}
                      </span>
                    </label>
                  </>
                ) : provider === "bedrock" ? (
                  <>
                    <label className="field">
                      <span className="field-label">Role ARN{bedrockAmbient ? null : <Required />}</span>
                      <input className="input" value={form.roleArn} onChange={set("roleArn")}
                        placeholder={bedrockAmbient ? "Leave empty for ambient IAM role" : "arn:aws:iam::<account>:role/jennah-formation"}
                        required={!bedrockAmbient} />
                      <span className="muted" style={{ fontSize: 12 }}>
                        {bedrockAmbient
                          ? "Leave empty to use the server's ambient AWS IAM role."
                          : <>The stack&apos;s <code>RoleArn</code> output, or the role you created yourself.</>}
                      </span>
                    </label>
                    <label className="field">
                      <span className="field-label">Bedrock region<Required /></span>
                      <input className="input" value={form.region} onChange={set("region")} placeholder="e.g. ap-northeast-1" required />
                      {/* Not where the stack was created: IAM roles are global, so that
                          region does not matter here. This is where calls are sent. */}
                      <span className="muted" style={{ fontSize: 12 }}>
                        Where Jennah sends Bedrock calls. It need not be the region the stack was created in.
                      </span>
                    </label>
                  </>
                ) : (
                  <>
                    <label className="field">
                      <span className="field-label">Project</span>
                      <input className="input" value={form.project} onChange={set("project")} required />
                    </label>
                    <label className="field">
                      <span className="field-label">Location</span>
                      <input className="input" value={form.location} onChange={set("location")} placeholder="us-central1" required />
                    </label>
                  </>
                )}
                <label className="field">
                  <span className="field-label">Model<Required /></span>
                  <input className="input" value={form.model} onChange={set("model")}
                    placeholder={
                      provider === "anthropic"
                        ? "e.g. claude-sonnet-5-5"
                        : provider === "openai_compatible"
                          ? "e.g. gpt-4o-mini or qwen2.5:14b"
                          : provider === "bedrock"
                            ? "e.g. global.anthropic.claude-sonnet-5-5"
                            : "e.g. gemini-3.8-flash"
                    }
                    required />
                  {provider === "anthropic" ? (
                    <span className="muted" style={{ fontSize: 12 }}>A Claude model id your workspace may use.</span>
                  ) : provider === "openai_compatible" ? (
                    <span className="muted" style={{ fontSize: 12 }}>A model id served by the endpoint that supports JSON Schema structured output.</span>
                  ) : (
                    <span className="muted" style={{ fontSize: 12 }}>
                      A model or inference profile your role may invoke. The template grants Claude Sonnet 5.5 by default.{" "}
                      <a href="https://docs.aws.amazon.com/bedrock/latest/userguide/inference-profiles-support.html" target="_blank" rel="noreferrer">
                        Inference profile IDs
                      </a>
                    </span>
                  )}
                </label>
              </div>
              <div className="agent-create-fields" style={{ marginTop: 16 }}>
                <label className="field">
                  <span className="field-label">Thinking</span>
                  <Select
                    aria-label="Thinking"
                    value={form.thinkingLevel}
                    onChange={(v) => setForm((f) => ({ ...f, thinkingLevel: v }))}
                    options={[
                      { value: "", label: "Provider default" },
                      { value: "low", label: "Low" },
                      { value: "medium", label: "Medium" },
                      { value: "high", label: "High" },
                    ]}
                  />
                </label>
                <label className="field">
                  <span className="field-label">Output bound per call</span>
                  <input className="input" type="number" min={0} max={65536} value={form.maxOutputTokens}
                    onChange={set("maxOutputTokens")} placeholder="Provider default" />
                </label>
              </div>
              <p className="muted">
                Saving makes one formation call against the model first, billed by your
                provider, and saves only if it works. Every formation makes two calls.
              </p>
              <div className="create-actions">
                <button className="btn primary" type="submit" disabled={working}>
                  {busy === "set"
                    ? "Checking the model…"
                    : refreshing && settled === "set"
                      ? "Saved. Updating…"
                      : current
                        ? "Check and replace"
                        : "Check and save"}
                </button>
              </div>
            </form>
          )}
        </>
      )}
      {confirmRemove && (
        <ConfirmDialog
          title={`Remove ${current ? label(current) : "the formation model"}?`}
          message={
            "Formation will run on Jennah's model again from the next request, and consume formation units. " +
            (current?.provider === "anthropic" || (current?.provider === "openai_compatible" && current.apiKeyHint)
              ? "No memory is removed. The stored API key is destroyed, so setting a keyed model again needs a key."
              : "No memory is removed, and the setup values stay, so setting a model again needs no change in your account.")
          }
          confirmLabel="Remove model"
          busy={working}
          onCancel={() => setConfirmRemove(false)}
          onConfirm={() => void executeRemove()}
        />
      )}
    </div>
  );
}

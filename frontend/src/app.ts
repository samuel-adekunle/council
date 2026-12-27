import {
  SANITIZER_CONFIG,
  formatConsensus,
  formatDebateMetaStats,
  formatRate,
  formatRawTokens,
  formatSpendCap,
  formatTokens,
  formatTurnFooterCost,
  formatVoteBadge,
  markdownToHTML,
  parseSSEData,
  privacyLabel,
  roundHeading,
  shouldRevealNames,
  streamKey,
  stripVoteFencePreview,
  tokenizeInlineMarkdown,
} from "./helpers";
import type {
  ApiErrorResponse,
  CatalogResponse,
  ChairDeltaPayload,
  ChairStartPayload,
  Debate,
  DebateFull,
  DebateListResponse,
  Interjection,
  ModelSpec,
  Preset,
  RoundCompletePayload,
  StartDebateRequest,
  StreamingTurn,
  TokenDeltaPayload,
  Turn,
  TurnStartPayload,
} from "./types";

interface SanitizerOptions {
  sanitizer: {
    elements: string[];
    attributes: string[];
  };
}

interface ElementWithSetHTML extends HTMLElement {
  setHTML(html: string, options?: SanitizerOptions): void;
}

interface DialogWithClosedBy extends HTMLDialogElement {
  closedBy?: string;
}

interface AppState {
  models: ModelSpec[];
  presets: Preset[];
  modelMap: Map<string, ModelSpec>;
  debates: Debate[];
  activeId: string | null;
  activeDebate: Debate | null;
  turns: Turn[];
  interjections: Interjection[];
  streaming: Map<string, StreamingTurn>;
  chairStreamText: string;
  eventSource: EventSource | null;
  revealNames: boolean;
  pendingDeleteId: string | null;
}

const state: AppState = {
  models: [],
  presets: [],
  modelMap: new Map<string, ModelSpec>(),
  debates: [],
  activeId: null,
  activeDebate: null,
  turns: [],
  interjections: [],
  streaming: new Map<string, StreamingTurn>(),
  chairStreamText: "",
  eventSource: null,
  revealNames: false,
  pendingDeleteId: null,
};

function getEl<T extends HTMLElement>(id: string): T {
  const el = document.getElementById(id);
  if (!el) {
    throw new Error(`Missing required element #${id}`);
  }
  return el as T;
}

function hasSetHTML(el: HTMLElement): el is ElementWithSetHTML {
  return "setHTML" in Element.prototype && typeof (el as Partial<ElementWithSetHTML>).setHTML === "function";
}

function isTurn(item: Turn | StreamingTurn): item is Turn {
  return !("text" in item);
}

// --- Theme Toggle ---
function currentSystemDark(): boolean {
  return window.matchMedia("(prefers-color-scheme: dark)").matches;
}

function getStoredScheme(): string | null {
  try {
    return localStorage.getItem("color-scheme");
  } catch {
    return null;
  }
}

function applySchemeMeta(value: string | null): void {
  const meta = document.querySelector<HTMLMetaElement>('meta[name="color-scheme"]');
  if (meta) meta.content = value || "light dark";
}

function toggleTheme(): void {
  const stored = getStoredScheme();
  const isDarkRendered = stored ? stored === "dark" : currentSystemDark();
  const target = isDarkRendered ? "light" : "dark";
  const systemScheme = currentSystemDark() ? "dark" : "light";
  try {
    if (target === systemScheme) {
      localStorage.removeItem("color-scheme");
      applySchemeMeta("light dark");
    } else {
      localStorage.setItem("color-scheme", target);
      applySchemeMeta(target);
    }
  } catch {
    applySchemeMeta(target);
  }
}

getEl<HTMLButtonElement>("theme-toggle").addEventListener("click", toggleTheme);
window.addEventListener("storage", (e: StorageEvent) => {
  if (e.key === "color-scheme") {
    applySchemeMeta(e.newValue ?? "light dark");
  }
});

// --- Dialog light-dismiss fallback for browsers without closedby ---
const deleteDialog = getEl<DialogWithClosedBy>("delete-dialog");
if (!("closedBy" in HTMLDialogElement.prototype)) {
  const outside = (e: PointerEvent, dialog: HTMLDialogElement): boolean => {
    const r = dialog.getBoundingClientRect();
    return e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom;
  };
  let pressedOutside = false;
  deleteDialog.addEventListener("pointerdown", (e: PointerEvent) => {
    pressedOutside = outside(e, deleteDialog);
  });
  deleteDialog.addEventListener("pointerup", (e: PointerEvent) => {
    if (pressedOutside && outside(e, deleteDialog)) deleteDialog.close();
  });
}

function showBanner(id: string, msg: string): void {
  const el = getEl<HTMLElement>(id);
  el.textContent = msg;
  el.hidden = false;
}

function hideBanner(id: string): void {
  const el = getEl<HTMLElement>(id);
  el.textContent = "";
  el.hidden = true;
}

async function readErrorMessage(res: Response, fallback: string): Promise<string> {
  try {
    const data = (await res.json()) as Partial<ApiErrorResponse>;
    if (data && typeof data.error === "string" && data.error.trim()) {
      return data.error.trim();
    }
  } catch {
    // Non-JSON response body
  }
  return `${fallback} (HTTP ${res.status})`;
}

deleteDialog.addEventListener("close", async () => {
  const choice = deleteDialog.returnValue;
  deleteDialog.returnValue = "";
  const id = state.pendingDeleteId;
  state.pendingDeleteId = null;
  if (choice === "delete" && id) {
    try {
      const res = await fetch(`/api/debates/${encodeURIComponent(id)}`, { method: "DELETE" });
      if (!res.ok) {
        const msg = await readErrorMessage(res, "Failed to delete debate");
        showBanner(state.activeId ? "action-error" : "form-error", msg);
        return;
      }
      if (state.activeId === id) {
        showComposer();
      }
      await loadDebates();
    } catch (err) {
      showBanner(
        state.activeId ? "action-error" : "form-error",
        err instanceof Error ? err.message : "Failed to delete debate"
      );
    }
  }
});

// --- Safe Markdown Rendering (Sanitizer API with pure DOM fallback) ---
function appendInlineDOM(parent: HTMLElement, text: string): void {
  for (const token of tokenizeInlineMarkdown(text)) {
    if (token.kind === "text") {
      parent.appendChild(document.createTextNode(token.value));
    } else {
      const node = document.createElement(token.kind);
      node.textContent = token.value;
      parent.appendChild(node);
    }
  }
}

function renderMarkdownDOMFallback(el: HTMLElement, md: string): void {
  const frag = document.createDocumentFragment();
  const lines = String(md || "").replace(/\r\n/g, "\n").split("\n");
  let inCode = false;
  let codeBuf: string[] = [];
  let listEl: HTMLUListElement | null = null;

  const flushList = (): void => {
    if (listEl) {
      frag.appendChild(listEl);
      listEl = null;
    }
  };

  for (const rawLine of lines) {
    if (rawLine.startsWith("```")) {
      flushList();
      if (inCode) {
        const pre = document.createElement("pre");
        const code = document.createElement("code");
        code.textContent = codeBuf.join("\n");
        pre.appendChild(code);
        frag.appendChild(pre);
        codeBuf = [];
        inCode = false;
      } else {
        inCode = true;
      }
      continue;
    }
    if (inCode) {
      codeBuf.push(rawLine);
      continue;
    }
    const line = rawLine.trim();
    if (!line) {
      flushList();
      continue;
    }
    if (line.startsWith("### ") || line.startsWith("## ") || line.startsWith("# ")) {
      flushList();
      const tag = line.startsWith("### ") ? "h4" : line.startsWith("## ") ? "h3" : "h2";
      const h = document.createElement(tag);
      appendInlineDOM(h, line.replace(/^#{1,3}\s+/, ""));
      frag.appendChild(h);
    } else if (line.startsWith("> ")) {
      flushList();
      const bq = document.createElement("blockquote");
      appendInlineDOM(bq, line.slice(2));
      frag.appendChild(bq);
    } else if (line.startsWith("- ") || line.startsWith("* ")) {
      if (!listEl) listEl = document.createElement("ul");
      const li = document.createElement("li");
      appendInlineDOM(li, line.slice(2));
      listEl.appendChild(li);
    } else {
      flushList();
      const p = document.createElement("p");
      appendInlineDOM(p, line);
      frag.appendChild(p);
    }
  }
  flushList();
  if (inCode && codeBuf.length > 0) {
    const pre = document.createElement("pre");
    const code = document.createElement("code");
    code.textContent = codeBuf.join("\n");
    pre.appendChild(code);
    frag.appendChild(pre);
  }
  el.replaceChildren(frag);
}

function renderMarkdown(el: HTMLElement, md: string): void {
  if (hasSetHTML(el)) {
    el.setHTML(markdownToHTML(md), { sanitizer: SANITIZER_CONFIG });
  } else {
    renderMarkdownDOMFallback(el, md);
  }
}

// --- Data Loading ---
async function loadModels(): Promise<void> {
  const res = await fetch("/api/models");
  if (!res.ok) {
    throw new Error(await readErrorMessage(res, "Failed to load models"));
  }
  const data = (await res.json()) as CatalogResponse;
  state.models = data.models || [];
  state.presets = data.presets || [];
  state.modelMap = new Map(state.models.map((m) => [m.id, m]));
  renderPresets();
  renderModelPicker();
  renderChairSelect();
}

function renderPresets(): void {
  const row = getEl<HTMLElement>("preset-row");
  row.replaceChildren();
  for (const p of state.presets) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "preset-chip";
    btn.textContent = p.name;
    btn.title = p.description;
    btn.addEventListener("click", () => {
      const target = new Set(p.models);
      document.querySelectorAll<HTMLInputElement>('input[name="panel-model"]').forEach((cb) => {
        cb.checked = target.has(cb.value);
      });
      if (p.chair_model) getEl<HTMLSelectElement>("chair-select").value = p.chair_model;
      updateSelectedCount();
    });
    row.appendChild(btn);
  }
}

function renderModelPicker(): void {
  const container = getEl<HTMLElement>("model-picker");
  container.replaceChildren();
  const groups: ReadonlyArray<readonly [string, string]> = [
    ["opencode-go", "OpenCode Go (0-day ZDR)"],
    ["openrouter", "OpenRouter (Strict ZDR)"],
    ["opencode", "OpenCode Zen (Free ZDR)"],
    ["gemini", "Google Gemini API (55d Retention)"],
    ["vllm", "Self-Hosted (vLLM)"],
  ];
  if (!state.models.length) {
    const empty = document.createElement("p");
    empty.className = "muted";
    empty.textContent =
      "No models loaded. Set GEMINI_API_KEY or OPENROUTER_API_KEY, connect OpenCode Go/Zen, copy config/opencode.example.jsonc, or set COUNCIL_OPENCODE_CONFIG, then reload.";
    container.appendChild(empty);
    updateSelectedCount();
    return;
  }
  const defaultPreset = state.presets.find((p) => p.id === "everyday") ?? state.presets[0];
  const defaultChecked = new Set(
    defaultPreset?.models || state.models.slice(0, 3).map((m) => m.id)
  );

  for (const [key, heading] of groups) {
    const list = state.models.filter((m) => m.provider === key);
    if (!list.length) continue;

    const section = document.createElement("div");
    const h = document.createElement("div");
    h.className = "provider-group-title";
    h.textContent = heading;
    section.appendChild(h);

    const grid = document.createElement("div");
    grid.className = "model-grid";
    for (const m of list) {
      const lbl = document.createElement("label");
      lbl.className = `model-card${m.online ? "" : " offline"}`;
      if (m.privacy_note) lbl.title = m.privacy_note;

      const cb = document.createElement("input");
      cb.type = "checkbox";
      cb.name = "panel-model";
      cb.value = m.id;
      cb.checked = m.online && defaultChecked.has(m.id);
      cb.addEventListener("change", updateSelectedCount);

      const body = document.createElement("div");
      body.className = "model-card-body";

      const name = document.createElement("div");
      name.className = "model-name";
      name.textContent = m.label;

      const meta = document.createElement("div");
      meta.className = "model-meta";

      const badge = document.createElement("span");
      badge.className = `privacy-badge privacy-${m.privacy}`;
      badge.textContent = privacyLabel(m.privacy, m.online);

      const price = document.createElement("span");
      price.textContent = formatRate(m);

      meta.append(badge, price);
      if (m.azure_pinned) {
        const pin = document.createElement("span");
        pin.textContent = "Azure";
        meta.appendChild(pin);
      }

      body.append(name, meta);
      lbl.append(cb, body);
      grid.appendChild(lbl);
    }
    section.appendChild(grid);
    container.appendChild(section);
  }
  updateSelectedCount();
}

function renderChairSelect(): void {
  const sel = getEl<HTMLSelectElement>("chair-select");
  sel.replaceChildren();
  const defaultPreset = state.presets.find((p) => p.id === "everyday") ?? state.presets[0];
  const preferred = defaultPreset?.chair_model || state.models[0]?.id || "";
  for (const m of state.models) {
    const opt = document.createElement("option");
    opt.value = m.id;
    opt.textContent = `${m.label} (${privacyLabel(m.privacy, m.online)}, ${formatRate(m)})`;
    if (m.id === preferred) opt.selected = true;
    sel.appendChild(opt);
  }
}

function updateSelectedCount(): void {
  const count = document.querySelectorAll('input[name="panel-model"]:checked').length;
  getEl<HTMLElement>("selected-count").textContent = `${count} selected`;
}

async function loadDebates(): Promise<void> {
  const res = await fetch("/api/debates");
  if (!res.ok) {
    throw new Error(await readErrorMessage(res, "Failed to load debates"));
  }
  const data = (await res.json()) as DebateListResponse;
  state.debates = data.debates || [];
  renderDebateList();
}

function refreshDebatesQuietly(): void {
  void loadDebates().catch((err: unknown) => {
    showBanner(
      state.activeId ? "action-error" : "form-error",
      err instanceof Error ? err.message : "Failed to refresh debate list"
    );
  });
}

function renderDebateList(): void {
  const list = getEl<HTMLElement>("debate-list");
  list.replaceChildren();
  if (!state.debates.length) {
    const empty = document.createElement("div");
    empty.className = "muted small";
    empty.textContent = "No debates yet.";
    list.appendChild(empty);
    return;
  }
  for (const d of state.debates) {
    const item = document.createElement("div");
    item.className = `debate-item${d.id === state.activeId ? " active" : ""}`;
    item.setAttribute("role", "listitem");

    const top = document.createElement("div");
    top.className = "debate-item-top";

    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "debate-item-title";
    btn.textContent = d.topic;

    const del = document.createElement("button");
    del.type = "button";
    del.className = "del-btn";
    del.title = "Delete debate";
    del.setAttribute("aria-label", `Delete ${d.topic}`);
    del.textContent = "×";
    del.addEventListener("click", (e: MouseEvent) => {
      e.stopPropagation();
      state.pendingDeleteId = d.id;
      deleteDialog.showModal();
    });

    top.append(btn, del);

    const meta = document.createElement("div");
    meta.className = "debate-item-meta";
    const status = document.createElement("span");
    status.className = `status-pill status-${d.status}`;
    status.textContent = d.status;
    const stats = document.createElement("span");
    stats.textContent = formatDebateMetaStats(d.current_round, d.max_rounds, d.total_cost_usd);
    meta.append(status, stats);

    item.addEventListener("click", (e: MouseEvent) => {
      const target = e.target as HTMLElement | null;
      if (target?.closest(".del-btn")) return;
      openDebate(d.id);
    });
    item.append(top, meta);
    list.appendChild(item);
  }
}

// --- Views & SSE ---
function closeStream(): void {
  if (state.eventSource) {
    state.eventSource.close();
    state.eventSource = null;
  }
}

function showComposer(): void {
  closeStream();
  state.activeId = null;
  state.activeDebate = null;
  state.turns = [];
  state.interjections = [];
  state.streaming.clear();
  state.chairStreamText = "";
  getEl<HTMLElement>("composer-view").hidden = false;
  getEl<HTMLElement>("arena-view").hidden = true;
  renderDebateList();
}

function clearArenaView(): void {
  getEl<HTMLElement>("arena-topic").textContent = "Loading debate...";
  getEl<HTMLElement>("arena-context").hidden = true;
  getEl<HTMLElement>("rounds-container").replaceChildren();
  const verdictCard = getEl<HTMLElement>("verdict-card");
  verdictCard.hidden = true;
  getEl<HTMLElement>("verdict-body").replaceChildren();
  getEl<HTMLElement>("verdict-error").hidden = true;
  getEl<HTMLElement>("metric-round").textContent = "0 / 0";
  getEl<HTMLElement>("metric-consensus").textContent = "-";
  getEl<HTMLElement>("consensus-bar").style.width = "0%";
  getEl<HTMLElement>("metric-cost").textContent = "-";
  getEl<HTMLElement>("metric-tokens").textContent = "-";
}

function openDebate(id: string): void {
  closeStream();
  state.activeId = id;
  state.activeDebate = null;
  state.turns = [];
  state.interjections = [];
  state.streaming.clear();
  state.chairStreamText = "";
  state.revealNames = false;
  hideBanner("action-error");
  clearArenaView();
  getEl<HTMLElement>("composer-view").hidden = true;
  getEl<HTMLElement>("arena-view").hidden = false;
  renderDebateList();

  const es = new EventSource(`/api/debates/${encodeURIComponent(id)}/stream`);
  state.eventSource = es;
  const isActive = (): boolean => state.activeId === id && state.eventSource === es;

  es.addEventListener("snapshot", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const payload = parseSSEData<DebateFull>(e.data);
    state.streaming.clear();
    state.chairStreamText = "";
    state.activeDebate = payload.debate;
    state.turns = payload.turns || [];
    state.interjections = payload.interjections || [];
    state.revealNames = shouldRevealNames(payload.debate);
    hideBanner("action-error");
    renderArena();
  });

  es.addEventListener("debate_status", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const debate = parseSSEData<Debate>(e.data);
    state.activeDebate = debate;
    const nextReveal = shouldRevealNames(debate);
    if (nextReveal && !state.revealNames) {
      state.revealNames = true;
      renderArena();
    } else {
      renderArenaHeader();
    }
    refreshDebatesQuietly();
  });

  es.addEventListener("turn_start", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const d = parseSSEData<TurnStartPayload>(e.data);
    const key = streamKey(d.round, d.panelist_index);
    state.streaming.set(key, {
      round: d.round,
      panelist_index: d.panelist_index,
      panelist_label: d.panelist_label,
      model_id: d.model_id,
      model_label: d.model_label,
      privacy: d.privacy,
      text: "",
    });
    renderRounds();
  });

  es.addEventListener("token_delta", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const d = parseSSEData<TokenDeltaPayload>(e.data);
    const key = streamKey(d.round, d.panelist_index);
    const entry = state.streaming.get(key);
    if (!entry) return;
    entry.text += d.delta;
    const bodyEl = document.getElementById(`stream-body-${d.round}-${d.panelist_index}`);
    if (bodyEl) {
      bodyEl.textContent = stripVoteFencePreview(entry.text);
    }
  });

  es.addEventListener("turn_complete", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const turn = parseSSEData<Turn>(e.data);
    const key = streamKey(turn.round, turn.panelist_index);
    state.streaming.delete(key);
    const idx = state.turns.findIndex(
      (t) => t.round === turn.round && t.panelist_index === turn.panelist_index
    );
    if (idx >= 0) state.turns[idx] = turn;
    else state.turns.push(turn);
    renderRounds();
  });

  es.addEventListener("round_complete", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const payload = parseSSEData<RoundCompletePayload>(e.data);
    if (payload.debate) state.activeDebate = payload.debate;
    renderArenaHeader();
    refreshDebatesQuietly();
  });

  es.addEventListener("interjection_added", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const ij = parseSSEData<Interjection>(e.data);
    if (!state.interjections.some((existing) => existing.id === ij.id)) {
      state.interjections.push(ij);
    }
    renderRounds();
  });

  es.addEventListener("chair_start", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const payload = parseSSEData<ChairStartPayload>(e.data);
    if (state.activeDebate) {
      state.activeDebate.status = "synthesizing";
      state.activeDebate.stop_reason = payload.stop_reason;
    }
    state.chairStreamText = "";
    renderArenaHeader();
    renderVerdict(false);
  });

  es.addEventListener("chair_delta", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    const payload = parseSSEData<ChairDeltaPayload>(e.data);
    state.chairStreamText += payload.delta;
    renderVerdict(true);
  });

  es.addEventListener("debate_complete", (e: MessageEvent<string>) => {
    if (!isActive()) return;
    state.activeDebate = parseSSEData<Debate>(e.data);
    state.streaming.clear();
    state.chairStreamText = "";
    state.revealNames = true;
    renderArena();
    refreshDebatesQuietly();
  });
}

function renderArena(): void {
  renderArenaHeader();
  renderVerdict(false);
  renderRounds();
}

function renderArenaHeader(): void {
  const d = state.activeDebate;
  if (!d) return;
  getEl<HTMLElement>("arena-topic").textContent = d.topic;
  const ctxEl = getEl<HTMLElement>("arena-context");
  if (d.context && d.context.trim()) {
    ctxEl.textContent = d.context;
    ctxEl.hidden = false;
  } else {
    ctxEl.hidden = true;
  }
  const statusEl = getEl<HTMLElement>("arena-status");
  statusEl.className = `status-pill status-${d.status}`;
  statusEl.textContent = d.status;

  getEl<HTMLButtonElement>("reveal-btn").textContent = state.revealNames ? "Hide Names" : "Reveal Names";
  getEl<HTMLAnchorElement>("export-link").href = `/api/debates/${encodeURIComponent(d.id)}/export.md`;

  getEl<HTMLElement>("metric-round").textContent = `${d.current_round} / ${d.max_rounds}`;
  const consensus = formatConsensus(d.consensus_rate, d.threshold);
  getEl<HTMLElement>("metric-consensus").textContent = consensus.label;
  getEl<HTMLElement>("consensus-bar").style.width = `${consensus.widthPct}%`;
  getEl<HTMLElement>("metric-cost").textContent = formatSpendCap(d.total_cost_usd, d.budget_usd);
  getEl<HTMLElement>("metric-tokens").textContent = formatTokens(d.total_input_tokens, d.total_output_tokens);

  const isRunning = d.status === "running";
  const isPaused = d.status === "paused";
  const isSynth = d.status === "synthesizing";
  getEl<HTMLButtonElement>("pause-btn").hidden = !isRunning;
  getEl<HTMLButtonElement>("next-btn").hidden = !isPaused;
  getEl<HTMLButtonElement>("synth-btn").hidden = !(isPaused || isRunning);
  getEl<HTMLButtonElement>("cancel-btn").hidden = !(isRunning || isPaused || isSynth);
  getEl<HTMLElement>("chair-interject-box").hidden = !isPaused;
}

function renderVerdict(isStreaming: boolean): void {
  const d = state.activeDebate;
  if (!d) return;
  const text = d.chair_verdict || state.chairStreamText;
  const card = getEl<HTMLElement>("verdict-card");
  if (!text && d.status !== "synthesizing" && !d.chair_error) {
    card.hidden = true;
    return;
  }
  card.hidden = false;
  const chairSpec = state.modelMap.get(d.chair_model);
  getEl<HTMLElement>("verdict-meta").textContent = chairSpec
    ? `Chair: ${chairSpec.label} (${chairSpec.id})`
    : `Chair: ${d.chair_model}`;
  getEl<HTMLElement>("verdict-stop-reason").textContent = d.stop_reason || "synthesizing";
  const verdictErr = getEl<HTMLElement>("verdict-error");
  if (d.chair_error) {
    verdictErr.textContent = `Chair synthesis error: ${d.chair_error}`;
    verdictErr.hidden = false;
  } else {
    verdictErr.textContent = "";
    verdictErr.hidden = true;
  }
  const body = getEl<HTMLElement>("verdict-body");
  if (!text) {
    body.classList.remove("cursor-blink");
    body.replaceChildren();
    return;
  }
  if (isStreaming) {
    body.classList.add("cursor-blink");
    body.textContent = text;
  } else {
    body.classList.remove("cursor-blink");
    renderMarkdown(body, text);
  }
}

function buildTurnCard(turn: Turn | StreamingTurn, isStreaming: boolean): HTMLElement {
  const card = document.createElement("article");
  card.className = `turn-card${isStreaming ? " streaming" : ""}`;

  const head = document.createElement("div");
  head.className = "turn-header";

  const left = document.createElement("div");
  const title = document.createElement("div");
  title.className = "turn-title";
  title.textContent = state.revealNames ? `${turn.panelist_label}: ${turn.model_label}` : turn.panelist_label;

  const sub = document.createElement("div");
  sub.className = "turn-sub";
  if (state.revealNames) {
    const pBadge = document.createElement("span");
    pBadge.className = `privacy-badge privacy-${turn.privacy}`;
    pBadge.textContent = privacyLabel(turn.privacy, true);
    sub.appendChild(pBadge);
    const idSpan = document.createElement("span");
    idSpan.textContent = turn.model_id;
    sub.appendChild(idSpan);
  }
  if (state.revealNames) left.append(title, sub);
  else left.append(title);

  const votes = document.createElement("div");
  votes.className = "vote-cluster";
  if (!isStreaming && isTurn(turn) && !turn.error) {
    const vp = document.createElement("span");
    vp.className = `vote-pill vote-${turn.vote}`;
    vp.textContent = formatVoteBadge(turn.vote, turn.confidence);
    votes.appendChild(vp);
    if (turn.changed_mind) {
      const cm = document.createElement("span");
      cm.className = "badge";
      cm.textContent = "Changed Mind";
      votes.appendChild(cm);
    }
  }
  head.append(left, votes);
  card.appendChild(head);

  if (isStreaming && !isTurn(turn)) {
    const body = document.createElement("div");
    body.id = `stream-body-${turn.round}-${turn.panelist_index}`;
    body.className = "markdown-body cursor-blink";
    body.textContent = stripVoteFencePreview(turn.text);
    card.appendChild(body);
  } else if (isTurn(turn)) {
    if (turn.error) {
      const err = document.createElement("div");
      err.className = "error-banner";
      err.textContent = turn.error;
      card.appendChild(err);
    } else {
      if (turn.stance) {
        const stance = document.createElement("div");
        stance.className = "stance-line";
        stance.textContent = turn.stance;
        card.appendChild(stance);
      }
      const body = document.createElement("div");
      body.className = "markdown-body";
      renderMarkdown(body, turn.clean_markdown || turn.raw_content);
      card.appendChild(body);

      if (turn.blocking_objections && turn.blocking_objections.length) {
        const ob = document.createElement("div");
        ob.className = "objections-box";
        const lbl = document.createElement("strong");
        lbl.textContent = "Blocking objections";
        const ul = document.createElement("ul");
        for (const item of turn.blocking_objections) {
          const li = document.createElement("li");
          li.textContent = item;
          ul.appendChild(li);
        }
        ob.append(lbl, ul);
        card.appendChild(ob);
      }
    }

    const foot = document.createElement("div");
    foot.className = "turn-footer";
    const tok = document.createElement("span");
    tok.textContent = formatRawTokens(turn.input_tokens, turn.output_tokens);
    const cost = document.createElement("span");
    cost.textContent = formatTurnFooterCost(turn.cost_usd, turn.latency_ms);
    foot.append(tok, cost);
    card.appendChild(foot);
  }

  return card;
}

function renderRounds(): void {
  const container = getEl<HTMLElement>("rounds-container");
  container.replaceChildren();

  const roundNums = new Set<number>();
  for (const t of state.turns) roundNums.add(t.round);
  for (const st of state.streaming.values()) roundNums.add(st.round);

  const sorted = [...roundNums].sort((a, b) => a - b);
  for (const r of sorted) {
    const sec = document.createElement("section");
    const head = document.createElement("div");
    head.className = "round-section-header";
    const h2 = document.createElement("h2");
    h2.textContent = roundHeading(r);
    head.appendChild(h2);
    sec.appendChild(head);

    const grid = document.createElement("div");
    grid.className = "turn-grid";

    const roundTurns = state.turns
      .filter((t) => t.round === r)
      .sort((a, b) => a.panelist_index - b.panelist_index);
    const activeStream = [...state.streaming.values()]
      .filter((s) => s.round === r)
      .sort((a, b) => a.panelist_index - b.panelist_index);

    for (const t of roundTurns) grid.appendChild(buildTurnCard(t, false));
    for (const s of activeStream) grid.appendChild(buildTurnCard(s, true));

    sec.appendChild(grid);

    const ijs = state.interjections.filter((ij) => ij.after_round === r);
    for (const ij of ijs) {
      const note = document.createElement("div");
      note.className = "interject-note";
      const b = document.createElement("strong");
      b.textContent = `Chair Interjection (after Round ${r}): `;
      note.append(b, document.createTextNode(ij.content));
      sec.appendChild(note);
    }

    container.appendChild(sec);
  }
}

// --- Event Wiring ---
getEl<HTMLButtonElement>("new-council-btn").addEventListener("click", showComposer);

getEl<HTMLButtonElement>("reveal-btn").addEventListener("click", () => {
  state.revealNames = !state.revealNames;
  renderArenaHeader();
  renderRounds();
});

getEl<HTMLButtonElement>("pause-btn").addEventListener("click", async () => {
  if (!state.activeId) return;
  hideBanner("action-error");
  const pauseBtn = getEl<HTMLButtonElement>("pause-btn");
  pauseBtn.disabled = true;
  try {
    const res = await fetch(`/api/debates/${encodeURIComponent(state.activeId)}/pause`, {
      method: "POST",
    });
    if (!res.ok) {
      showBanner("action-error", await readErrorMessage(res, "Failed to pause debate"));
      pauseBtn.disabled = false;
      return;
    }
    pauseBtn.textContent = "Pausing...";
    setTimeout(() => {
      pauseBtn.textContent = "Pause After Round";
      pauseBtn.disabled = false;
    }, 1500);
  } catch (err) {
    showBanner("action-error", err instanceof Error ? err.message : "Failed to pause debate");
    pauseBtn.disabled = false;
  }
});

async function resumeWithInterjection(): Promise<void> {
  if (!state.activeId) return;
  hideBanner("action-error");
  const input = getEl<HTMLInputElement>("interject-input");
  const nextBtn = getEl<HTMLButtonElement>("next-btn");
  const goBtn = getEl<HTMLButtonElement>("interject-go-btn");
  const txt = input.value.trim();
  nextBtn.disabled = true;
  goBtn.disabled = true;
  try {
    const res = await fetch(`/api/debates/${encodeURIComponent(state.activeId)}/next`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ interjection: txt }),
    });
    if (!res.ok) {
      showBanner("action-error", await readErrorMessage(res, "Failed to resume debate"));
      return;
    }
    input.value = "";
  } catch (err) {
    showBanner("action-error", err instanceof Error ? err.message : "Failed to resume debate");
  } finally {
    nextBtn.disabled = false;
    goBtn.disabled = false;
  }
}

getEl<HTMLButtonElement>("next-btn").addEventListener("click", () => {
  void resumeWithInterjection();
});
getEl<HTMLButtonElement>("interject-go-btn").addEventListener("click", () => {
  void resumeWithInterjection();
});

getEl<HTMLButtonElement>("synth-btn").addEventListener("click", async () => {
  if (!state.activeId) return;
  hideBanner("action-error");
  try {
    const res = await fetch(`/api/debates/${encodeURIComponent(state.activeId)}/synthesize`, {
      method: "POST",
    });
    if (!res.ok) {
      showBanner("action-error", await readErrorMessage(res, "Failed to request synthesis"));
    }
  } catch (err) {
    showBanner("action-error", err instanceof Error ? err.message : "Failed to request synthesis");
  }
});

getEl<HTMLButtonElement>("cancel-btn").addEventListener("click", async () => {
  if (!state.activeId) return;
  hideBanner("action-error");
  try {
    const res = await fetch(`/api/debates/${encodeURIComponent(state.activeId)}/cancel`, {
      method: "POST",
    });
    if (!res.ok) {
      showBanner("action-error", await readErrorMessage(res, "Failed to cancel debate"));
    }
  } catch (err) {
    showBanner("action-error", err instanceof Error ? err.message : "Failed to cancel debate");
  }
});

getEl<HTMLFormElement>("council-form").addEventListener("submit", async (e: SubmitEvent) => {
  e.preventDefault();
  hideBanner("form-error");

  const topic = getEl<HTMLTextAreaElement>("topic-input").value.trim();
  const context = getEl<HTMLTextAreaElement>("context-input").value.trim();
  const models = [...document.querySelectorAll<HTMLInputElement>('input[name="panel-model"]:checked')].map(
    (el) => el.value
  );
  if (!topic) {
    showBanner("form-error", "Enter a debate topic.");
    return;
  }
  if (models.length < 2) {
    showBanner("form-error", "Select at least 2 panelists.");
    return;
  }
  const payload: StartDebateRequest = {
    topic,
    context,
    models,
    chair_model: getEl<HTMLSelectElement>("chair-select").value,
    anonymize: getEl<HTMLInputElement>("anonymize-toggle").checked,
    step_by_step: getEl<HTMLInputElement>("step-toggle").checked,
    threshold: Number(getEl<HTMLSelectElement>("threshold-select").value),
    max_rounds: Number(getEl<HTMLInputElement>("rounds-input").value),
    budget_usd: Number(getEl<HTMLInputElement>("budget-input").value),
  };

  const startBtn = getEl<HTMLButtonElement>("start-btn");
  startBtn.disabled = true;
  try {
    const res = await fetch("/api/debates", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(payload),
    });
    if (!res.ok) {
      showBanner("form-error", await readErrorMessage(res, "Failed to start debate"));
      return;
    }
    const data = (await res.json()) as Debate;
    await loadDebates();
    openDebate(data.id);
  } catch (err) {
    showBanner("form-error", err instanceof Error ? err.message : "Failed to start debate");
  } finally {
    startBtn.disabled = false;
  }
});

// Boot
Promise.all([loadModels(), loadDebates()]).catch((err: unknown) => {
  showBanner("form-error", err instanceof Error ? err.message : "Failed to load Council data");
});

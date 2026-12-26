import type { Debate, InlineToken, ModelSpec, ParsedSSEChunk, RawSSEEvent } from "./types";

export const SANITIZER_ELEMENTS = [
  "h2",
  "h3",
  "h4",
  "p",
  "ul",
  "ol",
  "li",
  "strong",
  "em",
  "code",
  "pre",
  "blockquote",
] as const;

export const SANITIZER_CONFIG = {
  elements: [...SANITIZER_ELEMENTS],
  attributes: [] as string[],
};

export const TERMINAL_STATUSES = new Set(["completed", "cancelled", "error"]);

export function escapeHTML(str: unknown): string {
  return String(str)
    .replaceAll("&", "&amp;")
    .replaceAll("<", "&lt;")
    .replaceAll(">", "&gt;")
    .replaceAll('"', "&quot;")
    .replaceAll("'", "&#39;");
}

export function tokenizeInlineMarkdown(text: string): InlineToken[] {
  const tokenRe = /(`[^`]+`|\*\*[^*]+\*\*|\*[^*]+\*)/g;
  const tokens: InlineToken[] = [];
  let last = 0;

  for (const match of text.matchAll(tokenRe)) {
    const index = match.index ?? 0;
    const tok = match[0];
    if (index > last) {
      tokens.push({ kind: "text", value: text.slice(last, index) });
    }
    if (tok.startsWith("`")) {
      tokens.push({ kind: "code", value: tok.slice(1, -1) });
    } else if (tok.startsWith("**")) {
      tokens.push({ kind: "strong", value: tok.slice(2, -2) });
    } else {
      tokens.push({ kind: "em", value: tok.slice(1, -1) });
    }
    last = index + tok.length;
  }

  if (last < text.length) {
    tokens.push({ kind: "text", value: text.slice(last) });
  }
  return tokens;
}

export function inlineMarkdownToHTML(line: string): string {
  let s = escapeHTML(line);
  s = s.replace(/`([^`]+)`/g, "<code>$1</code>");
  s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
  s = s.replace(/\*([^*]+)\*/g, "<em>$1</em>");
  return s;
}

export function markdownToHTML(md: string | null | undefined): string {
  const lines = String(md ?? "").replace(/\r\n/g, "\n").split("\n");
  const out: string[] = [];
  let inCode = false;
  let codeBuf: string[] = [];
  let inList = false;

  const closeList = (): void => {
    if (inList) {
      out.push("</ul>");
      inList = false;
    }
  };

  for (const rawLine of lines) {
    if (rawLine.startsWith("```")) {
      closeList();
      if (inCode) {
        out.push(`<pre><code>${escapeHTML(codeBuf.join("\n"))}</code></pre>`);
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
      closeList();
      continue;
    }
    if (line.startsWith("### ")) {
      closeList();
      out.push(`<h4>${inlineMarkdownToHTML(line.slice(4))}</h4>`);
    } else if (line.startsWith("## ")) {
      closeList();
      out.push(`<h3>${inlineMarkdownToHTML(line.slice(3))}</h3>`);
    } else if (line.startsWith("# ")) {
      closeList();
      out.push(`<h2>${inlineMarkdownToHTML(line.slice(2))}</h2>`);
    } else if (line.startsWith("> ")) {
      closeList();
      out.push(`<blockquote>${inlineMarkdownToHTML(line.slice(2))}</blockquote>`);
    } else if (line.startsWith("- ") || line.startsWith("* ")) {
      if (!inList) {
        out.push("<ul>");
        inList = true;
      }
      out.push(`<li>${inlineMarkdownToHTML(line.slice(2))}</li>`);
    } else {
      closeList();
      out.push(`<p>${inlineMarkdownToHTML(line)}</p>`);
    }
  }

  closeList();
  if (inCode && codeBuf.length > 0) {
    out.push(`<pre><code>${escapeHTML(codeBuf.join("\n"))}</code></pre>`);
  }
  return out.join("\n");
}

export function privacyLabel(privacy: string, online = true): string {
  if (privacy === "strict-zdr") return "Strict ZDR";
  if (privacy === "go-zdr") return "OpenCode Go ZDR";
  if (privacy === "zen-zdr") return "Zen ZDR";
  if (privacy === "55d-log") return "55d Log";
  if (privacy === "self-hosted") return online ? "Self-Hosted" : "Offline";
  return privacy || "";
}

export function formatRate(model: Pick<ModelSpec, "input_per_1m" | "output_per_1m">): string {
  if (model.input_per_1m === 0 && model.output_per_1m === 0) return "$0";
  return `$${model.input_per_1m}/$${model.output_per_1m}`;
}

export function stripVoteFencePreview(text: string | null | undefined): string {
  return String(text ?? "").replace(/```council-vote[\s\S]*$/i, "").trim();
}

export function streamKey(round: number, panelistIndex: number): string {
  return `${round}:${panelistIndex}`;
}

export function formatVoteBadge(vote: string, confidence: number | null | undefined): string {
  const pct = Math.round((confidence ?? 0) * 100);
  return `${vote} ${pct}%`;
}

export function formatConsensus(
  consensusRate: number | null | undefined,
  threshold: number | null | undefined
): { pct: number; thresholdPct: number; label: string; widthPct: number } {
  const pct = Math.round((consensusRate ?? 0) * 100);
  const thresholdPct = Math.round((threshold ?? 0.75) * 100);
  return {
    pct,
    thresholdPct,
    label: `${pct}% / ${thresholdPct}%`,
    widthPct: Math.min(100, pct),
  };
}

export function formatSpendCap(
  totalCostUSD: number | null | undefined,
  budgetUSD: number | null | undefined
): string {
  return `$${Number(totalCostUSD || 0).toFixed(4)} / $${Number(budgetUSD || 0).toFixed(2)}`;
}

export function formatDebateMetaStats(
  currentRound: number,
  maxRounds: number,
  totalCostUSD: number | null | undefined
): string {
  return `R${currentRound}/${maxRounds} · $${Number(totalCostUSD || 0).toFixed(3)}`;
}

export function formatTurnFooterCost(costUSD: number | null | undefined, latencyMS: number | null | undefined): string {
  return `$${Number(costUSD || 0).toFixed(4)} · ${latencyMS || 0}ms`;
}

export function formatTokens(inputTokens: number | null | undefined, outputTokens: number | null | undefined): string {
  return `${(inputTokens || 0).toLocaleString()} in / ${(outputTokens || 0).toLocaleString()} out`;
}

export function formatRawTokens(inputTokens: number | null | undefined, outputTokens: number | null | undefined): string {
  return `${inputTokens || 0} in / ${outputTokens || 0} out`;
}

export function roundHeading(round: number): string {
  return round === 1 ? "Round 1: Blind Opening" : `Round ${round}: Cross-Examination`;
}

export function shouldRevealNames(debate: Pick<Debate, "anonymize" | "status">): boolean {
  return !debate.anonymize || TERMINAL_STATUSES.has(debate.status);
}

export function parseSSEChunk(buffer: string): ParsedSSEChunk {
  const normalized = buffer.replace(/\r\n/g, "\n").replace(/\r/g, "\n");
  const blocks = normalized.split("\n\n");
  const remainder = blocks.pop() ?? "";
  const events: RawSSEEvent[] = [];

  for (const block of blocks) {
    if (!block) continue;
    let eventName = "message";
    const dataLines: string[] = [];
    let hasField = false;

    for (const line of block.split("\n")) {
      if (!line || line.startsWith(":")) continue;
      const colonIdx = line.indexOf(":");
      const field = colonIdx === -1 ? line : line.slice(0, colonIdx);
      let value = colonIdx === -1 ? "" : line.slice(colonIdx + 1);
      if (value.startsWith(" ")) value = value.slice(1);

      if (field === "event") {
        eventName = value;
        hasField = true;
      } else if (field === "data") {
        dataLines.push(value);
        hasField = true;
      }
    }

    if (hasField) {
      events.push({ event: eventName, data: dataLines.join("\n") });
    }
  }

  return { events, remainder };
}

export function parseSSEData<T>(raw: string): T {
  return JSON.parse(raw) as T;
}

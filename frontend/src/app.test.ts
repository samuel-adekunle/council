import { describe, expect, it } from "bun:test";
import {
  escapeHTML,
  formatConsensus,
  formatDebateMetaStats,
  formatRate,
  formatRawTokens,
  formatSpendCap,
  formatTokens,
  formatTurnFooterCost,
  formatVoteBadge,
  inlineMarkdownToHTML,
  markdownToHTML,
  parseSSEChunk,
  parseSSEData,
  privacyLabel,
  roundHeading,
  shouldRevealNames,
  streamKey,
  stripVoteFencePreview,
  tokenizeInlineMarkdown,
} from "./helpers";

describe("escapeHTML", () => {
  it("escapes HTML metacharacters", () => {
    expect(escapeHTML(`<script>"'&</script>`)).toBe(
      "&lt;script&gt;&quot;&#39;&amp;&lt;/script&gt;"
    );
  });

  it("coerces non-string values safely", () => {
    expect(escapeHTML(42)).toBe("42");
    expect(escapeHTML(null)).toBe("null");
  });
});

describe("markdown helpers", () => {
  it("converts inline formatting and escapes raw HTML", () => {
    expect(inlineMarkdownToHTML("Use `WAL` with **strong** and *em* <b>x</b>")).toBe(
      "Use <code>WAL</code> with <strong>strong</strong> and <em>em</em> &lt;b&gt;x&lt;/b&gt;"
    );
  });

  it("tokenizes inline markdown for DOM fallback rendering", () => {
    expect(tokenizeInlineMarkdown("Use `WAL`, **bold**, and *ital*.")).toEqual([
      { kind: "text", value: "Use " },
      { kind: "code", value: "WAL" },
      { kind: "text", value: ", " },
      { kind: "strong", value: "bold" },
      { kind: "text", value: ", and " },
      { kind: "em", value: "ital" },
      { kind: "text", value: "." },
    ]);
  });

  it("renders headings, lists, blockquotes, paragraphs, and fenced code", () => {
    const md = [
      "# Verdict",
      "## Summary",
      "### Details",
      "> Note",
      "- One",
      "* Two",
      "```ts",
      "const x = '<tag>';",
      "```",
      "Done.",
    ].join("\r\n");

    expect(markdownToHTML(md)).toBe(
      [
        "<h2>Verdict</h2>",
        "<h3>Summary</h3>",
        "<h4>Details</h4>",
        "<blockquote>Note</blockquote>",
        "<ul>",
        "<li>One</li>",
        "<li>Two</li>",
        "</ul>",
        "<pre><code>const x = &#39;&lt;tag&gt;&#39;;</code></pre>",
        "<p>Done.</p>",
      ].join("\n")
    );
  });

  it("flushes unclosed code fences at EOF", () => {
    expect(markdownToHTML("```\nline1\nline2")).toBe(
      "<pre><code>line1\nline2</code></pre>"
    );
  });
});

describe("privacyLabel", () => {
  it("maps every privacy tier badge accurately", () => {
    expect(privacyLabel("strict-zdr", true)).toBe("Strict ZDR");
    expect(privacyLabel("go-zdr", true)).toBe("OpenCode Go ZDR");
    expect(privacyLabel("zen-zdr", true)).toBe("Zen ZDR");
    expect(privacyLabel("55d-log", true)).toBe("55d Log");
    expect(privacyLabel("self-hosted", true)).toBe("Self-Hosted");
    expect(privacyLabel("self-hosted", false)).toBe("Offline");
    expect(privacyLabel("custom-tier", true)).toBe("custom-tier");
    expect(privacyLabel("", true)).toBe("");
  });
});

describe("vote, consensus, and cost formatters", () => {
  it("formats model pricing rates", () => {
    expect(formatRate({ input_per_1m: 0, output_per_1m: 0 })).toBe("$0");
    expect(formatRate({ input_per_1m: 0.15, output_per_1m: 0.6 })).toBe("$0.15/$0.6");
  });

  it("formats vote pills and consensus progress", () => {
    expect(formatVoteBadge("AGREE", 0.876)).toBe("AGREE 88%");
    expect(formatVoteBadge("DISSENT", undefined)).toBe("DISSENT 0%");

    expect(formatConsensus(0.754, 0.75)).toEqual({
      pct: 75,
      thresholdPct: 75,
      label: "75% / 75%",
      widthPct: 75,
    });
    expect(formatConsensus(1.2, undefined)).toEqual({
      pct: 120,
      thresholdPct: 75,
      label: "120% / 75%",
      widthPct: 100,
    });
  });

  it("formats spend caps, metadata stats, and tokens", () => {
    expect(formatSpendCap(0.01234, 0.5)).toBe("$0.0123 / $0.50");
    expect(formatDebateMetaStats(2, 4, 0.1239)).toBe("R2/4 · $0.124");
    expect(formatTurnFooterCost(0.0042, 812)).toBe("$0.0042 · 812ms");
    expect(formatRawTokens(1200, 340)).toBe("1200 in / 340 out");
    expect(formatTokens(1200, 340)).toBe(
      `${(1200).toLocaleString()} in / ${(340).toLocaleString()} out`
    );
  });

  it("strips streaming council-vote fences and generates keys/headings", () => {
    expect(
      stripVoteFencePreview("Opening analysis.\n```council-vote\n{\"vote\":\"AGREE\"")
    ).toBe("Opening analysis.");
    expect(stripVoteFencePreview("Plain text")).toBe("Plain text");
    expect(streamKey(2, 1)).toBe("2:1");
    expect(roundHeading(1)).toBe("Round 1: Blind Opening");
    expect(roundHeading(3)).toBe("Round 3: Cross-Examination");
  });

  it("computes name reveal visibility from anonymize and terminal status", () => {
    expect(shouldRevealNames({ anonymize: false, status: "running" })).toBe(true);
    expect(shouldRevealNames({ anonymize: true, status: "running" })).toBe(false);
    expect(shouldRevealNames({ anonymize: true, status: "paused" })).toBe(false);
    expect(shouldRevealNames({ anonymize: true, status: "synthesizing" })).toBe(false);
    expect(shouldRevealNames({ anonymize: true, status: "completed" })).toBe(true);
    expect(shouldRevealNames({ anonymize: true, status: "cancelled" })).toBe(true);
    expect(shouldRevealNames({ anonymize: true, status: "error" })).toBe(true);
  });
});

describe("SSE chunk parser", () => {
  it("parses multiple events, ignores heartbeat comments, and preserves remainder", () => {
    const chunk = [
      ": ping",
      "",
      "event: turn_start",
      `data: {"round":1,"panelist_index":0}`,
      "",
      "event: token_delta",
      `data: {"round":1,"panelist_index":0,"delta":"hi"}`,
      "",
      "event: chair_delta",
      `data: {"delta":"part`,
    ].join("\r\n");

    const parsed = parseSSEChunk(chunk);
    expect(parsed.events).toEqual([
      { event: "turn_start", data: `{"round":1,"panelist_index":0}` },
      { event: "token_delta", data: `{"round":1,"panelist_index":0,"delta":"hi"}` },
    ]);
    expect(parsed.remainder).toBe(`event: chair_delta\ndata: {"delta":"part`);

    const first = parsed.events[0];
    expect(first).toBeDefined();
    if (!first) throw new Error("expected first SSE event");
    expect(parseSSEData<{ round: number; panelist_index: number }>(first.data)).toEqual({
      round: 1,
      panelist_index: 0,
    });
  });

  it("joins multi-line data fields and defaults unnamed events to message", () => {
    const parsed = parseSSEChunk("data: line1\ndata: line2\n\n");
    expect(parsed.events).toEqual([{ event: "message", data: "line1\nline2" }]);
    expect(parsed.remainder).toBe("");
  });
});

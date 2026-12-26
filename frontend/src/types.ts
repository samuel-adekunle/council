export type ProviderKind = "openrouter" | "opencode-go" | "opencode" | "gemini" | "vllm";

export type PrivacyTier = "strict-zdr" | "go-zdr" | "zen-zdr" | "55d-log" | "self-hosted";

export type DebateStatus =
  | "running"
  | "paused"
  | "synthesizing"
  | "completed"
  | "cancelled"
  | "error";

export interface ModelSpec {
  id: string;
  provider: ProviderKind | string;
  upstream_id: string;
  label: string;
  vendor: string;
  privacy: PrivacyTier | string;
  privacy_note?: string;
  input_per_1m: number;
  cached_per_1m: number;
  output_per_1m: number;
  online: boolean;
  azure_pinned?: boolean;
}

export interface Preset {
  id: string;
  name: string;
  description: string;
  models: string[];
  chair_model: string;
}

export interface CatalogResponse {
  models: ModelSpec[];
  presets: Preset[];
}

export interface Debate {
  id: string;
  topic: string;
  context: string;
  models: string[];
  chair_model: string;
  anonymize: boolean;
  step_by_step: boolean;
  threshold: number;
  max_rounds: number;
  budget_usd: number;
  status: DebateStatus | string;
  stop_reason: string;
  current_round: number;
  total_input_tokens: number;
  total_cached_tokens: number;
  total_output_tokens: number;
  total_cost_usd: number;
  chair_verdict: string;
  chair_error: string;
  error_message: string;
  created_at: string;
  updated_at: string;
  consensus_rate: number;
}

export interface Turn {
  id: number;
  debate_id: string;
  round: number;
  panelist_index: number;
  panelist_label: string;
  model_id: string;
  model_label: string;
  privacy: PrivacyTier | string;
  raw_content: string;
  clean_markdown: string;
  stance: string;
  vote: string;
  confidence: number;
  changed_mind: boolean;
  agreements: string[];
  blocking_objections: string[];
  parse_ok: boolean;
  input_tokens: number;
  cached_tokens: number;
  output_tokens: number;
  reasoning_tokens: number;
  cost_usd: number;
  latency_ms: number;
  error: string;
  created_at: string;
}

export interface Interjection {
  id: number;
  debate_id: string;
  after_round: number;
  content: string;
  created_at: string;
}

export interface DebateFull {
  debate: Debate;
  turns: Turn[];
  interjections: Interjection[];
}

export interface DebateListResponse {
  debates: Debate[];
}

export interface StartDebateRequest {
  topic: string;
  context: string;
  models: string[];
  chair_model: string;
  anonymize: boolean;
  step_by_step: boolean;
  threshold: number;
  max_rounds: number;
  budget_usd: number;
}

export interface ApiErrorResponse {
  error?: string;
}

export interface StreamingTurn {
  round: number;
  panelist_index: number;
  panelist_label: string;
  model_id: string;
  model_label: string;
  privacy: PrivacyTier | string;
  text: string;
}

export interface TurnStartPayload {
  round: number;
  panelist_index: number;
  panelist_label: string;
  model_id: string;
  model_label: string;
  privacy: PrivacyTier | string;
}

export interface TokenDeltaPayload {
  round: number;
  panelist_index: number;
  delta: string;
}

export interface RoundCompletePayload {
  debate_id?: string;
  round?: number;
  summary?: unknown;
  debate?: Debate;
}

export interface ChairStartPayload {
  debate_id?: string;
  chair_model?: string;
  chair_label?: string;
  stop_reason: string;
}

export interface ChairDeltaPayload {
  debate_id?: string;
  delta: string;
}

export interface RawSSEEvent {
  event: string;
  data: string;
}

export interface ParsedSSEChunk {
  events: RawSSEEvent[];
  remainder: string;
}

export type InlineToken =
  | { kind: "text"; value: string }
  | { kind: "code"; value: string }
  | { kind: "strong"; value: string }
  | { kind: "em"; value: string };

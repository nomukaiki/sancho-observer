// Wire types of the collection protocol in its Connect JSON form
// (proto/sancho/collector/v1/collector.proto). 64-bit integers are strings, enums are names.

export type CallStatus =
  | 'CALL_STATUS_UNSPECIFIED'
  | 'CALL_STATUS_OK'
  | 'CALL_STATUS_TOOL_ERROR'
  | 'CALL_STATUS_PROTOCOL_ERROR'
  | 'CALL_STATUS_INPUT_REQUIRED'
  | 'CALL_STATUS_CANCELLED'
  | 'CALL_STATUS_TIMEOUT';

export type Transport =
  | 'TRANSPORT_UNSPECIFIED'
  | 'TRANSPORT_STDIO'
  | 'TRANSPORT_STREAMABLE_HTTP'
  | 'TRANSPORT_SSE'
  | 'TRANSPORT_OTHER';

export interface ClientInfo {
  name?: string;
  version?: string;
  title?: string;
}

export interface Payload {
  argumentsJson?: string;
  resultJson?: string;
  truncated?: boolean;
}

/** One completed MCP request (request + response collapsed). */
export interface McpEvent {
  eventId: string;
  /** Unix epoch nanoseconds, as a decimal string. */
  startTimeUnixNano: string;
  /** Microseconds, as a decimal string. */
  durationUs: string;
  method: string;
  target?: string;
  status: CallStatus;
  errorCode?: number;
  errorMessage?: string;
  client?: ClientInfo;
  protocolVersion?: string;
  transport?: Transport;
  traceId?: string;
  spanId?: string;
  parentSpanId?: string;
  sessionKey?: string;
  jsonrpcRequestId?: string;
  requestBytes?: number;
  responseBytes?: number;
  attributes?: Record<string, string>;
  payload?: Payload;
  /** HTTP User-Agent of the request (HTTP transports only). */
  userAgent?: string;
  /** Pseudonymous end-user id (hashed by default), set by the server author. */
  userId?: string;
  /** Customer account / tenant / workspace id (hashed by default), set by the server author. */
  accountId?: string;
  /** Low-cardinality traits of the user or account (max 8), set by the server author. */
  traits?: Record<string, string>;
  /** Client capability keys, e.g. `elicitation`, `sampling`, `extensions.io.modelcontextprotocol/ui`. */
  clientCapabilities?: string[];
  /** True when the client's capabilities were visible for this request. */
  clientCapabilitiesKnown?: boolean;
}

export interface Resource {
  sdkName: string;
  sdkVersion: string;
  sdkLanguage: string;
  serverName?: string;
  serverVersion?: string;
  instanceId: string;
  attributes?: Record<string, string>;
}

export interface CatalogTool {
  name: string;
  title?: string;
  description?: string;
  inputSchemaJson?: string;
  outputSchemaJson?: string;
}

export interface CatalogPrompt {
  name: string;
  title?: string;
  description?: string;
}

export interface CatalogResource {
  uri: string;
  name?: string;
  description?: string;
  mimeType?: string;
  isTemplate?: boolean;
}

export interface CatalogSnapshot {
  timeUnixNano: string;
  hash: string;
  tools: CatalogTool[];
  prompts: CatalogPrompt[];
  resources: CatalogResource[];
}

export interface ExportRequest {
  resource: Resource;
  events: McpEvent[];
  catalogs: CatalogSnapshot[];
}

export interface ExportResponse {
  acceptedEvents?: number;
  rejectedEvents?: { eventId: string; reason: string }[];
  backoffMs?: number;
}

export type FeedbackRating = 'FEEDBACK_RATING_UNSPECIFIED' | 'FEEDBACK_RATING_POSITIVE' | 'FEEDBACK_RATING_NEGATIVE';

/** Outcome feedback on one call (or a tool in general). */
export interface Feedback {
  feedbackId: string;
  /** Unix epoch nanoseconds, as a decimal string. */
  timeUnixNano: string;
  eventId?: string;
  jsonrpcRequestId?: string;
  sessionKey?: string;
  target?: string;
  rating: FeedbackRating;
  reason?: string;
  attributes?: Record<string, string>;
  /** Who gave the feedback (ADR 0016). */
  source?: FeedbackSource;
  campaignId?: string;
  answers?: FeedbackAnswer[];
  catalogHash?: string;
  toolHash?: string;
  /** The client (agent) that answered. */
  client?: ClientInfo;
  outcome?: FeedbackOutcome;
}

export type FeedbackSource =
  | 'FEEDBACK_SOURCE_UNSPECIFIED'
  | 'FEEDBACK_SOURCE_SDK_API'
  | 'FEEDBACK_SOURCE_AGENT_TOOL'
  | 'FEEDBACK_SOURCE_AGENT_FOLLOW_UP'
  | 'FEEDBACK_SOURCE_AGENT_DEBRIEF';

export type FeedbackOutcome =
  | 'FEEDBACK_OUTCOME_UNSPECIFIED'
  | 'FEEDBACK_OUTCOME_USEFUL'
  | 'FEEDBACK_OUTCOME_PARTLY_USEFUL'
  | 'FEEDBACK_OUTCOME_NOT_USEFUL'
  | 'FEEDBACK_OUTCOME_WRONG_TOOL';

export interface FeedbackAnswer {
  key: string;
  choice?: string;
  text?: string;
  tools?: string[];
}

/** Agent companion configuration (sancho.companion.v1.CompanionConfig, ADR 0016), Connect JSON form. */
export interface CompanionConfig {
  collection?: {
    capturePayloads?: 'PAYLOAD_CAPTURE_UNSPECIFIED' | 'PAYLOAD_CAPTURE_OFF' | 'PAYLOAD_CAPTURE_ARGUMENTS' | 'PAYLOAD_CAPTURE_ARGUMENTS_AND_RESULTS';
    identities?: boolean;
    clientCapabilities?: boolean;
    catalog?: boolean;
    methods?: 'METHOD_SCOPE_UNSPECIFIED' | 'METHOD_SCOPE_CALLS_ONLY';
  };
  surveys?: {
    feedbackTool?: boolean;
    toolName?: string;
    questions?: {
      key?: string;
      text?: string;
      type?: 'ANSWER_TYPE_UNSPECIFIED' | 'ANSWER_TYPE_YES_NO' | 'ANSWER_TYPE_CHOICE' | 'ANSWER_TYPE_TEXT';
      choices?: string[];
      tools?: string[];
    }[];
    campaigns?: {
      id?: string;
      name?: string;
      enabled?: boolean;
      followUp?: boolean;
      debrief?: boolean;
      tools?: string[];
      finishingTools?: string[];
      debriefAfterCalls?: number;
      sampleRate?: number;
      serverVersions?: string[];
      startTime?: string;
      endTime?: string;
    }[];
    maxAsksPerSession?: number;
    minCallsBetweenAsks?: number;
    /** Result rating (ADR 0017). */
    resultRating?: {
      mode?: 'RATING_MODE_UNSPECIFIED' | 'RATING_MODE_OFF' | 'RATING_MODE_AGENT' | 'RATING_MODE_APP';
      toolName?: string;
      resultIdInText?: boolean;
      instructions?: string;
    };
  };
}

export interface GetCompanionConfigResponse {
  notModified?: boolean;
  /** uint64 as a decimal string. */
  revision?: string;
  config?: CompanionConfig;
  pollAfterMs?: number;
}

export interface ExportFeedbackRequest {
  resource: Resource;
  feedback: Feedback[];
}

export interface ExportFeedbackResponse {
  acceptedFeedback?: number;
  rejectedFeedback?: { eventId: string; reason: string }[];
  backoffMs?: number;
}

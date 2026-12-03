//! Connect JSON form of `sancho.collector.v1` (see `proto/sancho/collector/v1`).
//!
//! 64-bit integers are strings and enums are their names, as the protobuf JSON mapping
//! requires.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize, Serializer};

fn u64_as_string<S: Serializer>(v: &u64, s: S) -> Result<S::Ok, S::Error> {
    s.collect_str(v)
}

fn is_zero_u64(v: &u64) -> bool {
    *v == 0
}

fn is_zero_u32(v: &u32) -> bool {
    *v == 0
}

fn is_false(v: &bool) -> bool {
    !*v
}

/// Outcome of one MCP request (`sancho.mcp.v1.CallStatus`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, Serialize)]
#[non_exhaustive]
pub enum CallStatus {
    /// Unknown outcome.
    #[default]
    #[serde(rename = "CALL_STATUS_UNSPECIFIED")]
    Unspecified,
    /// A result was returned.
    #[serde(rename = "CALL_STATUS_OK")]
    Ok,
    /// `tools/call` result with `isError: true`.
    #[serde(rename = "CALL_STATUS_TOOL_ERROR")]
    ToolError,
    /// JSON-RPC error response.
    #[serde(rename = "CALL_STATUS_PROTOCOL_ERROR")]
    ProtocolError,
    /// Result with `resultType: "input_required"`.
    #[serde(rename = "CALL_STATUS_INPUT_REQUIRED")]
    InputRequired,
    /// Cancelled by the client before completion.
    #[serde(rename = "CALL_STATUS_CANCELLED")]
    Cancelled,
    /// The server never answered.
    #[serde(rename = "CALL_STATUS_TIMEOUT")]
    Timeout,
}

/// MCP transport the request arrived on (`sancho.mcp.v1.Transport`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default, Serialize)]
#[non_exhaustive]
pub enum Transport {
    /// Unknown transport.
    #[default]
    #[serde(rename = "TRANSPORT_UNSPECIFIED")]
    Unspecified,
    /// stdio.
    #[serde(rename = "TRANSPORT_STDIO")]
    Stdio,
    /// Streamable HTTP.
    #[serde(rename = "TRANSPORT_STREAMABLE_HTTP")]
    StreamableHttp,
    /// Deprecated HTTP+SSE.
    #[serde(rename = "TRANSPORT_SSE")]
    Sse,
    /// Anything else (in-memory, WebSocket, ...).
    #[serde(rename = "TRANSPORT_OTHER")]
    Other,
}

/// Identity of the MCP client (`sancho.mcp.v1.ClientInfo`).
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ClientInfo {
    /// Client name, e.g. `claude-code`.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    /// Client version.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub version: String,
    /// Human-readable title.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub title: String,
}

/// Captured arguments and result. Only sent when payload capture is enabled.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Payload {
    /// JSON-encoded `params.arguments` (`tools/call`) or `params`.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub arguments_json: String,
    /// JSON-encoded result, or `error.data`.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub result_json: String,
    /// True when either field was truncated.
    #[serde(skip_serializing_if = "is_false")]
    pub truncated: bool,
}

/// One completed MCP request (request and response collapsed).
#[derive(Debug, Clone, Default, PartialEq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct McpEvent {
    /// UUID used by the collector to deduplicate retries. Filled in by
    /// [`Client::record`](crate::Client::record) when empty.
    pub event_id: String,
    /// When the request was received, Unix epoch nanoseconds.
    #[serde(serialize_with = "u64_as_string")]
    pub start_time_unix_nano: u64,
    /// Time from receipt until the response was sent, microseconds.
    #[serde(serialize_with = "u64_as_string", skip_serializing_if = "is_zero_u64")]
    pub duration_us: u64,
    /// JSON-RPC method, e.g. `tools/call`.
    pub method: String,
    /// Tool name, prompt name or resource URI. Empty for other methods.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub target: String,
    /// Outcome.
    pub status: CallStatus,
    /// JSON-RPC error code when `status` is [`CallStatus::ProtocolError`].
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error_code: Option<i32>,
    /// Error message (truncated to 1 KiB).
    #[serde(skip_serializing_if = "String::is_empty")]
    pub error_message: String,
    /// MCP client identity.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub client: Option<ClientInfo>,
    /// MCP protocol revision of the request.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub protocol_version: String,
    /// Transport the request arrived on.
    pub transport: Transport,
    /// W3C trace id (32 hex chars).
    #[serde(skip_serializing_if = "String::is_empty")]
    pub trace_id: String,
    /// W3C span id (16 hex chars).
    #[serde(skip_serializing_if = "String::is_empty")]
    pub span_id: String,
    /// Parent span id from a propagated `traceparent`.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub parent_span_id: String,
    /// Grouping key for calls that belong together (e.g. `Mcp-Session-Id`).
    #[serde(skip_serializing_if = "String::is_empty")]
    pub session_key: String,
    /// JSON-RPC request id as a string.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub jsonrpc_request_id: String,
    /// Serialized size of the JSON-RPC request, bytes.
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub request_bytes: u32,
    /// Serialized size of the JSON-RPC response, bytes.
    #[serde(skip_serializing_if = "is_zero_u32")]
    pub response_bytes: u32,
    /// Free-form, low-cardinality labels.
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub attributes: BTreeMap<String, String>,
    /// Captured payload (opt-in).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub payload: Option<Payload>,
    /// HTTP `User-Agent` of the request (HTTP transports only). The collector uses it to
    /// identify the client when `client` is empty.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub user_agent: String,
}

/// A tool in a [`Catalog`].
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CatalogTool {
    /// Tool name.
    pub name: String,
    /// Display title.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub title: String,
    /// Description.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    /// JSON-encoded input schema.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub input_schema_json: String,
    /// JSON-encoded output schema.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub output_schema_json: String,
}

/// A prompt in a [`Catalog`].
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CatalogPrompt {
    /// Prompt name.
    pub name: String,
    /// Display title.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub title: String,
    /// Description.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
}

/// A resource or resource template in a [`Catalog`].
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CatalogResource {
    /// URI or URI template.
    pub uri: String,
    /// Name.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub name: String,
    /// Description.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub description: String,
    /// MIME type.
    #[serde(skip_serializing_if = "String::is_empty")]
    pub mime_type: String,
    /// True for a URI template.
    #[serde(skip_serializing_if = "is_false")]
    pub is_template: bool,
}

/// The server's tools, prompts and resources.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Catalog {
    /// Tools.
    pub tools: Vec<CatalogTool>,
    /// Prompts.
    pub prompts: Vec<CatalogPrompt>,
    /// Resources and resource templates.
    pub resources: Vec<CatalogResource>,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct CatalogSnapshot {
    #[serde(serialize_with = "u64_as_string")]
    pub time_unix_nano: u64,
    pub hash: String,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub tools: Vec<CatalogTool>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub prompts: Vec<CatalogPrompt>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub resources: Vec<CatalogResource>,
}

#[derive(Debug, Clone, Default, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct Resource {
    pub sdk_name: String,
    pub sdk_version: String,
    pub sdk_language: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub server_name: String,
    #[serde(skip_serializing_if = "String::is_empty")]
    pub server_version: String,
    pub instance_id: String,
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub attributes: BTreeMap<String, String>,
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub(crate) struct ExportRequest<'a> {
    pub resource: &'a Resource,
    #[serde(skip_serializing_if = "<[McpEvent]>::is_empty")]
    pub events: &'a [McpEvent],
    #[serde(skip_serializing_if = "<[CatalogSnapshot]>::is_empty")]
    pub catalogs: &'a [CatalogSnapshot],
}

#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase", default)]
pub(crate) struct ExportResponse {
    pub backoff_ms: u32,
}

/// Connect error body: `{"code": "unavailable", "message": "..."}`.
#[derive(Debug, Default, Deserialize)]
#[serde(default)]
pub(crate) struct ConnectError {
    pub code: String,
    pub message: String,
}

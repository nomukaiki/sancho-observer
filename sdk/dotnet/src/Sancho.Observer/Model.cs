using System.Text.Json.Serialization;

namespace Sancho.Observer;

// Wire model of sancho.collector.v1 in its Connect JSON form: camelCase names, 64-bit
// integers as strings and enums as their proto names.

/// <summary>Outcome of one MCP request.</summary>
[JsonConverter(typeof(CallStatusConverter))]
public enum CallStatus
{
    /// <summary>Not set.</summary>
    Unspecified = 0,
    /// <summary>Result returned (<c>resultType</c> "complete" or absent).</summary>
    Ok = 1,
    /// <summary><c>tools/call</c> result with <c>isError: true</c>.</summary>
    ToolError = 2,
    /// <summary>JSON-RPC error response.</summary>
    ProtocolError = 3,
    /// <summary>Result with <c>resultType: "input_required"</c>.</summary>
    InputRequired = 4,
    /// <summary>Cancelled by the client before completion.</summary>
    Cancelled = 5,
    /// <summary>The server never answered.</summary>
    Timeout = 6,
}

/// <summary>MCP transport a request arrived on.</summary>
[JsonConverter(typeof(TransportConverter))]
public enum McpTransport
{
    /// <summary>Not set.</summary>
    Unspecified = 0,
    /// <summary>stdio.</summary>
    Stdio = 1,
    /// <summary>Streamable HTTP.</summary>
    StreamableHttp = 2,
    /// <summary>Deprecated HTTP+SSE.</summary>
    Sse = 3,
    /// <summary>Anything else.</summary>
    Other = 4,
}

/// <summary>Identity of the MCP client.</summary>
public sealed class ClientInfo
{
    /// <summary>Client name, e.g. <c>claude-code</c>.</summary>
    [JsonPropertyName("name"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? Name { get; set; }

    /// <summary>Client version.</summary>
    [JsonPropertyName("version"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? Version { get; set; }

    /// <summary>Human-readable client title.</summary>
    [JsonPropertyName("title"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? Title { get; set; }
}

/// <summary>Captured request arguments and result (opt-in).</summary>
public sealed class Payload
{
    /// <summary>JSON of <c>params.arguments</c> (tools/call) or <c>params</c>.</summary>
    [JsonPropertyName("argumentsJson"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? ArgumentsJson { get; set; }

    /// <summary>JSON of the result (or <c>error.data</c>).</summary>
    [JsonPropertyName("resultJson"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? ResultJson { get; set; }

    /// <summary>True when either field was truncated.</summary>
    [JsonPropertyName("truncated"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public bool Truncated { get; set; }
}

/// <summary>One completed MCP request (request and response collapsed).</summary>
public sealed class McpEvent
{
    /// <summary>Unique id (UUID); the collector deduplicates on it. Generated when empty.</summary>
    [JsonPropertyName("eventId")]
    public string EventId { get; set; } = "";

    /// <summary>When the request was received, Unix epoch nanoseconds.</summary>
    [JsonPropertyName("startTimeUnixNano"), JsonNumberHandling(JsonNumberHandling.WriteAsString)]
    public ulong StartTimeUnixNano { get; set; }

    /// <summary>Time from receipt until the response was sent, microseconds.</summary>
    [JsonPropertyName("durationUs"), JsonNumberHandling(JsonNumberHandling.WriteAsString)]
    public ulong DurationUs { get; set; }

    /// <summary>JSON-RPC method, e.g. <c>tools/call</c>.</summary>
    [JsonPropertyName("method")]
    public string Method { get; set; } = "";

    /// <summary>Tool / prompt name or resource URI (template).</summary>
    [JsonPropertyName("target"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? Target { get; set; }

    /// <summary>Outcome.</summary>
    [JsonPropertyName("status")]
    public CallStatus Status { get; set; } = CallStatus.Ok;

    /// <summary>JSON-RPC error code for <see cref="CallStatus.ProtocolError"/>.</summary>
    [JsonPropertyName("errorCode"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)]
    public int? ErrorCode { get; set; }

    /// <summary>Error message (max 1 KiB).</summary>
    [JsonPropertyName("errorMessage"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? ErrorMessage { get; set; }

    /// <summary>Calling client.</summary>
    [JsonPropertyName("client"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)]
    public ClientInfo? Client { get; set; }

    /// <summary>MCP protocol revision, e.g. <c>2026-07-28</c>.</summary>
    [JsonPropertyName("protocolVersion"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? ProtocolVersion { get; set; }

    /// <summary>Transport.</summary>
    [JsonPropertyName("transport")]
    public McpTransport Transport { get; set; }

    /// <summary>W3C trace id (32 hex chars).</summary>
    [JsonPropertyName("traceId"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? TraceId { get; set; }

    /// <summary>Span id (16 hex chars).</summary>
    [JsonPropertyName("spanId"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? SpanId { get; set; }

    /// <summary>Parent span id (16 hex chars).</summary>
    [JsonPropertyName("parentSpanId"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? ParentSpanId { get; set; }

    /// <summary>Groups calls that belong together (e.g. <c>Mcp-Session-Id</c>).</summary>
    [JsonPropertyName("sessionKey"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? SessionKey { get; set; }

    /// <summary>JSON-RPC request id as a string.</summary>
    [JsonPropertyName("jsonrpcRequestId"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public string? JsonRpcRequestId { get; set; }

    /// <summary>Serialized size of the request, bytes.</summary>
    [JsonPropertyName("requestBytes"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public uint RequestBytes { get; set; }

    /// <summary>Serialized size of the response, bytes.</summary>
    [JsonPropertyName("responseBytes"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)]
    public uint ResponseBytes { get; set; }

    /// <summary>Low-cardinality labels.</summary>
    [JsonPropertyName("attributes"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)]
    public Dictionary<string, string>? Attributes { get; set; }

    /// <summary>Captured payload (opt-in).</summary>
    [JsonPropertyName("payload"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)]
    public Payload? Payload { get; set; }

    /// <summary>
    /// HTTP <c>User-Agent</c> of the request (HTTP transports only). The collector uses it to
    /// identify the client when <see cref="Client"/> is empty.
    /// </summary>
    [JsonPropertyName("userAgent"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)]
    public string? UserAgent { get; set; }
}

/// <summary>Snapshot of the server's tools, prompts and resources.</summary>
public sealed class CatalogSnapshot
{
    /// <summary>Snapshot time, Unix epoch nanoseconds.</summary>
    [JsonPropertyName("timeUnixNano"), JsonNumberHandling(JsonNumberHandling.WriteAsString)]
    public ulong TimeUnixNano { get; set; }

    /// <summary>Stable hash of the contents.</summary>
    [JsonPropertyName("hash")]
    public string Hash { get; set; } = "";

    /// <summary>Tools.</summary>
    [JsonPropertyName("tools")]
    public List<CatalogTool> Tools { get; set; } = new();

    /// <summary>Prompts.</summary>
    [JsonPropertyName("prompts")]
    public List<CatalogPrompt> Prompts { get; set; } = new();

    /// <summary>Resources and resource templates.</summary>
    [JsonPropertyName("resources")]
    public List<CatalogResource> Resources { get; set; } = new();
}

/// <summary>A tool in a <see cref="CatalogSnapshot"/>.</summary>
public sealed class CatalogTool
{
    /// <summary>Name.</summary>
    [JsonPropertyName("name")] public string Name { get; set; } = "";
    /// <summary>Title.</summary>
    [JsonPropertyName("title"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? Title { get; set; }
    /// <summary>Description.</summary>
    [JsonPropertyName("description"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? Description { get; set; }
    /// <summary>Input JSON schema.</summary>
    [JsonPropertyName("inputSchemaJson"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? InputSchemaJson { get; set; }
    /// <summary>Output JSON schema.</summary>
    [JsonPropertyName("outputSchemaJson"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? OutputSchemaJson { get; set; }
}

/// <summary>A prompt in a <see cref="CatalogSnapshot"/>.</summary>
public sealed class CatalogPrompt
{
    /// <summary>Name.</summary>
    [JsonPropertyName("name")] public string Name { get; set; } = "";
    /// <summary>Title.</summary>
    [JsonPropertyName("title"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? Title { get; set; }
    /// <summary>Description.</summary>
    [JsonPropertyName("description"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? Description { get; set; }
}

/// <summary>A resource or resource template in a <see cref="CatalogSnapshot"/>.</summary>
public sealed class CatalogResource
{
    /// <summary>URI or URI template.</summary>
    [JsonPropertyName("uri")] public string Uri { get; set; } = "";
    /// <summary>Name.</summary>
    [JsonPropertyName("name"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? Name { get; set; }
    /// <summary>Description.</summary>
    [JsonPropertyName("description"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? Description { get; set; }
    /// <summary>MIME type.</summary>
    [JsonPropertyName("mimeType"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? MimeType { get; set; }
    /// <summary>True for URI templates.</summary>
    [JsonPropertyName("isTemplate"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public bool IsTemplate { get; set; }
}

internal sealed class ExportResource
{
    [JsonPropertyName("sdkName")] public string SdkName { get; set; } = "";
    [JsonPropertyName("sdkVersion")] public string SdkVersion { get; set; } = "";
    [JsonPropertyName("sdkLanguage")] public string SdkLanguage { get; set; } = "";
    [JsonPropertyName("serverName"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? ServerName { get; set; }
    [JsonPropertyName("serverVersion"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingDefault)] public string? ServerVersion { get; set; }
    [JsonPropertyName("instanceId")] public string InstanceId { get; set; } = "";
    [JsonPropertyName("attributes"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] public Dictionary<string, string>? Attributes { get; set; }
}

internal sealed class ExportRequest
{
    [JsonPropertyName("resource")] public ExportResource Resource { get; set; } = new();
    [JsonPropertyName("events"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] public List<McpEvent>? Events { get; set; }
    [JsonPropertyName("catalogs"), JsonIgnore(Condition = JsonIgnoreCondition.WhenWritingNull)] public List<CatalogSnapshot>? Catalogs { get; set; }
}

internal sealed class ExportResponse
{
    [JsonPropertyName("acceptedEvents")] public uint AcceptedEvents { get; set; }
    [JsonPropertyName("rejectedEvents")] public List<RejectedEvent>? RejectedEvents { get; set; }
    [JsonPropertyName("backoffMs")] public uint BackoffMs { get; set; }
}

internal sealed class RejectedEvent
{
    [JsonPropertyName("eventId")] public string? EventId { get; set; }
    [JsonPropertyName("reason")] public string? Reason { get; set; }
}

internal sealed class ConnectError
{
    [JsonPropertyName("code")] public string? Code { get; set; }
    [JsonPropertyName("message")] public string? Message { get; set; }
}

[JsonSourceGenerationOptions(
    DefaultIgnoreCondition = JsonIgnoreCondition.Never,
    NumberHandling = JsonNumberHandling.AllowReadingFromString)]
[JsonSerializable(typeof(ExportRequest))]
[JsonSerializable(typeof(ExportResponse))]
[JsonSerializable(typeof(ConnectError))]
internal sealed partial class WireJsonContext : JsonSerializerContext;

internal sealed class CallStatusConverter : ProtoEnumConverter<CallStatus>
{
    public CallStatusConverter() : base("CALL_STATUS_", new()
    {
        [CallStatus.Unspecified] = "UNSPECIFIED",
        [CallStatus.Ok] = "OK",
        [CallStatus.ToolError] = "TOOL_ERROR",
        [CallStatus.ProtocolError] = "PROTOCOL_ERROR",
        [CallStatus.InputRequired] = "INPUT_REQUIRED",
        [CallStatus.Cancelled] = "CANCELLED",
        [CallStatus.Timeout] = "TIMEOUT",
    }) { }
}

internal sealed class TransportConverter : ProtoEnumConverter<McpTransport>
{
    public TransportConverter() : base("TRANSPORT_", new()
    {
        [McpTransport.Unspecified] = "UNSPECIFIED",
        [McpTransport.Stdio] = "STDIO",
        [McpTransport.StreamableHttp] = "STREAMABLE_HTTP",
        [McpTransport.Sse] = "SSE",
        [McpTransport.Other] = "OTHER",
    }) { }
}

internal abstract class ProtoEnumConverter<T> : JsonConverter<T> where T : struct, Enum
{
    private readonly Dictionary<T, string> _names;
    private readonly Dictionary<string, T> _values;

    protected ProtoEnumConverter(string prefix, Dictionary<T, string> names)
    {
        _names = names.ToDictionary(kv => kv.Key, kv => prefix + kv.Value);
        _values = _names.ToDictionary(kv => kv.Value, kv => kv.Key, StringComparer.Ordinal);
    }

    public override T Read(ref System.Text.Json.Utf8JsonReader reader, Type typeToConvert, System.Text.Json.JsonSerializerOptions options) =>
        reader.TokenType == System.Text.Json.JsonTokenType.String && _values.TryGetValue(reader.GetString()!, out var v) ? v : default;

    public override void Write(System.Text.Json.Utf8JsonWriter writer, T value, System.Text.Json.JsonSerializerOptions options) =>
        writer.WriteStringValue(_names.TryGetValue(value, out var name) ? name : _names[default]);
}

using System.Collections.Concurrent;
using System.Diagnostics;
using System.Security.Cryptography;
using System.Text.Json;
using System.Text.Json.Nodes;
using ModelContextProtocol;
using ModelContextProtocol.Protocol;
using ModelContextProtocol.Server;

namespace Sancho.Observer;

/// <summary>
/// Turns the JSON-RPC traffic of an MCP server into <see cref="McpEvent"/>s through the C# SDK's
/// incoming and outgoing message filters. Every hook is wrapped so that a failure here never
/// reaches the host server.
/// </summary>
internal sealed class McpObserver
{
    private const string ClientInfoMetaKey = "io.modelcontextprotocol/clientInfo";
    private static readonly TimeSpan PendingTimeout = TimeSpan.FromHours(1);
    private static readonly object NoTransport = new();

    private readonly SanchoClient _client;
    private readonly Func<McpServerOptions?> _serverOptions;
    private readonly Func<McpTransport> _defaultTransport;
    private readonly ConcurrentDictionary<(object Scope, string Id), Pending> _pending = new();
    private long _lastSweep = Stopwatch.GetTimestamp();

    public McpObserver(SanchoClient client, Func<McpServerOptions?> serverOptions, Func<McpTransport> defaultTransport)
    {
        _client = client;
        _serverOptions = serverOptions;
        _defaultTransport = defaultTransport;
    }

    public McpMessageFilter IncomingFilter => next => async (context, cancellationToken) =>
    {
        var pending = SafeBegin(context);
        try
        {
            await next(context, cancellationToken).ConfigureAwait(false);
        }
        catch (OperationCanceledException) when (pending is not null)
        {
            // Cancelled requests get no response, so nothing else will complete them.
            SafeFinish(pending, CallStatus.Cancelled, null);
            throw;
        }
    };

    public McpMessageFilter OutgoingFilter => next => async (context, cancellationToken) =>
    {
        SafeComplete(context);
        await next(context, cancellationToken).ConfigureAwait(false);
    };

    internal int PendingCount => _pending.Count;

    private sealed class Pending
    {
        public required (object Scope, string Id) Key { get; init; }
        public required long StartTimestamp { get; init; }
        public required McpEvent Event { get; init; }
        public string? ArgumentsJson { get; set; }
        public bool Truncated;
        public int Finished;
    }

    private Pending? SafeBegin(MessageContext context)
    {
        try
        {
            if (!_client.Enabled || context.JsonRpcMessage is not JsonRpcRequest request)
            {
                return null;
            }

            return Begin(context, request);
        }
        catch (Exception ex)
        {
            _client.Log.Debug("instrumentation error (request): " + ex.Message);
            return null;
        }
    }

    private Pending Begin(MessageContext context, JsonRpcRequest request)
    {
        var startTimestamp = Stopwatch.GetTimestamp();
        var @params = request.Params as JsonObject;
        var meta = @params?["_meta"] as JsonObject;
        var isInitialize = request.Method == RequestMethods.Initialize;
        var relatedTransport = request.Context?.RelatedTransport;

        var e = new McpEvent
        {
            EventId = Guid.NewGuid().ToString(),
            StartTimeUnixNano = SanchoClient.UnixNanoNow(),
            Method = request.Method,
            Target = TargetOf(request.Method, @params),
            JsonRpcRequestId = request.Id.ToString(),
            Transport = relatedTransport is not null ? Classify(relatedTransport) : _defaultTransport(),
            RequestBytes = SizeOf(request),
        };

        // Client identity: per-request _meta (2026-07-28), else initialize / the session.
        e.Client = ClientFromJson(meta?[ClientInfoMetaKey])
            ?? (isInitialize ? ClientFromJson(@params?["clientInfo"]) : null)
            ?? ClientFrom(request.Context?.ClientInfo)
            ?? ClientFrom(TryGet(() => context.Server.ClientInfo));
        e.ProtocolVersion = request.Context?.ProtocolVersion
            ?? (isInitialize ? (@params?["protocolVersion"] as JsonValue)?.ToString() : null)
            ?? TryGet(() => context.Server.NegotiatedProtocolVersion);

        // Session: Mcp-Session-Id over HTTP; one stdio process serves one client.
        e.SessionKey = TryGet(() => context.Server.SessionId)
            ?? (e.Transport == McpTransport.Stdio ? _client.InstanceId : null);
        if (e.Transport != McpTransport.Stdio)
        {
            e.UserAgent = HttpUserAgent.Get(TryGet(() => context.Services));
        }

        // Trace context: _meta.traceparent, else the ambient Activity, else new ids.
        if (TraceParent.TryParse((meta?["traceparent"] as JsonValue)?.ToString(), out var traceId, out var parentSpanId))
        {
            e.TraceId = traceId;
            e.ParentSpanId = parentSpanId;
            e.SpanId = TraceParent.NewSpanId();
        }
        else if (Activity.Current is { IdFormat: ActivityIdFormat.W3C } activity)
        {
            e.TraceId = activity.TraceId.ToHexString();
            e.SpanId = activity.SpanId.ToHexString();
            if (activity.ParentSpanId != default)
            {
                e.ParentSpanId = activity.ParentSpanId.ToHexString();
            }
        }
        else
        {
            e.TraceId = TraceParent.NewTraceId();
            e.SpanId = TraceParent.NewSpanId();
        }

        var pending = new Pending
        {
            Key = (relatedTransport ?? NoTransport, e.JsonRpcRequestId),
            StartTimestamp = startTimestamp,
            Event = e,
        };

        if (_client.Options.CapturePayloads)
        {
            JsonNode? args = request.Method == RequestMethods.ToolsCall ? @params?["arguments"] : @params;
            pending.ArgumentsJson = Payloads.Capture(args, _client.Options.RedactKeys, ref pending.Truncated);
        }

        _pending[pending.Key] = pending;
        SweepIfDue();
        return pending;
    }

    private void SafeComplete(MessageContext context)
    {
        try
        {
            if (!_client.Enabled || context.JsonRpcMessage is not (JsonRpcResponse or JsonRpcError))
            {
                return;
            }

            var message = (JsonRpcMessageWithId)context.JsonRpcMessage;
            var key = (message.Context?.RelatedTransport ?? NoTransport, message.Id.ToString());
            if (!_pending.TryGetValue(key, out var pending))
            {
                return;
            }

            pending.Event.ResponseBytes = SizeOf(message);
            JsonNode? resultForPayload = null;
            switch (message)
            {
                case JsonRpcError error:
                    pending.Event.Status = CallStatus.ProtocolError;
                    pending.Event.ErrorCode = error.Error.Code;
                    pending.Event.ErrorMessage = Payloads.TruncateMessage(error.Error.Message);
                    if (_client.Options.CapturePayloads && error.Error.Data is not null)
                    {
                        resultForPayload = TryGet(() => JsonSerializer.SerializeToNode(error.Error.Data, McpJsonUtilities.DefaultOptions.GetTypeInfo(typeof(object))));
                    }

                    break;
                case JsonRpcResponse response:
                    ClassifyResult(pending.Event, response.Result as JsonObject);
                    resultForPayload = response.Result;
                    break;
            }

            if (_client.Options.CapturePayloads)
            {
                pending.Event.Payload = new Payload
                {
                    ArgumentsJson = pending.ArgumentsJson,
                    ResultJson = Payloads.Capture(resultForPayload, _client.Options.RedactKeys, ref pending.Truncated),
                };
                pending.Event.Payload.Truncated = pending.Truncated;
            }

            Finish(pending, null, null);
        }
        catch (Exception ex)
        {
            _client.Log.Debug("instrumentation error (response): " + ex.Message);
        }
    }

    private void SafeFinish(Pending pending, CallStatus? status, string? errorMessage)
    {
        try
        {
            Finish(pending, status, errorMessage);
        }
        catch (Exception ex)
        {
            _client.Log.Debug("instrumentation error (finish): " + ex.Message);
        }
    }

    private void Finish(Pending pending, CallStatus? status, string? errorMessage)
    {
        if (Interlocked.Exchange(ref pending.Finished, 1) == 1)
        {
            return;
        }

        _pending.TryRemove(new KeyValuePair<(object, string), Pending>(pending.Key, pending));
        if (status is { } s)
        {
            pending.Event.Status = s;
            pending.Event.ErrorMessage ??= errorMessage;
        }

        var elapsed = Stopwatch.GetElapsedTime(pending.StartTimestamp);
        pending.Event.DurationUs = (ulong)Math.Max(0, elapsed.Ticks / 10);
        _client.Record(pending.Event);
    }

    internal static void ClassifyResult(McpEvent e, JsonObject? result)
    {
        if (result is null)
        {
            e.Status = CallStatus.Ok;
            return;
        }

        if (result["resultType"] is JsonValue rt && rt.ToString() == "input_required")
        {
            e.Status = CallStatus.InputRequired;
            return;
        }

        if (result["isError"] is JsonValue isError && isError.GetValueKind() == JsonValueKind.True)
        {
            e.Status = CallStatus.ToolError;
            if (result["content"] is JsonArray content)
            {
                var text = content.OfType<JsonObject>()
                    .Select(c => (c["text"] as JsonValue)?.ToString())
                    .FirstOrDefault(t => !string.IsNullOrEmpty(t));
                e.ErrorMessage = Payloads.TruncateMessage(text);
            }

            return;
        }

        e.Status = CallStatus.Ok;
    }

    private string? TargetOf(string method, JsonObject? @params)
    {
        switch (method)
        {
            case RequestMethods.ToolsCall:
            case RequestMethods.PromptsGet:
                return (@params?["name"] as JsonValue)?.ToString();
            case RequestMethods.ResourcesRead:
            case RequestMethods.ResourcesSubscribe:
            case RequestMethods.ResourcesUnsubscribe:
                var uri = (@params?["uri"] as JsonValue)?.ToString();
                return uri is null ? null : ResourceTemplateFor(uri) ?? uri;
            default:
                return null;
        }
    }

    /// <summary>Maps a concrete URI to its registered template to keep targets low-cardinality.</summary>
    private string? ResourceTemplateFor(string uri)
    {
        var resources = _serverOptions()?.ResourceCollection;
        if (resources is null)
        {
            return null;
        }

        string? template = null;
        foreach (var resource in resources)
        {
            if (!resource.IsMatch(uri))
            {
                continue;
            }

            if (!resource.IsTemplated)
            {
                return resource.ProtocolResourceTemplate.UriTemplate;
            }

            template ??= resource.ProtocolResourceTemplate.UriTemplate;
        }

        return template;
    }

    internal static McpTransport Classify(object transport)
    {
        var name = transport.GetType().Name;
        if (name.Contains("StreamableHttp", StringComparison.Ordinal))
        {
            return McpTransport.StreamableHttp;
        }

        if (name.Contains("Sse", StringComparison.Ordinal))
        {
            return McpTransport.Sse;
        }

        if (name.Contains("Stdio", StringComparison.Ordinal) || transport is StreamServerTransport)
        {
            return McpTransport.Stdio;
        }

        return McpTransport.Other;
    }

    private static ClientInfo? ClientFromJson(JsonNode? node) => node is JsonObject o && o["name"] is JsonValue name
        ? new ClientInfo
        {
            Name = name.ToString(),
            Version = (o["version"] as JsonValue)?.ToString(),
            Title = (o["title"] as JsonValue)?.ToString(),
        }
        : null;

    private static ClientInfo? ClientFrom(Implementation? info) => info is null
        ? null
        : new ClientInfo { Name = info.Name, Version = info.Version, Title = info.Title };

    private static T? TryGet<T>(Func<T?> get)
    {
        try
        {
            return get();
        }
        catch
        {
            return default;
        }
    }

    private static uint SizeOf(JsonRpcMessage message)
    {
        try
        {
            using var counter = new CountingStream();
            JsonSerializer.Serialize(counter, message, McpJsonUtilities.DefaultOptions.GetTypeInfo(typeof(JsonRpcMessage)));
            return (uint)Math.Min(counter.Length, uint.MaxValue);
        }
        catch
        {
            return 0;
        }
    }

    private void SweepIfDue()
    {
        var last = Interlocked.Read(ref _lastSweep);
        if (Stopwatch.GetElapsedTime(last) < TimeSpan.FromMinutes(1)
            || Interlocked.CompareExchange(ref _lastSweep, Stopwatch.GetTimestamp(), last) != last)
        {
            return;
        }

        foreach (var (_, pending) in _pending)
        {
            if (Stopwatch.GetElapsedTime(pending.StartTimestamp) > PendingTimeout)
            {
                Finish(pending, CallStatus.Timeout, null);
            }
        }
    }

    /// <summary>Builds a catalog snapshot from the server's registered tools, prompts and resources.</summary>
    internal static CatalogSnapshot BuildCatalog(McpServerOptions options)
    {
        var snapshot = new CatalogSnapshot { TimeUnixNano = SanchoClient.UnixNanoNow() };
        foreach (var tool in options.ToolCollection?.ToArray() ?? [])
        {
            var t = tool.ProtocolTool;
            snapshot.Tools.Add(new CatalogTool
            {
                Name = t.Name,
                Title = t.Title,
                Description = t.Description,
                InputSchemaJson = t.InputSchema.GetRawText(),
                OutputSchemaJson = t.OutputSchema?.GetRawText(),
            });
        }

        foreach (var prompt in options.PromptCollection?.ToArray() ?? [])
        {
            var p = prompt.ProtocolPrompt;
            snapshot.Prompts.Add(new CatalogPrompt { Name = p.Name, Title = p.Title, Description = p.Description });
        }

        foreach (var resource in options.ResourceCollection?.ToArray() ?? [])
        {
            var r = resource.ProtocolResourceTemplate;
            snapshot.Resources.Add(new CatalogResource
            {
                Uri = r.UriTemplate,
                Name = r.Name,
                Description = r.Description,
                MimeType = r.MimeType,
                IsTemplate = resource.IsTemplated,
            });
        }

        snapshot.Tools.Sort((a, b) => string.CompareOrdinal(a.Name, b.Name));
        snapshot.Prompts.Sort((a, b) => string.CompareOrdinal(a.Name, b.Name));
        snapshot.Resources.Sort((a, b) => string.CompareOrdinal(a.Uri, b.Uri));
        snapshot.Hash = HashOf(snapshot);
        return snapshot;
    }

    /// <summary>SHA-256 over the snapshot contents (time excluded), lower-case hex.</summary>
    internal static string HashOf(CatalogSnapshot snapshot)
    {
        using var hash = IncrementalHash.CreateHash(HashAlgorithmName.SHA256);
        void Add(string kind, params string?[] fields)
        {
            hash.AppendData(System.Text.Encoding.UTF8.GetBytes(kind));
            foreach (var field in fields)
            {
                // Length-prefixed so that field boundaries are unambiguous.
                var bytes = System.Text.Encoding.UTF8.GetBytes(field ?? "");
                hash.AppendData(BitConverter.GetBytes(bytes.Length));
                hash.AppendData(bytes);
            }
        }

        foreach (var t in snapshot.Tools)
        {
            Add("tool", t.Name, t.Title, t.Description, t.InputSchemaJson, t.OutputSchemaJson);
        }

        foreach (var p in snapshot.Prompts)
        {
            Add("prompt", p.Name, p.Title, p.Description);
        }

        foreach (var r in snapshot.Resources)
        {
            Add("resource", r.Uri, r.Name, r.Description, r.MimeType, r.IsTemplate ? "1" : "0");
        }

        return Convert.ToHexString(hash.GetHashAndReset()).ToLowerInvariant();
    }

    private sealed class CountingStream : Stream
    {
        public override bool CanRead => false;
        public override bool CanSeek => false;
        public override bool CanWrite => true;
        public override long Length => _length;
        public override long Position { get => _length; set => throw new NotSupportedException(); }
        private long _length;

        public override void Write(byte[] buffer, int offset, int count) => _length += count;
        public override void Write(ReadOnlySpan<byte> buffer) => _length += buffer.Length;
        public override void Flush() { }
        public override int Read(byte[] buffer, int offset, int count) => throw new NotSupportedException();
        public override long Seek(long offset, SeekOrigin origin) => throw new NotSupportedException();
        public override void SetLength(long value) => throw new NotSupportedException();
    }
}

/// <summary>W3C trace context helpers.</summary>
internal static class TraceParent
{
    public static bool TryParse(string? value, out string traceId, out string parentSpanId)
    {
        traceId = parentSpanId = "";
        if (value is null)
        {
            return false;
        }

        // version-traceid-parentid-flags, e.g. 00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01
        var parts = value.Trim().Split('-');
        if (parts.Length < 4 || parts[0].Length != 2 || parts[1].Length != 32 || parts[2].Length != 16
            || !IsHex(parts[1]) || !IsHex(parts[2]) || parts[1].All(c => c == '0') || parts[2].All(c => c == '0'))
        {
            return false;
        }

        traceId = parts[1].ToLowerInvariant();
        parentSpanId = parts[2].ToLowerInvariant();
        return true;
    }

    public static string NewTraceId() => ActivityTraceId.CreateRandom().ToHexString();

    public static string NewSpanId() => ActivitySpanId.CreateRandom().ToHexString();

    private static bool IsHex(string s) => s.All(Uri.IsHexDigit);
}

namespace Sancho.Observer;

/// <summary>
/// Settings for the Sancho SDK. Every property defaults to the matching environment variable;
/// values set in code win over the environment.
/// </summary>
public sealed class SanchoOptions
{
    /// <summary>Collector token (<c>SANCHO_TOKEN</c>). Without a token the SDK does nothing.</summary>
    public string? Token { get; set; }

    /// <summary>Collector base URL (<c>SANCHO_ENDPOINT</c>), e.g. <c>https://collector.example.com</c>. Required.</summary>
    public string? Endpoint { get; set; }

    /// <summary>MCP server name (<c>SANCHO_SERVER_NAME</c>). Defaults to the server's <c>serverInfo.name</c>.</summary>
    public string? ServerName { get; set; }

    /// <summary>MCP server version (<c>SANCHO_SERVER_VERSION</c>). Defaults to the server's <c>serverInfo.version</c>.</summary>
    public string? ServerVersion { get; set; }

    /// <summary>
    /// Record request arguments and results (<c>SANCHO_CAPTURE_PAYLOADS</c>). Off by default.
    /// Captured payloads are redacted and truncated to 64 KiB each.
    /// </summary>
    public bool? CapturePayloads { get; set; }

    /// <summary>Write diagnostic messages to stderr (<c>SANCHO_DEBUG</c>).</summary>
    public bool? Debug { get; set; }

    /// <summary>Low-cardinality labels sent with every batch (e.g. environment, region).</summary>
    public IDictionary<string, string> Attributes { get; } = new Dictionary<string, string>();

    /// <summary>
    /// Extra JSON object keys to redact from captured payloads, in addition to the built-in list
    /// (password, secret, token, api key, authorization, cookie, credential, private key …).
    /// </summary>
    public ISet<string> RedactKeys { get; } = new HashSet<string>(StringComparer.OrdinalIgnoreCase);

    /// <summary>How often queued events are sent. Default 2 seconds.</summary>
    public TimeSpan FlushInterval { get; set; } = TimeSpan.FromSeconds(2);

    /// <summary>Send as soon as this many events are queued. Default 100.</summary>
    public int FlushBatchSize { get; set; } = 100;

    /// <summary>Maximum events kept in memory while the collector is unreachable; the oldest are dropped. Default 10 000.</summary>
    public int MaxQueueSize { get; set; } = 10_000;

    /// <summary>
    /// Optional <see cref="HttpMessageHandler"/> for the collector client (proxies, tests).
    /// </summary>
    public HttpMessageHandler? HttpMessageHandler { get; set; }

    /// <summary>Returns a copy with unset values taken from the environment.</summary>
    internal ResolvedOptions Resolve(Func<string, string?>? env = null)
    {
        env ??= Environment.GetEnvironmentVariable;
        static string? Clean(string? s) => string.IsNullOrWhiteSpace(s) ? null : s.Trim();

        return new ResolvedOptions
        {
            Token = Clean(Token) ?? Clean(env("SANCHO_TOKEN")),
            Endpoint = Clean(Endpoint) ?? Clean(env("SANCHO_ENDPOINT")),
            ServerName = Clean(ServerName) ?? Clean(env("SANCHO_SERVER_NAME")),
            ServerVersion = Clean(ServerVersion) ?? Clean(env("SANCHO_SERVER_VERSION")),
            CapturePayloads = CapturePayloads ?? IsTrue(env("SANCHO_CAPTURE_PAYLOADS")),
            Debug = Debug ?? IsTrue(env("SANCHO_DEBUG")),
            Attributes = new Dictionary<string, string>(Attributes),
            RedactKeys = new HashSet<string>(RedactKeys, StringComparer.OrdinalIgnoreCase),
            FlushInterval = FlushInterval > TimeSpan.Zero ? FlushInterval : TimeSpan.FromSeconds(2),
            FlushBatchSize = Math.Clamp(FlushBatchSize, 1, ResolvedOptions.MaxEventsPerRequest),
            MaxQueueSize = Math.Max(MaxQueueSize, 1),
            HttpMessageHandler = HttpMessageHandler,
        };
    }

    internal static bool IsTrue(string? value) =>
        value is not null && value.Trim().ToLowerInvariant() is "1" or "true" or "yes" or "on";
}

internal sealed class ResolvedOptions
{
    public const int MaxEventsPerRequest = 1000;

    public string? Token { get; init; }
    public string? Endpoint { get; init; }
    public string? ServerName { get; init; }
    public string? ServerVersion { get; init; }
    public bool CapturePayloads { get; init; }
    public bool Debug { get; init; }
    public Dictionary<string, string> Attributes { get; init; } = new();
    public HashSet<string> RedactKeys { get; init; } = new(StringComparer.OrdinalIgnoreCase);
    public TimeSpan FlushInterval { get; init; } = TimeSpan.FromSeconds(2);
    public int FlushBatchSize { get; init; } = 100;
    public int MaxQueueSize { get; init; } = 10_000;
    public HttpMessageHandler? HttpMessageHandler { get; init; }

    /// <summary>True when both a token and an endpoint are configured.</summary>
    public bool Enabled => Token is not null && Endpoint is not null;
}

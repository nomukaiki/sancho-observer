using System.Net;
using System.Net.Http.Headers;
using System.Reflection;
using System.Text.Json;
using System.Threading.Channels;

namespace Sancho.Observer;

/// <summary>
/// Queues events and sends them to the Sancho collector in the background.
/// </summary>
/// <remarks>
/// <para>
/// <see cref="Record"/> never blocks and never throws: events go to a bounded in-memory queue
/// (oldest dropped when full) and a background task sends them every
/// <see cref="SanchoOptions.FlushInterval"/> or every <see cref="SanchoOptions.FlushBatchSize"/> events.
/// </para>
/// <para>
/// Without a token (<c>SANCHO_TOKEN</c>) or endpoint the client is disabled: no network, no
/// background task, every method returns immediately.
/// </para>
/// </remarks>
public sealed class SanchoClient : IAsyncDisposable
{
    /// <summary>SDK name reported in every batch.</summary>
    public const string SdkName = "sancho-dotnet";

    /// <summary>SDK language reported in every batch.</summary>
    public const string SdkLanguage = "dotnet";

    /// <summary>SDK version reported in every batch.</summary>
    public static string SdkVersion { get; } =
        typeof(SanchoClient).Assembly.GetCustomAttribute<AssemblyInformationalVersionAttribute>()?.InformationalVersion.Split('+')[0]
        ?? "0.0.0";

    private const string ExportPath = "/sancho.collector.v1.CollectorService/Export";
    private static readonly TimeSpan MaxBackoff = TimeSpan.FromSeconds(30);
    private const int MaxAttempts = 8;

    private readonly ResolvedOptions _options;
    private readonly Log _log;
    private readonly Channel<McpEvent>? _events;
    private readonly HttpClient? _http;
    private readonly Uri? _exportUri;
    private readonly CancellationTokenSource _stop = new();
    private readonly SemaphoreSlim _sendLock = new(1, 1);
    private readonly Task? _loop;
    private readonly object _catalogLock = new();
    private CatalogSnapshot? _pendingCatalog;
    private string? _lastCatalogHash;
    private volatile bool _unauthenticated;
    private TaskCompletionSource<bool>? _flushRequest;
    private List<McpEvent>? _carry;
    private long _dropped;
    private int _disposed;

    /// <summary>Creates a client from <paramref name="options"/> (unset values come from the environment).</summary>
    public SanchoClient(SanchoOptions? options = null)
        : this((options ?? new SanchoOptions()).Resolve())
    {
    }

    internal SanchoClient(ResolvedOptions options)
    {
        _options = options;
        _log = new Log(options.Debug);
        ServerName = options.ServerName;
        ServerVersion = options.ServerVersion;

        if (options.Token is null)
        {
            _log.Debug("SANCHO_TOKEN is not set; the SDK is disabled.");
            return;
        }

        if (options.Endpoint is null || !Uri.TryCreate(options.Endpoint.TrimEnd('/') + ExportPath, UriKind.Absolute, out var uri)
            || (uri.Scheme != Uri.UriSchemeHttp && uri.Scheme != Uri.UriSchemeHttps))
        {
            _log.WarnOnce("SANCHO_TOKEN is set but SANCHO_ENDPOINT is missing or not an http(s) URL; events will not be sent.");
            return;
        }

        _exportUri = uri;
        _http = options.HttpMessageHandler is { } handler
            ? new HttpClient(handler, disposeHandler: false)
            : new HttpClient();
        _http.Timeout = TimeSpan.FromSeconds(15);
        _events = Channel.CreateBounded<McpEvent>(new BoundedChannelOptions(options.MaxQueueSize)
        {
            FullMode = BoundedChannelFullMode.DropOldest,
            SingleReader = true,
            SingleWriter = false,
        }, _ => Interlocked.Increment(ref _dropped));
        Enabled = true;
        _loop = Task.Run(RunAsync);
        _log.Debug($"Sending to {uri} (instance {InstanceId}).");
    }

    /// <summary>True when a token and endpoint are configured and the collector has not rejected the token.</summary>
    public bool Enabled { get; private set; }

    /// <summary>Random id of this process, sent as <c>resource.instanceId</c>.</summary>
    public string InstanceId { get; } = Guid.NewGuid().ToString("N");

    /// <summary>Server name sent with every batch. Set from options, else from the MCP server's info.</summary>
    public string? ServerName { get; set; }

    /// <summary>Server version sent with every batch.</summary>
    public string? ServerVersion { get; set; }

    /// <summary>Number of events dropped because the queue was full.</summary>
    public long DroppedEvents => Interlocked.Read(ref _dropped);

    internal ResolvedOptions Options => _options;
    internal bool HasBackgroundTask => _loop is not null;
    internal Log Log => _log;

    /// <summary>Queues an event. Never blocks and never throws.</summary>
    public void Record(McpEvent mcpEvent)
    {
        if (_events is null || _unauthenticated || mcpEvent is null || Volatile.Read(ref _disposed) == 1)
        {
            return;
        }

        try
        {
            if (string.IsNullOrEmpty(mcpEvent.EventId))
            {
                mcpEvent.EventId = Guid.NewGuid().ToString();
            }

            if (mcpEvent.StartTimeUnixNano == 0)
            {
                mcpEvent.StartTimeUnixNano = UnixNanoNow();
            }

            _events.Writer.TryWrite(mcpEvent);
            if (_events.Reader.Count >= _options.FlushBatchSize)
            {
                Volatile.Read(ref _flushRequest)?.TrySetResult(true);
            }
        }
        catch (Exception ex)
        {
            _log.Debug("record failed: " + ex.Message);
        }
    }

    /// <summary>
    /// Queues a catalog snapshot. It is sent with the next batch unless an identical
    /// snapshot (same hash) was already sent.
    /// </summary>
    public void RecordCatalog(CatalogSnapshot snapshot)
    {
        if (_events is null || _unauthenticated || snapshot is null)
        {
            return;
        }

        lock (_catalogLock)
        {
            if (snapshot.Hash == _lastCatalogHash && _pendingCatalog is null)
            {
                return;
            }

            _pendingCatalog = snapshot;
        }

        Volatile.Read(ref _flushRequest)?.TrySetResult(true);
    }

    /// <summary>Sends everything queued so far. Never throws.</summary>
    public async Task FlushAsync(CancellationToken cancellationToken = default)
    {
        if (_events is null)
        {
            return;
        }

        try
        {
            await SendAllAsync(retry: true, cancellationToken).ConfigureAwait(false);
        }
        catch (Exception ex)
        {
            _log.Debug("flush failed: " + ex.Message);
        }
    }

    /// <summary>
    /// Stops the background sender and sends what is queued, best effort, within
    /// <paramref name="timeout"/> (default 5 seconds). Never throws.
    /// </summary>
    public async Task ShutdownAsync(TimeSpan? timeout = null)
    {
        if (Interlocked.Exchange(ref _disposed, 1) == 1 || _events is null)
        {
            return;
        }

        try
        {
            _stop.Cancel();
            if (_loop is not null)
            {
                await _loop.ConfigureAwait(false);
            }

            using var cts = new CancellationTokenSource(timeout ?? TimeSpan.FromSeconds(5));
            await SendAllAsync(retry: false, cts.Token).ConfigureAwait(false);
        }
        catch (Exception ex)
        {
            _log.Debug("shutdown flush failed: " + ex.Message);
        }
        finally
        {
            Enabled = false;
            _http?.Dispose();
        }
    }

    /// <inheritdoc />
    public ValueTask DisposeAsync() => new(ShutdownAsync());

    private async Task RunAsync()
    {
        var reader = _events!.Reader;
        var stop = _stop.Token;
        while (!stop.IsCancellationRequested)
        {
            try
            {
                var flush = new TaskCompletionSource<bool>(TaskCreationOptions.RunContinuationsAsynchronously);
                Volatile.Write(ref _flushRequest, flush);
                if (reader.Count < _options.FlushBatchSize)
                {
                    await Task.WhenAny(flush.Task, Task.Delay(_options.FlushInterval, stop)).ConfigureAwait(false);
                }

                if (stop.IsCancellationRequested)
                {
                    break;
                }

                await SendAllAsync(retry: true, stop).ConfigureAwait(false);
            }
            catch (OperationCanceledException) when (stop.IsCancellationRequested)
            {
                break;
            }
            catch (Exception ex)
            {
                _log.Debug("send loop error: " + ex.Message);
            }
        }
    }

    /// <summary>Drains the queue in batches of at most 1000 events.</summary>
    private async Task SendAllAsync(bool retry, CancellationToken cancellationToken)
    {
        await _sendLock.WaitAsync(cancellationToken).ConfigureAwait(false);
        try
        {
            while (!_unauthenticated)
            {
                // A batch interrupted by shutdown is sent first, with the same event ids.
                var batch = _carry ?? new List<McpEvent>();
                _carry = null;
                while (batch.Count < ResolvedOptions.MaxEventsPerRequest && _events!.Reader.TryRead(out var e))
                {
                    batch.Add(e);
                }

                CatalogSnapshot? catalog;
                lock (_catalogLock)
                {
                    catalog = _pendingCatalog;
                    _pendingCatalog = null;
                }

                if (batch.Count == 0 && catalog is null)
                {
                    return;
                }

                var request = new ExportRequest
                {
                    Resource = new ExportResource
                    {
                        SdkName = SdkName,
                        SdkVersion = SdkVersion,
                        SdkLanguage = SdkLanguage,
                        ServerName = ServerName,
                        ServerVersion = ServerVersion,
                        InstanceId = InstanceId,
                        Attributes = _options.Attributes.Count > 0 ? _options.Attributes : null,
                    },
                    Events = batch.Count > 0 ? batch : null,
                    Catalogs = catalog is not null ? [catalog] : null,
                };

                bool sent;
                try
                {
                    sent = await ExportWithRetryAsync(request, retry, cancellationToken).ConfigureAwait(false);
                }
                catch (OperationCanceledException)
                {
                    _carry = batch.Count > 0 ? batch : null;
                    if (catalog is not null)
                    {
                        lock (_catalogLock)
                        {
                            _pendingCatalog ??= catalog;
                        }
                    }

                    throw;
                }

                if (sent && catalog is not null)
                {
                    lock (_catalogLock)
                    {
                        _lastCatalogHash = catalog.Hash;
                    }
                }
                else if (!sent && catalog is not null && !_unauthenticated)
                {
                    // Keep the snapshot for the next attempt unless a newer one arrived.
                    lock (_catalogLock)
                    {
                        _pendingCatalog ??= catalog;
                    }
                }

                if (!sent || batch.Count < ResolvedOptions.MaxEventsPerRequest)
                {
                    return;
                }
            }
        }
        finally
        {
            _sendLock.Release();
        }
    }

    private enum Outcome { Sent, Retry, Drop, Stop }

    /// <summary>Sends one batch, retrying transient failures with the same event ids.</summary>
    /// <returns>True when the collector accepted the batch.</returns>
    private async Task<bool> ExportWithRetryAsync(ExportRequest request, bool retry, CancellationToken cancellationToken)
    {
        var body = JsonSerializer.SerializeToUtf8Bytes(request, WireJsonContext.Default.ExportRequest);
        var delay = TimeSpan.FromMilliseconds(500);
        for (var attempt = 1; ; attempt++)
        {
            var (outcome, hint) = await ExportOnceAsync(body, request.Events?.Count ?? 0, cancellationToken).ConfigureAwait(false);
            switch (outcome)
            {
                case Outcome.Sent:
                    if (hint > TimeSpan.Zero && retry)
                    {
                        await Task.Delay(Min(hint, MaxBackoff), cancellationToken).ConfigureAwait(false);
                    }

                    return true;
                case Outcome.Drop:
                    return false;
                case Outcome.Stop:
                    return false;
            }

            if (!retry || attempt >= MaxAttempts)
            {
                _log.Debug($"giving up on a batch of {request.Events?.Count ?? 0} events after {attempt} attempts");
                return false;
            }

            var wait = hint > delay ? hint : delay;
            wait = Min(wait, MaxBackoff);
            // Jitter: 80–100 % of the wait.
            wait = TimeSpan.FromMilliseconds(wait.TotalMilliseconds * (0.8 + Random.Shared.NextDouble() * 0.2));
            _log.Debug($"retrying in {wait.TotalMilliseconds:F0} ms (attempt {attempt})");
            await Task.Delay(wait, cancellationToken).ConfigureAwait(false);
            delay = Min(delay * 2, MaxBackoff);
        }
    }

    private async Task<(Outcome, TimeSpan)> ExportOnceAsync(byte[] body, int count, CancellationToken cancellationToken)
    {
        HttpResponseMessage response;
        try
        {
            using var message = new HttpRequestMessage(HttpMethod.Post, _exportUri);
            message.Headers.Authorization = new AuthenticationHeaderValue("Bearer", _options.Token);
            message.Headers.UserAgent.ParseAdd($"{SdkName}/{SdkVersion}");
            message.Content = new ByteArrayContent(body);
            message.Content.Headers.ContentType = new MediaTypeHeaderValue("application/json");
            response = await _http!.SendAsync(message, cancellationToken).ConfigureAwait(false);
        }
        catch (OperationCanceledException) when (cancellationToken.IsCancellationRequested)
        {
            throw;
        }
        catch (Exception ex)
        {
            // Network error or HttpClient timeout: transient.
            _log.Debug("export failed: " + ex.Message);
            return (Outcome.Retry, TimeSpan.Zero);
        }

        using (response)
        {
            string text;
            try
            {
                text = await response.Content.ReadAsStringAsync(cancellationToken).ConfigureAwait(false);
            }
            catch (Exception ex) when (ex is not OperationCanceledException || !cancellationToken.IsCancellationRequested)
            {
                text = "";
            }

            if (response.IsSuccessStatusCode)
            {
                var result = TryParse(text, WireJsonContext.Default.ExportResponse);
                if (result?.RejectedEvents is { Count: > 0 } rejected)
                {
                    _log.Debug($"collector rejected {rejected.Count} events, e.g. {rejected[0].EventId}: {rejected[0].Reason}");
                }

                _log.Debug($"exported {count} events");
                return (Outcome.Sent, TimeSpan.FromMilliseconds(result?.BackoffMs ?? 0));
            }

            var error = TryParse(text, WireJsonContext.Default.ConnectError);
            var code = error?.Code ?? CodeFromStatus(response.StatusCode);
            var retryAfter = response.Headers.RetryAfter?.Delta ?? TimeSpan.Zero;
            switch (code)
            {
                case "unauthenticated":
                    _unauthenticated = true;
                    Enabled = false;
                    while (_events!.Reader.TryRead(out _))
                    {
                    }

                    _log.WarnOnce("the collector rejected SANCHO_TOKEN (unauthenticated); no more events will be sent by this process.");
                    return (Outcome.Stop, TimeSpan.Zero);
                case "unavailable" or "resource_exhausted" or "deadline_exceeded":
                    _log.Debug($"collector returned {code}: {error?.Message}");
                    return (Outcome.Retry, retryAfter);
                default:
                    // invalid_argument and anything else: retrying the same batch will not help.
                    _log.Debug($"collector returned {code}: {error?.Message}; dropping {count} events");
                    return (Outcome.Drop, TimeSpan.Zero);
            }
        }
    }

    private static string CodeFromStatus(HttpStatusCode status) => (int)status switch
    {
        400 => "invalid_argument",
        401 => "unauthenticated",
        403 => "permission_denied",
        404 => "unimplemented",
        408 => "deadline_exceeded",
        429 => "resource_exhausted",
        502 or 503 or 504 => "unavailable",
        >= 500 => "internal",
        _ => "unknown",
    };

    private static T? TryParse<T>(string text, System.Text.Json.Serialization.Metadata.JsonTypeInfo<T> info) where T : class
    {
        if (string.IsNullOrWhiteSpace(text))
        {
            return null;
        }

        try
        {
            return JsonSerializer.Deserialize(text, info);
        }
        catch
        {
            return null;
        }
    }

    private static TimeSpan Min(TimeSpan a, TimeSpan b) => a < b ? a : b;

    internal static ulong UnixNanoNow() =>
        (ulong)(DateTime.UtcNow - DateTime.UnixEpoch).Ticks * 100UL;
}

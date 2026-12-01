using System.Collections.Concurrent;
using System.Net;
using System.Text;
using System.Text.Json;

namespace Sancho.Observer.Tests;

/// <summary>An in-process collector: records every export and replies with scripted responses.</summary>
internal sealed class FakeCollector : HttpMessageHandler
{
    private readonly ConcurrentQueue<Func<HttpResponseMessage>> _script = new();
    private readonly SemaphoreSlim _received = new(0);

    public ConcurrentQueue<Captured> Requests { get; } = new();

    public sealed record Captured(Uri Uri, string? Authorization, string? ContentType, string Body)
    {
        public JsonElement Json => JsonDocument.Parse(Body).RootElement;

        public IReadOnlyList<JsonElement> Events =>
            Json.TryGetProperty("events", out var e) ? e.EnumerateArray().ToList() : [];

        public IReadOnlyList<string> EventIds => Events.Select(e => e.GetProperty("eventId").GetString()!).ToList();
    }

    /// <summary>Queues a reply; when the script is empty every request gets 200 OK.</summary>
    public FakeCollector Reply(HttpStatusCode status, string? body = null)
    {
        _script.Enqueue(() => new HttpResponseMessage(status)
        {
            Content = new StringContent(body ?? "{}", Encoding.UTF8, "application/json"),
        });
        return this;
    }

    public SanchoOptions Options(Action<SanchoOptions>? configure = null)
    {
        var options = new SanchoOptions
        {
            Token = "test-token",
            Endpoint = "http://collector.test/",
            HttpMessageHandler = this,
            FlushInterval = TimeSpan.FromHours(1),
        };
        configure?.Invoke(options);
        return options;
    }

    public IReadOnlyList<JsonElement> AllEvents => Requests.SelectMany(r => r.Events).ToList();

    public async Task WaitForRequestsAsync(int count, TimeSpan? timeout = null)
    {
        using var cts = new CancellationTokenSource(timeout ?? TimeSpan.FromSeconds(20));
        while (Requests.Count < count)
        {
            await _received.WaitAsync(cts.Token);
        }
    }

    protected override async Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
    {
        var body = request.Content is null ? "" : await request.Content.ReadAsStringAsync(cancellationToken);
        Requests.Enqueue(new Captured(
            request.RequestUri!,
            request.Headers.Authorization?.ToString(),
            request.Content?.Headers.ContentType?.MediaType,
            body));
        _received.Release();
        return _script.TryDequeue(out var reply)
            ? reply()
            : new HttpResponseMessage(HttpStatusCode.OK)
            {
                Content = new StringContent("""{"acceptedEvents":1}""", Encoding.UTF8, "application/json"),
            };
    }
}

/// <summary>Captures Console.Out / Console.Error for the duration of a test.</summary>
internal sealed class ConsoleCapture : IDisposable
{
    private readonly TextWriter _out = Console.Out;
    private readonly TextWriter _err = Console.Error;

    public StringWriter Out { get; } = new();
    public StringWriter Error { get; } = new();

    public ConsoleCapture()
    {
        Console.SetOut(TextWriter.Synchronized(Out));
        Console.SetError(TextWriter.Synchronized(Error));
    }

    public void Dispose()
    {
        Console.SetOut(_out);
        Console.SetError(_err);
    }
}

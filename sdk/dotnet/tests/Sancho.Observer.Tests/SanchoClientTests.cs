using System.Net;
using System.Text.Json;
using Xunit;

namespace Sancho.Observer.Tests;

public sealed class SanchoClientTests
{
    private static McpEvent NewEvent(string target = "search") => new()
    {
        Method = "tools/call",
        Target = target,
        DurationUs = 1530,
        Status = CallStatus.Ok,
        Transport = McpTransport.Stdio,
        Client = new ClientInfo { Name = "claude-code", Version = "2.3.1" },
        ProtocolVersion = "2026-07-28",
        RequestBytes = 412,
        ResponseBytes = 9811,
    };

    [Fact]
    public async Task SendsConnectJson()
    {
        var collector = new FakeCollector();
        await using var client = new SanchoClient(collector.Options(o =>
        {
            o.ServerName = "issue-tracker";
            o.ServerVersion = "1.4.0";
            o.Attributes["region"] = "eu";
        }));

        client.Record(NewEvent());
        await client.FlushAsync(TestContext.Current.CancellationToken);

        var request = Assert.Single(collector.Requests);
        Assert.Equal("http://collector.test/sancho.collector.v1.CollectorService/Export", request.Uri.ToString());
        Assert.Equal("Bearer test-token", request.Authorization);
        Assert.Equal("application/json", request.ContentType);

        var resource = request.Json.GetProperty("resource");
        Assert.Equal("sancho-dotnet", resource.GetProperty("sdkName").GetString());
        Assert.Equal("dotnet", resource.GetProperty("sdkLanguage").GetString());
        Assert.Equal(SanchoClient.SdkVersion, resource.GetProperty("sdkVersion").GetString());
        Assert.Equal("issue-tracker", resource.GetProperty("serverName").GetString());
        Assert.Equal("1.4.0", resource.GetProperty("serverVersion").GetString());
        Assert.Equal(client.InstanceId, resource.GetProperty("instanceId").GetString());
        Assert.Equal("eu", resource.GetProperty("attributes").GetProperty("region").GetString());

        var e = Assert.Single(request.Events);
        Assert.True(Guid.TryParse(e.GetProperty("eventId").GetString(), out _));
        // 64-bit integers are strings, 32-bit integers numbers, enums their proto names.
        Assert.Equal(JsonValueKind.String, e.GetProperty("startTimeUnixNano").ValueKind);
        Assert.Equal("1530", e.GetProperty("durationUs").GetString());
        Assert.Equal(412, e.GetProperty("requestBytes").GetInt32());
        Assert.Equal("CALL_STATUS_OK", e.GetProperty("status").GetString());
        Assert.Equal("TRANSPORT_STDIO", e.GetProperty("transport").GetString());
        Assert.Equal("tools/call", e.GetProperty("method").GetString());
        Assert.Equal("search", e.GetProperty("target").GetString());
        Assert.Equal("claude-code", e.GetProperty("client").GetProperty("name").GetString());
        Assert.False(e.TryGetProperty("payload", out _));
        Assert.False(e.TryGetProperty("errorCode", out _));
    }

    [Fact]
    public async Task FlushesWhenBatchSizeIsReached()
    {
        var collector = new FakeCollector();
        await using var client = new SanchoClient(collector.Options(o => o.FlushBatchSize = 10));

        for (var i = 0; i < 10; i++)
        {
            client.Record(NewEvent());
        }

        // No explicit flush: the background task sends on reaching the batch size.
        await collector.WaitForRequestsAsync(1);
        Assert.Equal(10, collector.AllEvents.Count);
    }

    [Fact]
    public async Task FlushesOnTheInterval()
    {
        var collector = new FakeCollector();
        await using var client = new SanchoClient(collector.Options(o => o.FlushInterval = TimeSpan.FromMilliseconds(100)));

        client.Record(NewEvent());
        await collector.WaitForRequestsAsync(1);
        Assert.Single(collector.AllEvents);
    }

    [Fact]
    public async Task SplitsIntoRequestsOfAtMost1000Events()
    {
        var collector = new FakeCollector();
        await using var client = new SanchoClient(collector.Options(o => o.FlushBatchSize = 1000));

        // Stop the background loop from racing the explicit flush by recording below the threshold first.
        for (var i = 0; i < 2500; i++)
        {
            client.Record(NewEvent());
        }

        await client.FlushAsync(TestContext.Current.CancellationToken);
        await client.FlushAsync(TestContext.Current.CancellationToken);

        Assert.Equal(2500, collector.AllEvents.Count);
        Assert.All(collector.Requests, r => Assert.InRange(r.Events.Count, 1, 1000));
        Assert.Equal(2500, collector.AllEvents.Select(e => e.GetProperty("eventId").GetString()).Distinct().Count());
    }

    [Fact]
    public async Task RetriesWithTheSameEventIds()
    {
        var collector = new FakeCollector()
            .Reply(HttpStatusCode.ServiceUnavailable, """{"code":"unavailable","message":"try later"}""")
            .Reply(HttpStatusCode.TooManyRequests, """{"code":"resource_exhausted","message":"slow down"}""");
        await using var client = new SanchoClient(collector.Options());

        client.Record(NewEvent("a"));
        client.Record(NewEvent("b"));
        await client.FlushAsync(TestContext.Current.CancellationToken);

        var requests = collector.Requests.ToList();
        Assert.Equal(3, requests.Count);
        Assert.Equal(2, requests[0].EventIds.Count);
        Assert.Equal(requests[0].EventIds, requests[1].EventIds);
        Assert.Equal(requests[0].EventIds, requests[2].EventIds);
    }

    [Fact]
    public async Task RetriesNetworkErrors()
    {
        var collector = new FailingOnceHandler();
        await using var client = new SanchoClient(new SanchoOptions
        {
            Token = "t",
            Endpoint = "http://collector.test",
            HttpMessageHandler = collector,
            FlushInterval = TimeSpan.FromHours(1),
        });

        client.Record(NewEvent());
        await client.FlushAsync(TestContext.Current.CancellationToken);

        Assert.Equal(2, collector.Calls);
    }

    [Fact]
    public async Task HonoursBackoffMs()
    {
        var collector = new FakeCollector()
            .Reply(HttpStatusCode.OK, """{"acceptedEvents":1,"backoffMs":300}""");
        await using var client = new SanchoClient(collector.Options(o => o.FlushBatchSize = 1));

        client.Record(NewEvent());
        await collector.WaitForRequestsAsync(1);
        var first = DateTime.UtcNow;
        client.Record(NewEvent());
        await collector.WaitForRequestsAsync(2);
        Assert.True(DateTime.UtcNow - first >= TimeSpan.FromMilliseconds(200));
    }

    [Fact]
    public async Task DropsInvalidBatches()
    {
        var collector = new FakeCollector()
            .Reply(HttpStatusCode.BadRequest, """{"code":"invalid_argument","message":"bad"}""");
        await using var client = new SanchoClient(collector.Options());

        client.Record(NewEvent());
        await client.FlushAsync(TestContext.Current.CancellationToken);
        await client.FlushAsync(TestContext.Current.CancellationToken);

        Assert.Single(collector.Requests);
        Assert.True(client.Enabled);
    }

    [Fact]
    public async Task StopsAfterUnauthenticatedAndLogsOnce()
    {
        using var console = new ConsoleCapture();
        var collector = new FakeCollector()
            .Reply(HttpStatusCode.Unauthorized, """{"code":"unauthenticated","message":"unknown token"}""");
        await using var client = new SanchoClient(collector.Options());

        client.Record(NewEvent());
        await client.FlushAsync(TestContext.Current.CancellationToken);
        client.Record(NewEvent());
        await client.FlushAsync(TestContext.Current.CancellationToken);
        client.RecordCatalog(new CatalogSnapshot { Hash = "x" });
        await client.FlushAsync(TestContext.Current.CancellationToken);

        Assert.Single(collector.Requests);
        Assert.False(client.Enabled);
        var stderr = console.Error.ToString();
        Assert.Contains("unauthenticated", stderr);
        Assert.Single(stderr.Split('\n', StringSplitOptions.RemoveEmptyEntries));
        Assert.Equal("", console.Out.ToString());
    }

    [Fact]
    public async Task WithoutTokenDoesNothing()
    {
        using var console = new ConsoleCapture();
        var collector = new FakeCollector();
        var client = new SanchoClient(new SanchoOptions
        {
            Endpoint = "http://collector.test",
            HttpMessageHandler = collector,
        }.ResolveForTest(env: _ => null));

        Assert.False(client.Enabled);
        Assert.False(client.HasBackgroundTask);
        client.Record(NewEvent());
        client.RecordCatalog(new CatalogSnapshot());
        await client.FlushAsync(TestContext.Current.CancellationToken);
        await client.ShutdownAsync();

        Assert.Empty(collector.Requests);
        Assert.Equal("", console.Out.ToString());
        Assert.Equal("", console.Error.ToString());
    }

    [Fact]
    public void TokenWithoutEndpointWarnsOnStderr()
    {
        using var console = new ConsoleCapture();
        var client = new SanchoClient(new SanchoOptions { Token = "t" }.ResolveForTest(env: _ => null));

        Assert.False(client.Enabled);
        Assert.False(client.HasBackgroundTask);
        Assert.Contains("SANCHO_ENDPOINT", console.Error.ToString());
        Assert.Equal("", console.Out.ToString());
    }

    [Fact]
    public void ReadsEnvironmentAndCodeWins()
    {
        var env = new Dictionary<string, string>
        {
            ["SANCHO_TOKEN"] = "env-token",
            ["SANCHO_ENDPOINT"] = "https://env.example",
            ["SANCHO_SERVER_NAME"] = "env-name",
            ["SANCHO_CAPTURE_PAYLOADS"] = "true",
            ["SANCHO_DEBUG"] = "1",
        };
        var resolved = new SanchoOptions { ServerName = "code-name" }.Resolve(k => env.GetValueOrDefault(k));

        Assert.Equal("env-token", resolved.Token);
        Assert.Equal("https://env.example", resolved.Endpoint);
        Assert.Equal("code-name", resolved.ServerName);
        Assert.True(resolved.CapturePayloads);
        Assert.True(resolved.Debug);
        Assert.False(new SanchoOptions { CapturePayloads = false }.Resolve(k => env.GetValueOrDefault(k)).CapturePayloads);
    }

    [Fact]
    public async Task BoundedQueueDropsOldest()
    {
        var collector = new FakeCollector();
        await using var client = new SanchoClient(collector.Options(o =>
        {
            o.MaxQueueSize = 5;
            o.FlushBatchSize = 1000;
        }));

        for (var i = 0; i < 10; i++)
        {
            client.Record(NewEvent("t" + i));
        }

        await client.FlushAsync(TestContext.Current.CancellationToken);

        Assert.Equal(5, client.DroppedEvents);
        Assert.Equal(new[] { "t5", "t6", "t7", "t8", "t9" }, collector.AllEvents.Select(e => e.GetProperty("target").GetString()));
    }

    [Fact]
    public async Task SendsCatalogOnlyWhenItChanges()
    {
        var collector = new FakeCollector();
        await using var client = new SanchoClient(collector.Options());

        var catalog = new CatalogSnapshot { Hash = "h1", Tools = [new CatalogTool { Name = "search" }] };
        client.RecordCatalog(catalog);
        await client.FlushAsync(TestContext.Current.CancellationToken);
        client.RecordCatalog(catalog);
        await client.FlushAsync(TestContext.Current.CancellationToken);
        client.RecordCatalog(new CatalogSnapshot { Hash = "h2" });
        await client.FlushAsync(TestContext.Current.CancellationToken);

        Assert.Equal(2, collector.Requests.Count);
        var first = collector.Requests.First().Json.GetProperty("catalogs")[0];
        Assert.Equal("h1", first.GetProperty("hash").GetString());
        Assert.Equal("search", first.GetProperty("tools")[0].GetProperty("name").GetString());
        Assert.Equal(JsonValueKind.String, first.GetProperty("timeUnixNano").ValueKind);
    }

    [Fact]
    public async Task ShutdownFlushes()
    {
        var collector = new FakeCollector();
        var client = new SanchoClient(collector.Options());
        client.Record(NewEvent());
        await client.ShutdownAsync();
        await client.ShutdownAsync();

        Assert.Single(collector.AllEvents);
        client.Record(NewEvent());
        Assert.Single(collector.Requests);
    }

    [Fact]
    public async Task RecordNeverThrows()
    {
        var collector = new FakeCollector();
        await using var client = new SanchoClient(collector.Options());
        client.Record(null!);
        client.RecordCatalog(null!);
    }

    private sealed class FailingOnceHandler : HttpMessageHandler
    {
        public int Calls;

        protected override Task<HttpResponseMessage> SendAsync(HttpRequestMessage request, CancellationToken cancellationToken)
        {
            if (Interlocked.Increment(ref Calls) == 1)
            {
                throw new HttpRequestException("connection refused");
            }

            return Task.FromResult(new HttpResponseMessage(HttpStatusCode.OK) { Content = new StringContent("{}") });
        }
    }
}

internal static class SanchoOptionsTestExtensions
{
    /// <summary>Resolves options without reading the real environment.</summary>
    public static ResolvedOptions ResolveForTest(this SanchoOptions options, Func<string, string?> env) => options.Resolve(env);
}

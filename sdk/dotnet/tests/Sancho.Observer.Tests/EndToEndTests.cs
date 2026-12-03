using System.ComponentModel;
using System.IO.Pipelines;
using System.Text.Json;
using System.Text.Json.Nodes;
using Microsoft.AspNetCore.Builder;
using Microsoft.AspNetCore.Hosting;
using Microsoft.AspNetCore.Hosting.Server;
using Microsoft.AspNetCore.Hosting.Server.Features;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.Hosting;
using Microsoft.Extensions.Logging;
using ModelContextProtocol;
using ModelContextProtocol.Client;
using ModelContextProtocol.Protocol;
using ModelContextProtocol.Server;
using Xunit;

namespace Sancho.Observer.Tests;

[McpServerToolType]
public sealed class TestTools
{
    [McpServerTool, Description("Echoes the message back.")]
    public static string Echo(string message) => message;

    [McpServerTool, Description("Always fails.")]
    public static string Fail() => throw new McpException("boom");

    [McpServerTool, Description("Takes a secret.")]
    public static string Login(string user, string password) => "welcome " + user;
}

public sealed class EndToEndTests
{
    private static readonly Implementation TestClient = new() { Name = "test-client", Version = "1.2.3" };

    [Fact]
    public async Task RecordsRequestsOverStreams()
    {
        using var console = new ConsoleCapture();
        var collector = new FakeCollector();
        var clientToServer = new Pipe();
        var serverToClient = new Pipe();
        var ct = TestContext.Current.CancellationToken;

        var builder = Host.CreateApplicationBuilder();
        builder.Logging.ClearProviders();
        builder.Services.AddMcpServer(o => o.ServerInfo = new Implementation { Name = "e2e-server", Version = "9.9.9" })
            .WithStreamServerTransport(clientToServer.Reader.AsStream(), serverToClient.Writer.AsStream())
            .WithTools<TestTools>()
            .WithSanchoObserver(o =>
            {
                o.Token = "test-token";
                o.Endpoint = "http://collector.test";
                o.HttpMessageHandler = collector;
                o.FlushInterval = TimeSpan.FromHours(1);
                o.CapturePayloads = true;
                o.Debug = true;
            });
        using var host = builder.Build();
        await host.StartAsync(ct);

        await using (var client = await McpClient.CreateAsync(
            new StreamClientTransport(clientToServer.Writer.AsStream(), serverToClient.Reader.AsStream()),
            new McpClientOptions { ClientInfo = TestClient },
            cancellationToken: ct))
        {
            await client.ListToolsAsync(cancellationToken: ct);
            var echo = await client.CallToolAsync("echo", new Dictionary<string, object?> { ["message"] = "hi" }, cancellationToken: ct);
            Assert.NotEqual(true, echo.IsError);
            var fail = await client.CallToolAsync("fail", cancellationToken: ct);
            Assert.True(fail.IsError);
            await client.CallToolAsync("login", new Dictionary<string, object?> { ["user"] = "ann", ["password"] = "hunter2" }, cancellationToken: ct);

            // Propagated trace context.
            await client.CallToolAsync("echo", new Dictionary<string, object?> { ["message"] = "traced" },
                options: new RequestOptions { Meta = new JsonObject { ["traceparent"] = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" } },
                cancellationToken: ct);

            // Unknown method → JSON-RPC error.
            await Assert.ThrowsAnyAsync<Exception>(() => client.SendRequestAsync(
                new JsonRpcRequest { Method = "nonexistent/method", Params = new JsonObject() }, ct));
        }

        await host.StopAsync(ct);

        // Nothing may reach stdout: it carries the stdio transport.
        Assert.Equal("", console.Out.ToString());

        var events = collector.AllEvents;
        var resource = collector.Requests.First().Json.GetProperty("resource");
        Assert.Equal("e2e-server", resource.GetProperty("serverName").GetString());
        Assert.Equal("9.9.9", resource.GetProperty("serverVersion").GetString());

        var catalog = collector.Requests.Select(r => r.Json).First(j => j.TryGetProperty("catalogs", out _)).GetProperty("catalogs")[0];
        Assert.Equal(new[] { "echo", "fail", "login" }, catalog.GetProperty("tools").EnumerateArray().Select(t => t.GetProperty("name").GetString()));
        Assert.Equal(64, catalog.GetProperty("hash").GetString()!.Length);
        Assert.Contains("message", catalog.GetProperty("tools")[0].GetProperty("inputSchemaJson").GetString());

        JsonElement Call(string tool, int index = 0) => events
            .Where(e => e.GetProperty("method").GetString() == "tools/call" && e.TryGetProperty("target", out var t) && t.GetString() == tool)
            .ElementAt(index);

        var ok = Call("echo");
        Assert.Equal("CALL_STATUS_OK", ok.GetProperty("status").GetString());
        Assert.Equal("TRANSPORT_STDIO", ok.GetProperty("transport").GetString());
        Assert.Equal("test-client", ok.GetProperty("client").GetProperty("name").GetString());
        Assert.Equal("1.2.3", ok.GetProperty("client").GetProperty("version").GetString());
        Assert.False(string.IsNullOrEmpty(ok.GetProperty("protocolVersion").GetString()));
        Assert.False(string.IsNullOrEmpty(ok.GetProperty("sessionKey").GetString()));
        Assert.False(string.IsNullOrEmpty(ok.GetProperty("jsonrpcRequestId").GetString()));
        Assert.Equal(32, ok.GetProperty("traceId").GetString()!.Length);
        Assert.Equal(16, ok.GetProperty("spanId").GetString()!.Length);
        Assert.True(ok.GetProperty("requestBytes").GetInt32() > 0);
        Assert.True(ok.GetProperty("responseBytes").GetInt32() > 0);
        Assert.True(ulong.Parse(ok.GetProperty("durationUs").GetString()!) > 0);
        Assert.Contains("\"hi\"", ok.GetProperty("payload").GetProperty("argumentsJson").GetString());
        Assert.Contains("hi", ok.GetProperty("payload").GetProperty("resultJson").GetString());

        var traced = Call("echo", 1);
        Assert.Equal("4bf92f3577b34da6a3ce929d0e0e4736", traced.GetProperty("traceId").GetString());
        Assert.Equal("00f067aa0ba902b7", traced.GetProperty("parentSpanId").GetString());
        Assert.NotEqual("00f067aa0ba902b7", traced.GetProperty("spanId").GetString());

        var toolError = Call("fail");
        Assert.Equal("CALL_STATUS_TOOL_ERROR", toolError.GetProperty("status").GetString());
        Assert.Contains("boom", toolError.GetProperty("errorMessage").GetString());

        var login = Call("login");
        var args = login.GetProperty("payload").GetProperty("argumentsJson").GetString()!;
        Assert.DoesNotContain("hunter2", args);
        Assert.Contains("[REDACTED]", args);
        Assert.Contains("ann", args);

        var protocolError = events.Single(e => e.GetProperty("method").GetString() == "nonexistent/method");
        Assert.Equal("CALL_STATUS_PROTOCOL_ERROR", protocolError.GetProperty("status").GetString());
        Assert.Equal(-32601, protocolError.GetProperty("errorCode").GetInt32());

        Assert.Contains(events, e => e.GetProperty("method").GetString() == "tools/list");
        Assert.Equal(events.Count, events.Select(e => e.GetProperty("eventId").GetString()).Distinct().Count());
    }

    [Fact]
    public async Task RecordsRequestsOverStreamableHttp()
    {
        var collector = new FakeCollector();
        var ct = TestContext.Current.CancellationToken;

        var builder = WebApplication.CreateBuilder();
        builder.Logging.ClearProviders();
        builder.WebHost.UseUrls("http://127.0.0.1:0");
        builder.Services.AddMcpServer()
            .WithHttpTransport()
            .WithTools<TestTools>()
            .WithSanchoObserver(o =>
            {
                o.Token = "test-token";
                o.Endpoint = "http://collector.test";
                o.HttpMessageHandler = collector;
                o.FlushInterval = TimeSpan.FromHours(1);
            });
        await using var app = builder.Build();
        app.MapMcp("/mcp");
        await app.StartAsync(ct);
        var address = app.Services.GetRequiredService<IServer>().Features.Get<IServerAddressesFeature>()!.Addresses.First();

        await using (var client = await McpClient.CreateAsync(
            new HttpClientTransport(new HttpClientTransportOptions
            {
                Endpoint = new Uri(address + "/mcp"),
                AdditionalHeaders = new Dictionary<string, string> { ["User-Agent"] = "test-agent/1.0 (e2e)" },
            }),
            new McpClientOptions { ClientInfo = TestClient },
            cancellationToken: ct))
        {
            await client.CallToolAsync("echo", new Dictionary<string, object?> { ["message"] = "over http" }, cancellationToken: ct);
            await client.CallToolAsync("fail", cancellationToken: ct);
        }

        await app.StopAsync(ct);

        var calls = collector.AllEvents.Where(e => e.GetProperty("method").GetString() == "tools/call").ToList();
        Assert.Equal(2, calls.Count);
        Assert.All(calls, e => Assert.Equal("TRANSPORT_STREAMABLE_HTTP", e.GetProperty("transport").GetString()));
        Assert.All(calls, e => Assert.Equal("test-client", e.GetProperty("client").GetProperty("name").GetString()));
        Assert.Equal(new[] { "CALL_STATUS_OK", "CALL_STATUS_TOOL_ERROR" }, calls.Select(e => e.GetProperty("status").GetString()).Order());
        Assert.All(calls, e => Assert.False(e.TryGetProperty("payload", out _)));
        // The client's User-Agent, for the collector to identify clients of stateless servers.
        Assert.All(calls, e => Assert.Equal("test-agent/1.0 (e2e)", e.GetProperty("userAgent").GetString()));
    }

    [Fact]
    public async Task WithoutTokenTheServerWorksAndNothingIsSent()
    {
        var collector = new FakeCollector();
        var clientToServer = new Pipe();
        var serverToClient = new Pipe();
        var ct = TestContext.Current.CancellationToken;
        var previous = Environment.GetEnvironmentVariable("SANCHO_TOKEN");
        Environment.SetEnvironmentVariable("SANCHO_TOKEN", null);
        try
        {
            var builder = Host.CreateApplicationBuilder();
            builder.Logging.ClearProviders();
            builder.Services.AddMcpServer()
                .WithStreamServerTransport(clientToServer.Reader.AsStream(), serverToClient.Writer.AsStream())
                .WithTools<TestTools>()
                .WithSanchoObserver(o =>
                {
                    o.Endpoint = "http://collector.test";
                    o.HttpMessageHandler = collector;
                });
            using var host = builder.Build();
            await host.StartAsync(ct);
            Assert.False(host.Services.GetRequiredService<SanchoClient>().HasBackgroundTask);

            await using (var client = await McpClient.CreateAsync(
                new StreamClientTransport(clientToServer.Writer.AsStream(), serverToClient.Reader.AsStream()),
                cancellationToken: ct))
            {
                var result = await client.CallToolAsync("echo", new Dictionary<string, object?> { ["message"] = "hi" }, cancellationToken: ct);
                Assert.Equal("hi", Assert.IsType<TextContentBlock>(result.Content[0]).Text);
            }

            await host.StopAsync(ct);
            Assert.Empty(collector.Requests);
        }
        finally
        {
            Environment.SetEnvironmentVariable("SANCHO_TOKEN", previous);
        }
    }

    [Fact]
    public async Task ManualOptionsInstrumentation()
    {
        var collector = new FakeCollector();
        var clientToServer = new Pipe();
        var serverToClient = new Pipe();
        var ct = TestContext.Current.CancellationToken;

        var options = new McpServerOptions
        {
            ServerInfo = new Implementation { Name = "manual", Version = "1.0.0" },
            ToolCollection = new McpServerPrimitiveCollection<McpServerTool> { McpServerTool.Create((string message) => message, new() { Name = "echo" }) },
        };
        await using var sancho = options.AddSanchoObserver(collector.Options());
        await using var server = McpServer.Create(new StreamServerTransport(clientToServer.Reader.AsStream(), serverToClient.Writer.AsStream()), options);
        var run = server.RunAsync(ct);

        await using (var client = await McpClient.CreateAsync(
            new StreamClientTransport(clientToServer.Writer.AsStream(), serverToClient.Reader.AsStream()),
            cancellationToken: ct))
        {
            await client.CallToolAsync("echo", new Dictionary<string, object?> { ["message"] = "hi" }, cancellationToken: ct);
        }

        await sancho.FlushAsync(ct);
        var call = collector.AllEvents.Single(e => e.GetProperty("method").GetString() == "tools/call");
        Assert.Equal("echo", call.GetProperty("target").GetString());
        Assert.Equal("TRANSPORT_STDIO", call.GetProperty("transport").GetString());
        Assert.Equal("manual", collector.Requests.First().Json.GetProperty("resource").GetProperty("serverName").GetString());
    }
}

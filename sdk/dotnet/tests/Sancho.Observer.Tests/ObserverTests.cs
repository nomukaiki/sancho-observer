using System.Text.Json.Nodes;
using Xunit;

namespace Sancho.Observer.Tests;

public sealed class ObserverTests
{
    [Theory]
    [InlineData("""{"content":[]}""", CallStatus.Ok)]
    [InlineData("""{"content":[],"isError":false}""", CallStatus.Ok)]
    [InlineData("""{"content":[{"type":"text","text":"nope"}],"isError":true}""", CallStatus.ToolError)]
    [InlineData("""{"resultType":"input_required","inputRequests":{}}""", CallStatus.InputRequired)]
    [InlineData("""{"resultType":"complete"}""", CallStatus.Ok)]
    public void ClassifiesResults(string json, CallStatus expected)
    {
        var e = new McpEvent();
        McpObserver.ClassifyResult(e, JsonNode.Parse(json) as JsonObject);
        Assert.Equal(expected, e.Status);
        if (expected == CallStatus.ToolError)
        {
            Assert.Equal("nope", e.ErrorMessage);
        }
    }

    [Theory]
    [InlineData("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", true)]
    [InlineData("00-00000000000000000000000000000000-00f067aa0ba902b7-01", false)]
    [InlineData("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7", false)]
    [InlineData("garbage", false)]
    [InlineData(null, false)]
    public void ParsesTraceParent(string? value, bool valid)
    {
        Assert.Equal(valid, TraceParent.TryParse(value, out var traceId, out var spanId));
        if (valid)
        {
            Assert.Equal("4bf92f3577b34da6a3ce929d0e0e4736", traceId);
            Assert.Equal("00f067aa0ba902b7", spanId);
        }
    }

    [Theory]
    [InlineData("password", true)]
    [InlineData("api_key", true)]
    [InlineData("X-Api-Key", true)]
    [InlineData("accessToken", true)]
    [InlineData("Authorization", true)]
    [InlineData("client_secret", true)]
    [InlineData("max_tokens", false)]
    [InlineData("author", false)]
    [InlineData("query", false)]
    public void DetectsSensitiveKeys(string key, bool sensitive) =>
        Assert.Equal(sensitive, Payloads.IsSensitive(key, new HashSet<string>()));

    [Fact]
    public void RedactsNestedValuesAndCustomKeys()
    {
        var node = JsonNode.Parse("""{"user":"ann","auth":{"password":"x"},"items":[{"token":"y","ssn":"123"}]}""");
        var truncated = false;
        var json = Payloads.Capture(node, new HashSet<string>(StringComparer.OrdinalIgnoreCase) { "SSN" }, ref truncated)!;

        Assert.Equal("""{"user":"ann","auth":"[REDACTED]","items":[{"token":"[REDACTED]","ssn":"[REDACTED]"}]}""", json);
        Assert.False(truncated);
        // The original is untouched.
        Assert.Equal("x", node!["auth"]!["password"]!.GetValue<string>());
    }

    [Fact]
    public void TruncatesTo64KiBOnACharacterBoundary()
    {
        var text = new string('a', Payloads.MaxBytes - 1) + "éé";
        var truncated = false;
        var result = Payloads.Truncate(text, Payloads.MaxBytes, ref truncated);

        Assert.True(truncated);
        Assert.Equal(Payloads.MaxBytes - 1, result.Length);
        Assert.True(System.Text.Encoding.UTF8.GetByteCount(result) <= Payloads.MaxBytes);
    }

    [Fact]
    public void CatalogHashIsStableAndContentSensitive()
    {
        CatalogSnapshot Make(string description) => new()
        {
            Tools = [new CatalogTool { Name = "a", Description = description }],
            Prompts = [new CatalogPrompt { Name = "p" }],
            Resources = [new CatalogResource { Uri = "file:///{path}", IsTemplate = true }],
        };

        Assert.Equal(McpObserver.HashOf(Make("x")), McpObserver.HashOf(Make("x")));
        Assert.NotEqual(McpObserver.HashOf(Make("x")), McpObserver.HashOf(Make("y")));
    }
}

// A small MCP server instrumented with Sancho.
//
//   dotnet run -- --stdio      stdio transport (for local MCP clients)
//   dotnet run                 streamable HTTP on http://localhost:5000/mcp
//
// Set SANCHO_TOKEN and SANCHO_ENDPOINT to send events; without them the SDK does nothing.
using System.ComponentModel;
using ModelContextProtocol.Server;

if (args.Contains("--stdio"))
{
    var builder = Host.CreateApplicationBuilder(args);
    // stdout carries the protocol: send all logs to stderr.
    builder.Logging.AddConsole(o => o.LogToStandardErrorThreshold = LogLevel.Trace);
    builder.Services.AddMcpServer()
        .WithStdioServerTransport()
        .WithTools<SampleTools>()
        .WithSanchoObserver();
    await builder.Build().RunAsync();
}
else
{
    var builder = WebApplication.CreateBuilder(args);
    builder.Services.AddMcpServer()
        .WithHttpTransport()
        .WithTools<SampleTools>()
        .WithSanchoObserver(o => o.Attributes["environment"] = "sample");
    var app = builder.Build();
    app.MapMcp("/mcp");
    await app.RunAsync();
}

[McpServerToolType]
public sealed class SampleTools
{
    [McpServerTool, Description("Echoes the message back.")]
    public static string Echo([Description("Text to echo")] string message) => message;

    [McpServerTool, Description("Adds two numbers.")]
    public static int Add(int a, int b) => a + b;

    [McpServerTool, Description("Always fails, to show tool errors.")]
    public static string Fail() => throw new InvalidOperationException("this tool always fails");
}

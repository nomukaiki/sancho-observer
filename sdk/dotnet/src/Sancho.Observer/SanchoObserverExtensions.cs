using System.Reflection;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.DependencyInjection.Extensions;
using Microsoft.Extensions.Hosting;
using Microsoft.Extensions.Options;
using ModelContextProtocol.Protocol;
using ModelContextProtocol.Server;
using Sancho.Observer;

// Same namespace as AddMcpServer() so the extension shows up without an extra using.
namespace Microsoft.Extensions.DependencyInjection;

/// <summary>Registers the Sancho SDK on an MCP server built with the C# MCP SDK.</summary>
public static class SanchoObserverBuilderExtensions
{
    /// <summary>
    /// Records every MCP request this server handles and sends it to Sancho.
    /// </summary>
    /// <remarks>
    /// Works with the stdio, stream and ASP.NET Core streamable HTTP transports. Configuration
    /// comes from <c>SANCHO_*</c> environment variables unless set in <paramref name="configure"/>.
    /// Without <c>SANCHO_TOKEN</c> nothing is sent and no background work runs.
    /// </remarks>
    /// <example>
    /// <code>
    /// builder.Services.AddMcpServer().WithStdioServerTransport().WithTools&lt;MyTools&gt;().WithSanchoObserver();
    /// </code>
    /// </example>
    public static IMcpServerBuilder WithSanchoObserver(this IMcpServerBuilder builder, Action<SanchoOptions>? configure = null)
    {
        ArgumentNullException.ThrowIfNull(builder);
        var services = builder.Services;

        services.AddOptions<SanchoOptions>();
        if (configure is not null)
        {
            services.Configure(configure);
        }

        services.TryAddSingleton(sp => new SanchoClient(sp.GetRequiredService<IOptions<SanchoOptions>>().Value));
        services.TryAddSingleton(sp =>
        {
            var client = sp.GetRequiredService<SanchoClient>();
            McpTransport? transport = null;
            return new McpObserver(
                client,
                () => sp.GetService<IOptions<McpServerOptions>>()?.Value,
                () => transport ??= DefaultTransport(sp));
        });

        // Filters are added through IConfigureOptions so they can reach the singletons above.
        services.AddSingleton<IConfigureOptions<McpServerOptions>>(sp => new ConfigureOptions<McpServerOptions>(options =>
        {
            var observer = sp.GetRequiredService<McpObserver>();
            options.Filters.Message.IncomingFilters.Add(observer.IncomingFilter);
            options.Filters.Message.OutgoingFilters.Add(observer.OutgoingFilter);
        }));

        services.AddHostedService<SanchoHostedService>();
        HttpUserAgent.Register(services);
        return builder;
    }

    /// <summary>
    /// Instruments an <see cref="McpServerOptions"/> used with <c>McpServer.Create</c> directly
    /// (without dependency injection). Dispose the returned client on shutdown to flush.
    /// </summary>
    /// <param name="options">Server options to add the filters to.</param>
    /// <param name="sanchoOptions">SDK options; unset values come from the environment.</param>
    /// <param name="transport">Transport the server runs on, when the SDK cannot tell (stdio / streams).</param>
    public static SanchoClient AddSanchoObserver(this McpServerOptions options, SanchoOptions? sanchoOptions = null, McpTransport transport = McpTransport.Stdio)
    {
        ArgumentNullException.ThrowIfNull(options);
        var client = new SanchoClient(sanchoOptions);
        try
        {
            if (!client.Enabled)
            {
                return client;
            }

            var observer = new McpObserver(client, () => options, () => transport);
            options.Filters.Message.IncomingFilters.Add(observer.IncomingFilter);
            options.Filters.Message.OutgoingFilters.Add(observer.OutgoingFilter);
            SanchoHostedService.Attach(client, options);
        }
        catch (Exception ex)
        {
            client.Log.Debug("setup failed: " + ex.Message);
        }

        return client;
    }

    private static McpTransport DefaultTransport(IServiceProvider services)
    {
        try
        {
            // Single-session servers (stdio, streams) register their transport; HTTP requests carry their own.
            return services.GetService<ITransport>() is { } transport ? McpObserver.Classify(transport) : McpTransport.Unspecified;
        }
        catch
        {
            return McpTransport.Unspecified;
        }
    }
}

/// <summary>Sends the catalog at start-up and on change, flushes on shutdown.</summary>
internal sealed class SanchoHostedService(SanchoClient client, IOptions<McpServerOptions> serverOptions) : IHostedService
{
    public Task StartAsync(CancellationToken cancellationToken)
    {
        try
        {
            if (client.Enabled)
            {
                Attach(client, serverOptions.Value);
            }
        }
        catch (Exception ex)
        {
            client.Log.Debug("start-up failed: " + ex.Message);
        }

        return Task.CompletedTask;
    }

    public async Task StopAsync(CancellationToken cancellationToken)
    {
        try
        {
            await client.ShutdownAsync(TimeSpan.FromSeconds(5)).WaitAsync(cancellationToken).ConfigureAwait(false);
        }
        catch (Exception ex)
        {
            client.Log.Debug("shutdown failed: " + ex.Message);
        }
    }

    /// <summary>Fills in the server identity and keeps the catalog up to date.</summary>
    internal static void Attach(SanchoClient client, McpServerOptions options)
    {
        var entry = Assembly.GetEntryAssembly()?.GetName();
        client.ServerName ??= options.ServerInfo?.Name ?? entry?.Name;
        client.ServerVersion ??= options.ServerInfo?.Version ?? entry?.Version?.ToString();

        void Send()
        {
            try
            {
                client.RecordCatalog(McpObserver.BuildCatalog(options));
            }
            catch (Exception ex)
            {
                client.Log.Debug("catalog failed: " + ex.Message);
            }
        }

        Send();
        EventHandler changed = (_, _) => Send();
        if (options.ToolCollection is { } tools) tools.Changed += changed;
        if (options.PromptCollection is { } prompts) prompts.Changed += changed;
        if (options.ResourceCollection is { } resources) resources.Changed += changed;
    }
}

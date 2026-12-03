using System.Diagnostics.CodeAnalysis;
using System.Reflection;
using Microsoft.Extensions.DependencyInjection;
using Microsoft.Extensions.DependencyInjection.Extensions;

namespace Sancho.Observer;

/// <summary>
/// Reads the HTTP <c>User-Agent</c> of the request being handled, through ASP.NET Core's
/// <c>IHttpContextAccessor</c> when the host has one. Lets the collector identify the client when
/// the request does not: with stateless HTTP only <c>initialize</c> carries clientInfo.
/// The package does not reference ASP.NET Core, so the accessor is found by name; when it is
/// missing (stdio hosts, trimmed apps) this returns null.
/// </summary>
internal static class HttpUserAgent
{
    private const int MaxBytes = 256;

    private static readonly Lazy<Accessors?> Members = new(Load);

    public static string? Get(IServiceProvider? services)
    {
        try
        {
            var m = Members.Value;
            if (m is null || services?.GetService(m.AccessorType) is not { } accessor)
            {
                return null;
            }

            var httpContext = m.HttpContext.GetValue(accessor);
            var request = httpContext is null ? null : m.Request.GetValue(httpContext);
            var headers = request is null ? null : m.Headers.GetValue(request);
            var value = headers is null ? null : m.Item.GetValue(headers, ["User-Agent"])?.ToString()?.Trim();
            if (string.IsNullOrEmpty(value))
            {
                return null;
            }

            var truncated = false;
            return Payloads.Truncate(value, MaxBytes, ref truncated);
        }
        catch
        {
            return null;
        }
    }

    /// <summary>
    /// In an ASP.NET Core host, registers <c>IHttpContextAccessor</c> unless the app already did
    /// (the same as <c>services.AddHttpContextAccessor()</c>), so that <see cref="Get"/> can read
    /// the request headers. Does nothing in other hosts.
    /// </summary>
    [UnconditionalSuppressMessage("Trimming", "IL2057", Justification = "Best effort: nothing is registered when the type was trimmed.")]
    [UnconditionalSuppressMessage("Trimming", "IL2072", Justification = "HttpContextAccessor has a public parameterless constructor; when trimmed, Get returns null.")]
    public static void Register(IServiceCollection services)
    {
        try
        {
            var m = Members.Value;
            var impl = Type.GetType("Microsoft.AspNetCore.Http.HttpContextAccessor, Microsoft.AspNetCore.Http", throwOnError: false);
            if (m is not null && impl is not null)
            {
                services.TryAddSingleton(m.AccessorType, impl);
            }
        }
        catch
        {
            // Not an ASP.NET Core host: the User-Agent is simply not recorded.
        }
    }

    private sealed record Accessors(Type AccessorType, PropertyInfo HttpContext, PropertyInfo Request, PropertyInfo Headers, PropertyInfo Item);

    [UnconditionalSuppressMessage("Trimming", "IL2026", Justification = "Best effort: returns null when the members were trimmed.")]
    [UnconditionalSuppressMessage("Trimming", "IL2057", Justification = "Best effort: returns null when the type was trimmed.")]
    [UnconditionalSuppressMessage("Trimming", "IL2075", Justification = "Best effort: returns null when the members were trimmed.")]
    private static Accessors? Load()
    {
        try
        {
            var accessorType = Type.GetType("Microsoft.AspNetCore.Http.IHttpContextAccessor, Microsoft.AspNetCore.Http.Abstractions", throwOnError: false);
            var asm = accessorType?.Assembly;
            var contextProp = accessorType?.GetProperty("HttpContext");
            var requestProp = asm?.GetType("Microsoft.AspNetCore.Http.HttpContext")?.GetProperty("Request");
            var headersProp = asm?.GetType("Microsoft.AspNetCore.Http.HttpRequest")?.GetProperty("Headers");
            // IHeaderDictionary lives in another assembly (Microsoft.AspNetCore.Http.Features).
            var itemProp = headersProp?.PropertyType.GetProperty("Item", [typeof(string)]);
            return accessorType is null || contextProp is null || requestProp is null || headersProp is null || itemProp is null
                ? null
                : new Accessors(accessorType, contextProp, requestProp, headersProp, itemProp);
        }
        catch
        {
            return null;
        }
    }
}

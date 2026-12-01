using System.Text;
using System.Text.Json;
using System.Text.Json.Nodes;

namespace Sancho.Observer;

/// <summary>Redaction and truncation of captured payloads.</summary>
internal static class Payloads
{
    public const int MaxBytes = 64 * 1024;
    public const int MaxErrorMessageBytes = 1024;
    public const string Redacted = "[REDACTED]";

    // Matched against the key lower-cased with '-', '_' and '.' removed.
    private static readonly string[] SensitiveAnywhere =
        ["password", "passwd", "passphrase", "secret", "credential", "privatekey", "apikey", "cookie"];

    private static readonly string[] SensitiveSuffixes =
        ["token", "auth", "authorization", "sessionid", "accesskey", "signature"];

    public static bool IsSensitive(string key, ISet<string> extra)
    {
        if (extra.Contains(key))
        {
            return true;
        }

        var normalized = new StringBuilder(key.Length);
        foreach (var c in key)
        {
            if (c is not ('-' or '_' or '.'))
            {
                normalized.Append(char.ToLowerInvariant(c));
            }
        }

        var k = normalized.ToString();
        return SensitiveAnywhere.Any(s => k.Contains(s, StringComparison.Ordinal))
            || SensitiveSuffixes.Any(s => k.EndsWith(s, StringComparison.Ordinal));
    }

    /// <summary>Serializes <paramref name="node"/> with sensitive object keys replaced, truncated to 64 KiB.</summary>
    public static string? Capture(JsonNode? node, ISet<string> extraKeys, ref bool truncated)
    {
        if (node is null)
        {
            return null;
        }

        var copy = node.DeepClone();
        RedactInPlace(copy, extraKeys);
        var json = copy.ToJsonString(new JsonSerializerOptions { WriteIndented = false });
        return Truncate(json, MaxBytes, ref truncated);
    }

    private static void RedactInPlace(JsonNode? node, ISet<string> extraKeys)
    {
        switch (node)
        {
            case JsonObject obj:
                foreach (var key in obj.Select(kv => kv.Key).ToList())
                {
                    if (IsSensitive(key, extraKeys))
                    {
                        obj[key] = Redacted;
                    }
                    else
                    {
                        RedactInPlace(obj[key], extraKeys);
                    }
                }

                break;
            case JsonArray array:
                foreach (var item in array)
                {
                    RedactInPlace(item, extraKeys);
                }

                break;
        }
    }

    /// <summary>Cuts <paramref name="text"/> to at most <paramref name="maxBytes"/> UTF-8 bytes.</summary>
    public static string Truncate(string text, int maxBytes, ref bool truncated)
    {
        if (Encoding.UTF8.GetMaxByteCount(text.Length) <= maxBytes || Encoding.UTF8.GetByteCount(text) <= maxBytes)
        {
            return text;
        }

        truncated = true;
        var bytes = Encoding.UTF8.GetBytes(text);
        var cut = maxBytes;
        // Do not split a multi-byte character: back up over continuation bytes (10xxxxxx).
        while (cut > 0 && (bytes[cut] & 0xC0) == 0x80)
        {
            cut--;
        }

        return Encoding.UTF8.GetString(bytes, 0, cut);
    }

    public static string? TruncateMessage(string? message)
    {
        if (message is null)
        {
            return null;
        }

        var ignored = false;
        return Truncate(message, MaxErrorMessageBytes, ref ignored);
    }
}

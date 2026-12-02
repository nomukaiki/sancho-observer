namespace Sancho.Observer;

/// <summary>Diagnostics go to stderr only: stdout carries the MCP stdio transport.</summary>
internal sealed class Log(bool debug)
{
    private int _warnedOnce;

    public bool DebugEnabled { get; } = debug;

    public void Debug(string message)
    {
        if (DebugEnabled)
        {
            Write(message);
        }
    }

    /// <summary>Writes the message the first time any once-warning is logged.</summary>
    public void WarnOnce(string message)
    {
        if (Interlocked.Exchange(ref _warnedOnce, 1) == 0 || DebugEnabled)
        {
            Write(message);
        }
    }

    private static void Write(string message)
    {
        try
        {
            Console.Error.WriteLine("[sancho] " + message);
        }
        catch
        {
            // stderr may be closed; never fail the host because of logging.
        }
    }
}

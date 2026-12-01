// All diagnostics go to stderr: on the stdio transport, stdout carries the MCP protocol.

const PREFIX = '[sancho] ';

export interface Logger {
  debug(message: string): void;
  warn(message: string): void;
}

export function createLogger(debug: boolean): Logger {
  return {
    debug(message) {
      if (debug) write(message);
    },
    warn(message) {
      write(message);
    },
  };
}

function write(message: string): void {
  try {
    process.stderr.write(PREFIX + message + '\n');
  } catch {
    // stderr closed: nothing else to do.
  }
}

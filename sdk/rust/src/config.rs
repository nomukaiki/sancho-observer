use std::collections::BTreeMap;
use std::time::Duration;

use crate::wire::Transport;

/// SDK settings. Every field left as `None` falls back to its environment variable, then to
/// the default. Values set in code always win over the environment.
///
/// ```
/// let options = sancho_observer::Options {
///     server_name: Some("issue-tracker".into()),
///     ..Default::default()
/// };
/// # let _ = options;
/// ```
/// Construct it with `..Default::default()` so new fields do not break your code.
#[derive(Debug, Clone, Default)]
pub struct Options {
    /// Ingest token (`SANCHO_TOKEN`). Without one the SDK is a complete no-op.
    pub token: Option<String>,
    /// Collector base URL (`SANCHO_ENDPOINT`), e.g. `https://collector.example.com`.
    /// Required: there is no default.
    pub endpoint: Option<String>,
    /// Server name (`SANCHO_SERVER_NAME`); defaults to the instrumented server's
    /// `serverInfo.name`.
    pub server_name: Option<String>,
    /// Server version (`SANCHO_SERVER_VERSION`); defaults to `serverInfo.version`.
    pub server_version: Option<String>,
    /// Capture redacted, truncated arguments and results (`SANCHO_CAPTURE_PAYLOADS`).
    /// Off by default.
    pub capture_payloads: Option<bool>,
    /// Log SDK diagnostics to stderr (`SANCHO_DEBUG`). Never writes to stdout.
    pub debug: Option<bool>,
    /// Override the transport reported for each event. By default it is detected:
    /// streamable HTTP when the request came through rmcp's HTTP server, stdio otherwise.
    pub transport: Option<Transport>,
    /// Resource attributes sent with every batch (low cardinality, e.g. `env=prod`).
    pub attributes: BTreeMap<String, String>,
    /// Ask the server for its tools, prompts and resources when the first request arrives,
    /// so the catalog is known before anyone lists it. Default `true`.
    pub discover_catalog: Option<bool>,
    /// Flush interval. Default 2 s.
    pub flush_interval: Option<Duration>,
    /// Flush as soon as this many events are queued. Default 100.
    pub max_batch_size: Option<usize>,
    /// Queue capacity; the oldest events are dropped beyond it. Default 10 000.
    pub max_queue_size: Option<usize>,
    /// HTTP timeout for one export. Default 10 s.
    pub request_timeout: Option<Duration>,
    /// How long [`Client::shutdown`](crate::Client::shutdown) waits for the last flush.
    /// Default 5 s.
    pub shutdown_timeout: Option<Duration>,
}

/// Collector limit on events per request.
pub(crate) const MAX_EVENTS_PER_REQUEST: usize = 1000;

#[derive(Debug, Clone)]
pub(crate) struct Config {
    pub token: String,
    pub export_url: String,
    pub server_name: String,
    pub server_version: String,
    pub capture_payloads: bool,
    pub debug: bool,
    pub transport: Option<Transport>,
    pub attributes: BTreeMap<String, String>,
    pub discover_catalog: bool,
    pub flush_interval: Duration,
    pub max_batch_size: usize,
    pub max_queue_size: usize,
    pub request_timeout: Duration,
    pub shutdown_timeout: Duration,
}

fn env(name: &str) -> Option<String> {
    std::env::var(name)
        .ok()
        .map(|v| v.trim().to_owned())
        .filter(|v| !v.is_empty())
}

fn env_bool(name: &str) -> Option<bool> {
    env(name).map(|v| matches!(v.to_ascii_lowercase().as_str(), "1" | "true" | "yes" | "on"))
}

pub(crate) enum Resolved {
    Enabled(Config),
    /// No token: do nothing at all.
    Disabled {
        debug: bool,
        reason: &'static str,
    },
}

impl Options {
    pub(crate) fn resolve(self) -> Resolved {
        let debug = self
            .debug
            .or_else(|| env_bool("SANCHO_DEBUG"))
            .unwrap_or(false);
        let token = match self.token.or_else(|| env("SANCHO_TOKEN")) {
            Some(t) if !t.trim().is_empty() => t.trim().to_owned(),
            _ => {
                return Resolved::Disabled {
                    debug,
                    reason: "SANCHO_TOKEN is not set; telemetry disabled",
                }
            }
        };
        let endpoint = match self.endpoint.or_else(|| env("SANCHO_ENDPOINT")) {
            Some(e) if !e.trim().is_empty() => e.trim().trim_end_matches('/').to_owned(),
            _ => {
                return Resolved::Disabled {
                    debug: true,
                    reason: "SANCHO_TOKEN is set but SANCHO_ENDPOINT is not; telemetry disabled",
                }
            }
        };
        Resolved::Enabled(Config {
            token,
            export_url: format!("{endpoint}/sancho.collector.v1.CollectorService/Export"),
            server_name: self
                .server_name
                .or_else(|| env("SANCHO_SERVER_NAME"))
                .unwrap_or_default(),
            server_version: self
                .server_version
                .or_else(|| env("SANCHO_SERVER_VERSION"))
                .unwrap_or_default(),
            capture_payloads: self
                .capture_payloads
                .or_else(|| env_bool("SANCHO_CAPTURE_PAYLOADS"))
                .unwrap_or(false),
            debug,
            transport: self.transport,
            attributes: self.attributes,
            discover_catalog: self.discover_catalog.unwrap_or(true),
            flush_interval: self
                .flush_interval
                .filter(|d| !d.is_zero())
                .unwrap_or(Duration::from_secs(2)),
            max_batch_size: self
                .max_batch_size
                .unwrap_or(100)
                .clamp(1, MAX_EVENTS_PER_REQUEST),
            max_queue_size: self.max_queue_size.unwrap_or(10_000).max(1),
            request_timeout: self.request_timeout.unwrap_or(Duration::from_secs(10)),
            shutdown_timeout: self.shutdown_timeout.unwrap_or(Duration::from_secs(5)),
        })
    }
}

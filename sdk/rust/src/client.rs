use std::collections::VecDeque;
use std::io::Write as _;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, MutexGuard, Weak};
use std::time::Duration;

use tokio::sync::{mpsc, oneshot, Notify};
use tokio::time::Instant;

use crate::config::{Config, Options, Resolved, MAX_EVENTS_PER_REQUEST};
use crate::util::{new_uuid, now_unix_nano};
use crate::wire::{
    Catalog, CatalogPrompt, CatalogResource, CatalogSnapshot, CatalogTool, ConnectError,
    ExportRequest, ExportResponse, McpEvent, Resource,
};

/// SDK name reported in every batch.
pub const SDK_NAME: &str = "sancho-rust";
/// SDK version reported in every batch.
pub const SDK_VERSION: &str = env!("CARGO_PKG_VERSION");

const MAX_ATTEMPTS: u32 = 6;
const INITIAL_BACKOFF: Duration = Duration::from_millis(500);
const MAX_BACKOFF: Duration = Duration::from_secs(30);

/// Sends MCP events and catalog snapshots to a Sancho collector.
///
/// Cheap to clone; clones share one queue and one background task. Without a token every
/// method is a no-op. Nothing here blocks on the network: [`record`](Self::record) only
/// appends to an in-memory queue that a background tokio task drains every ~2 s, or as
/// soon as 100 events are waiting.
#[derive(Clone, Default)]
pub struct Client {
    inner: Option<Arc<Inner>>,
}

impl std::fmt::Debug for Client {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Client")
            .field("enabled", &self.is_enabled())
            .finish()
    }
}

struct Inner {
    config: Config,
    http: reqwest::Client,
    resource: Mutex<Resource>,
    state: Mutex<State>,
    wake: Notify,
    worker: Mutex<Option<mpsc::UnboundedSender<Command>>>,
    /// Set after `unauthenticated`: nothing more is sent.
    stopped: AtomicBool,
    /// Set by `shutdown`: further events are ignored.
    closed: AtomicBool,
    warned_no_runtime: AtomicBool,
    discovery_claimed: AtomicBool,
}

#[derive(Default)]
struct State {
    queue: VecDeque<McpEvent>,
    dropped: u64,
    catalog: Catalog,
    catalog_dirty: bool,
    sent_catalog_hash: Option<String>,
    not_before: Option<Instant>,
}

enum Command {
    Flush(oneshot::Sender<()>),
    Shutdown(oneshot::Sender<()>),
}

enum Outcome {
    Delivered,
    /// The batch is gone (invalid, or retries exhausted).
    Dropped,
    Unauthenticated,
}

fn lock<T>(m: &Mutex<T>) -> MutexGuard<'_, T> {
    m.lock().unwrap_or_else(|e| e.into_inner())
}

/// Writes one line to stderr, ignoring failures (never stdout, never panics).
pub(crate) fn stderr_line(msg: &str) {
    let _ = writeln!(std::io::stderr(), "[sancho] {msg}");
}

impl Client {
    /// Creates a client from `options`, falling back to the `SANCHO_*` environment
    /// variables. Returns a disabled (no-op) client when there is no token or endpoint.
    pub fn new(options: Options) -> Client {
        match options.resolve() {
            Resolved::Disabled { debug, reason } => {
                if debug {
                    stderr_line(reason);
                }
                Client { inner: None }
            }
            Resolved::Enabled(config) => {
                let http = reqwest::Client::builder()
                    .timeout(config.request_timeout)
                    .user_agent(format!("{SDK_NAME}/{SDK_VERSION}"))
                    .build();
                let http = match http {
                    Ok(h) => h,
                    Err(e) => {
                        stderr_line(&format!(
                            "cannot build HTTP client, telemetry disabled: {e}"
                        ));
                        return Client { inner: None };
                    }
                };
                let resource = Resource {
                    sdk_name: SDK_NAME.to_owned(),
                    sdk_version: SDK_VERSION.to_owned(),
                    sdk_language: "rust".to_owned(),
                    server_name: config.server_name.clone(),
                    server_version: config.server_version.clone(),
                    instance_id: new_uuid(),
                    attributes: config.attributes.clone(),
                };
                let inner = Arc::new(Inner {
                    config,
                    http,
                    resource: Mutex::new(resource),
                    state: Mutex::new(State::default()),
                    wake: Notify::new(),
                    worker: Mutex::new(None),
                    stopped: AtomicBool::new(false),
                    closed: AtomicBool::new(false),
                    warned_no_runtime: AtomicBool::new(false),
                    discovery_claimed: AtomicBool::new(false),
                });
                inner.debug("enabled");
                inner.ensure_worker();
                Client { inner: Some(inner) }
            }
        }
    }

    /// Same as `Client::new(Options::default())`: configured from the environment only.
    pub fn from_env() -> Client {
        Client::new(Options::default())
    }

    /// A client that does nothing.
    pub fn disabled() -> Client {
        Client { inner: None }
    }

    /// True when a token and endpoint are configured and the collector has not rejected
    /// the token.
    pub fn is_enabled(&self) -> bool {
        self.inner
            .as_ref()
            .is_some_and(|i| !i.stopped.load(Ordering::Relaxed))
    }

    /// Whether arguments and results should be captured.
    pub fn captures_payloads(&self) -> bool {
        self.inner
            .as_ref()
            .is_some_and(|i| i.config.capture_payloads)
    }

    pub(crate) fn config(&self) -> Option<&Config> {
        self.inner.as_ref().map(|i| &i.config)
    }

    /// True the first time it is called: catalog discovery runs once per client.
    pub(crate) fn claim_discovery(&self) -> bool {
        self.inner.as_ref().is_some_and(|i| {
            i.config.discover_catalog && !i.discovery_claimed.swap(true, Ordering::Relaxed)
        })
    }

    /// Queues one event. Fills `event_id` and `start_time_unix_nano` when they are empty.
    /// When the queue is full the oldest event is dropped.
    pub fn record(&self, mut event: McpEvent) {
        let Some(inner) = &self.inner else { return };
        if inner.stopped.load(Ordering::Relaxed) || inner.closed.load(Ordering::Relaxed) {
            return;
        }
        if event.event_id.is_empty() {
            event.event_id = new_uuid();
        }
        if event.start_time_unix_nano == 0 {
            event.start_time_unix_nano = now_unix_nano();
        }
        let wake = {
            let mut st = lock(&inner.state);
            st.queue.push_back(event);
            while st.queue.len() > inner.config.max_queue_size {
                st.queue.pop_front();
                st.dropped += 1;
            }
            st.queue.len() >= inner.config.max_batch_size
        };
        inner.ensure_worker();
        if wake {
            inner.wake.notify_one();
        }
    }

    /// Replaces the whole catalog. A snapshot is sent when its hash changes.
    pub fn set_catalog(&self, catalog: Catalog) {
        self.update_catalog(|c| *c = catalog);
    }

    pub(crate) fn set_catalog_tools(&self, tools: Vec<CatalogTool>) {
        self.update_catalog(|c| c.tools = tools);
    }

    pub(crate) fn set_catalog_prompts(&self, prompts: Vec<CatalogPrompt>) {
        self.update_catalog(|c| c.prompts = prompts);
    }

    pub(crate) fn set_catalog_resources(&self, items: Vec<CatalogResource>, templates: bool) {
        self.update_catalog(|c| {
            c.resources.retain(|r| r.is_template != templates);
            c.resources.extend(items);
        });
    }

    fn update_catalog(&self, f: impl FnOnce(&mut Catalog)) {
        let Some(inner) = &self.inner else { return };
        if inner.stopped.load(Ordering::Relaxed) {
            return;
        }
        {
            let mut st = lock(&inner.state);
            f(&mut st.catalog);
            st.catalog.normalize();
            st.catalog_dirty = true;
        }
        inner.ensure_worker();
    }

    /// Fills the server name/version when neither options nor environment set them.
    pub(crate) fn set_server_info_default(&self, name: &str, version: &str) {
        let Some(inner) = &self.inner else { return };
        let mut r = lock(&inner.resource);
        if r.server_name.is_empty() {
            r.server_name = name.to_owned();
        }
        if r.server_version.is_empty() {
            r.server_version = version.to_owned();
        }
    }

    /// Sends everything queued now and waits for it (or until the retries give up).
    pub async fn flush(&self) {
        let Some(inner) = &self.inner else { return };
        if !inner.ensure_worker() {
            return;
        }
        let (tx, rx) = oneshot::channel();
        if inner.send_command(Command::Flush(tx)) {
            let _ = rx.await;
        }
    }

    /// Flushes best-effort (bounded by the shutdown timeout) and stops the background task.
    /// Events recorded afterwards are ignored.
    pub async fn shutdown(&self) {
        let Some(inner) = &self.inner else { return };
        if inner.closed.load(Ordering::SeqCst) || !inner.ensure_worker() {
            inner.closed.store(true, Ordering::SeqCst);
            return;
        }
        inner.closed.store(true, Ordering::SeqCst);
        let (tx, rx) = oneshot::channel();
        if inner.send_command(Command::Shutdown(tx)) {
            let timeout = inner.config.shutdown_timeout;
            if tokio::time::timeout(timeout, rx).await.is_err() {
                inner.debug("shutdown timed out; unsent events dropped");
            }
        }
        *lock(&inner.worker) = None;
    }
}

impl Inner {
    fn debug(&self, msg: &str) {
        if self.config.debug {
            stderr_line(msg);
        }
    }

    fn send_command(&self, cmd: Command) -> bool {
        match lock(&self.worker).as_ref() {
            Some(tx) => tx.send(cmd).is_ok(),
            None => false,
        }
    }

    /// Starts the background task on the current tokio runtime if it is not running.
    /// Returns whether a worker is running.
    fn ensure_worker(self: &Arc<Self>) -> bool {
        let mut worker = lock(&self.worker);
        if worker.as_ref().is_some_and(|tx| !tx.is_closed()) {
            return true;
        }
        if self.closed.load(Ordering::Relaxed) || self.stopped.load(Ordering::Relaxed) {
            return false;
        }
        match tokio::runtime::Handle::try_current() {
            Ok(handle) => {
                let (tx, rx) = mpsc::unbounded_channel();
                handle.spawn(run_worker(Arc::downgrade(self), rx));
                *worker = Some(tx);
                true
            }
            Err(_) => {
                if !self.warned_no_runtime.swap(true, Ordering::Relaxed) {
                    self.debug("no tokio runtime yet; events stay queued until one is available");
                }
                false
            }
        }
    }

    /// Takes up to one request's worth of events plus the catalog snapshot if it changed.
    fn take_batch(&self) -> (Vec<McpEvent>, Vec<CatalogSnapshot>) {
        let mut st = lock(&self.state);
        if st.dropped > 0 {
            self.debug(&format!("queue full: dropped {} oldest events", st.dropped));
            st.dropped = 0;
        }
        let n = st.queue.len().min(MAX_EVENTS_PER_REQUEST);
        let events: Vec<McpEvent> = st.queue.drain(..n).collect();
        let mut catalogs = Vec::new();
        if st.catalog_dirty {
            st.catalog_dirty = false;
            let hash = st.catalog.hash();
            if st.sent_catalog_hash.as_deref() != Some(hash.as_str()) {
                catalogs.push(CatalogSnapshot {
                    time_unix_nano: now_unix_nano(),
                    hash,
                    tools: st.catalog.tools.clone(),
                    prompts: st.catalog.prompts.clone(),
                    resources: st.catalog.resources.clone(),
                });
            }
        }
        (events, catalogs)
    }

    /// Sends everything queued, one request at a time.
    async fn send_all(&self) {
        loop {
            if self.stopped.load(Ordering::Relaxed) {
                return;
            }
            let (events, catalogs) = self.take_batch();
            if events.is_empty() && catalogs.is_empty() {
                return;
            }
            let not_before = lock(&self.state).not_before.take();
            if let Some(t) = not_before {
                tokio::time::sleep_until(t).await;
            }
            match self.export(&events, &catalogs).await {
                Outcome::Delivered => {
                    if let Some(c) = catalogs.into_iter().next() {
                        lock(&self.state).sent_catalog_hash = Some(c.hash);
                    }
                }
                Outcome::Dropped => {
                    if !catalogs.is_empty() {
                        // Try the catalog again with the next batch.
                        lock(&self.state).catalog_dirty = true;
                    }
                    return;
                }
                Outcome::Unauthenticated => {
                    self.stopped.store(true, Ordering::SeqCst);
                    let mut st = lock(&self.state);
                    st.queue.clear();
                    st.catalog_dirty = false;
                    drop(st);
                    stderr_line(
                        "collector rejected SANCHO_TOKEN (unauthenticated); telemetry stopped",
                    );
                    return;
                }
            }
        }
    }

    /// One export with retries. The same `events` (and event ids) are resent on each attempt.
    async fn export(&self, events: &[McpEvent], catalogs: &[CatalogSnapshot]) -> Outcome {
        let body = {
            let resource = lock(&self.resource);
            serde_json::to_vec(&ExportRequest {
                resource: &resource,
                events,
                catalogs,
            })
        };
        let body = match body {
            Ok(b) => b,
            Err(e) => {
                self.debug(&format!("cannot encode batch, dropped: {e}"));
                return Outcome::Dropped;
            }
        };
        let mut backoff = INITIAL_BACKOFF;
        for attempt in 1..=MAX_ATTEMPTS {
            let res = self
                .http
                .post(&self.config.export_url)
                .bearer_auth(&self.config.token)
                .header(reqwest::header::CONTENT_TYPE, "application/json")
                .header("Connect-Protocol-Version", "1")
                .body(body.clone())
                .send()
                .await;
            let mut server_delay = Duration::ZERO;
            match res {
                Ok(resp) if resp.status().is_success() => {
                    let bytes = resp.bytes().await.unwrap_or_default();
                    let parsed: ExportResponse = serde_json::from_slice(&bytes).unwrap_or_default();
                    if parsed.backoff_ms > 0 {
                        lock(&self.state).not_before = Some(
                            Instant::now() + Duration::from_millis(u64::from(parsed.backoff_ms)),
                        );
                    }
                    self.debug(&format!(
                        "exported {} events, {} catalogs: {}",
                        events.len(),
                        catalogs.len(),
                        String::from_utf8_lossy(&bytes)
                    ));
                    return Outcome::Delivered;
                }
                Ok(resp) => {
                    let status = resp.status();
                    if let Some(d) = retry_after(resp.headers()) {
                        server_delay = d;
                    }
                    let bytes = resp.bytes().await.unwrap_or_default();
                    let err: ConnectError = serde_json::from_slice(&bytes).unwrap_or_default();
                    let code = if err.code.is_empty() {
                        code_from_http(status.as_u16())
                    } else {
                        err.code.as_str()
                    };
                    match code {
                        "unauthenticated" => return Outcome::Unauthenticated,
                        "unavailable" | "resource_exhausted" | "deadline_exceeded" | "aborted" => {
                            self.debug(&format!(
                                "export attempt {attempt} failed ({code}): {}",
                                err.message
                            ));
                        }
                        _ => {
                            self.debug(&format!(
                                "export rejected ({code}), {} events dropped: {}",
                                events.len(),
                                err.message
                            ));
                            return Outcome::Dropped;
                        }
                    }
                }
                Err(e) => {
                    self.debug(&format!("export attempt {attempt} failed: {e}"));
                }
            }
            if attempt == MAX_ATTEMPTS {
                break;
            }
            tokio::time::sleep(backoff.max(server_delay)).await;
            backoff = (backoff * 2).min(MAX_BACKOFF);
        }
        self.debug(&format!(
            "giving up after {MAX_ATTEMPTS} attempts, {} events dropped",
            events.len()
        ));
        Outcome::Dropped
    }
}

fn code_from_http(status: u16) -> &'static str {
    match status {
        400 => "invalid_argument",
        401 => "unauthenticated",
        403 => "permission_denied",
        404 => "unimplemented",
        408 | 504 => "deadline_exceeded",
        429 => "resource_exhausted",
        502 | 503 => "unavailable",
        s if s >= 500 => "unavailable",
        _ => "unknown",
    }
}

fn retry_after(headers: &reqwest::header::HeaderMap) -> Option<Duration> {
    let v = headers.get(reqwest::header::RETRY_AFTER)?.to_str().ok()?;
    let secs: u64 = v.trim().parse().ok()?;
    Some(Duration::from_secs(secs.min(300)))
}

async fn run_worker(weak: Weak<Inner>, mut commands: mpsc::UnboundedReceiver<Command>) {
    loop {
        let Some(inner) = weak.upgrade() else { return };
        let interval = inner.config.flush_interval;
        tokio::select! {
            _ = tokio::time::sleep(interval) => inner.send_all().await,
            _ = inner.wake.notified() => inner.send_all().await,
            cmd = commands.recv() => match cmd {
                Some(Command::Flush(done)) => {
                    inner.send_all().await;
                    let _ = done.send(());
                }
                Some(Command::Shutdown(done)) => {
                    inner.send_all().await;
                    let _ = done.send(());
                    return;
                }
                None => return,
            },
        }
        if inner.stopped.load(Ordering::Relaxed) {
            return;
        }
    }
}

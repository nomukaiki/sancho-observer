//! Instrumentation for servers built with [`rmcp`].
//!
//! [`Instrumented`] is itself a [`ServerHandler`]: it forwards every method to the wrapped
//! handler and records one event per request. Being a `ServerHandler` (not only a
//! `Service`) lets it run on every rmcp transport, including `StreamableHttpService`.

#![allow(deprecated)] // `subscribe` / `unsubscribe` are legacy but still forwarded.

use std::borrow::Cow;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Instant;

use rmcp::model::{
    CallToolRequestParams, CallToolResponse, CancelTaskParams, CancelledNotificationParam,
    CompleteRequestParams, CompleteResult, CustomNotification, CustomRequest, CustomResult,
    DiscoverResult, ErrorData, GetPromptRequestParams, GetPromptResponse, GetSkillRequestParams,
    GetSkillResult, GetTaskParams, GetTaskResult, InitializeRequestParams, InitializeResult,
    ListPromptsResult, ListResourceTemplatesResult, ListResourcesResult, ListSkillsResult,
    ListToolsResult, NumberOrString, PaginatedRequestParams, ProgressNotificationParam,
    ProtocolVersion, ReadResourceDirectoryRequestParams, ReadResourceDirectoryResult,
    ReadResourceRequestParams, ReadResourceResponse, ServerConfig, SetLevelRequestParams,
    SubscribeRequestParams, SubscriptionFilter, Tool, UnsubscribeRequestParams, UpdateTaskParams,
};
use rmcp::service::{NotificationContext, RequestContext, RoleServer, SubscriptionContext};
use rmcp::ServerHandler;
use serde::Serialize;
use serde_json::Value;

use crate::client::Client;
use crate::config::Options;
use crate::util::{
    clamp_u32, json_len, new_span_id, new_trace_id, new_uuid, now_unix_nano, parse_traceparent,
    payload_json, prompts_from_list, resources_from_list, tools_from_list, truncate_utf8,
    MAX_ERROR_MESSAGE_BYTES,
};
use crate::wire::{CallStatus, ClientInfo, McpEvent, Payload, Transport};

/// Wraps an rmcp server so every request is recorded with `options` (or the `SANCHO_*`
/// environment). Equivalent to `Client::new(options).instrument(server)`.
///
/// ```no_run
/// # use rmcp::{ServerHandler, ServiceExt};
/// # #[derive(Clone)] struct MyServer;
/// # impl ServerHandler for MyServer {}
/// # async fn run() -> Result<(), Box<dyn std::error::Error>> {
/// let server = sancho_observer::instrument(MyServer, Default::default());
/// let sancho = server.client().clone();
/// server.serve(rmcp::transport::stdio()).await?.waiting().await?;
/// sancho.shutdown().await;
/// # Ok(()) }
/// ```
pub fn instrument<S: ServerHandler>(server: S, options: Options) -> Instrumented<S> {
    Client::new(options).instrument(server)
}

impl Client {
    /// Wraps an rmcp [`ServerHandler`]. Use one `Client` for all sessions of a streamable
    /// HTTP server:
    /// `StreamableHttpService::new(move || Ok(sancho.instrument(MyServer::new())), ...)`.
    pub fn instrument<S: ServerHandler>(&self, server: S) -> Instrumented<S> {
        if self.is_enabled() {
            let info = server.get_info();
            self.set_server_info_default(&info.server_info.name, &info.server_info.version);
        }
        Instrumented {
            inner: Arc::new(server),
            client: self.clone(),
            connection_key: new_uuid(),
            discovery_started: Arc::new(AtomicBool::new(false)),
        }
    }
}

/// An rmcp server that records one Sancho event per request. Serve it exactly like the
/// server it wraps.
pub struct Instrumented<S> {
    inner: Arc<S>,
    client: Client,
    /// Session key for connections without `Mcp-Session-Id` (stdio: one per process).
    connection_key: String,
    discovery_started: Arc<AtomicBool>,
}

impl<S> Instrumented<S> {
    /// The client events are sent with; call [`Client::shutdown`] when the server stops.
    pub fn client(&self) -> &Client {
        &self.client
    }

    /// The wrapped server.
    pub fn inner(&self) -> &S {
        &self.inner
    }
}

impl<S> Clone for Instrumented<S> {
    fn clone(&self) -> Self {
        Instrumented {
            inner: Arc::clone(&self.inner),
            client: self.client.clone(),
            connection_key: self.connection_key.clone(),
            discovery_started: Arc::clone(&self.discovery_started),
        }
    }
}

impl<S> std::fmt::Debug for Instrumented<S> {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Instrumented")
            .field("client", &self.client)
            .finish_non_exhaustive()
    }
}

/// What is known about a request before the handler runs.
struct Pending {
    start_nano: u64,
    started: Instant,
    method: String,
    target: String,
    request_id: String,
    id_len: usize,
    request_bytes: usize,
    client: Option<ClientInfo>,
    protocol_version: String,
    transport: Transport,
    session_key: String,
    user_agent: String,
    trace_id: String,
    span_id: String,
    parent_span_id: String,
    arguments: Option<Value>,
    capture: bool,
}

/// How a handler's result maps to an event.
trait Observe {
    fn status(&self) -> CallStatus {
        CallStatus::Ok
    }
    /// Serialized size of the `result` member.
    fn result_len(&self) -> usize;
    fn result_value(&self) -> Option<Value>;
}

macro_rules! observe_serialize {
    ($($t:ty),* $(,)?) => {$(
        impl Observe for $t {
            fn result_len(&self) -> usize {
                json_len(self)
            }
            fn result_value(&self) -> Option<Value> {
                serde_json::to_value(self).ok()
            }
        }
    )*};
}

observe_serialize!(
    InitializeResult,
    DiscoverResult,
    CompleteResult,
    ListPromptsResult,
    ListResourcesResult,
    ListResourceTemplatesResult,
    ListToolsResult,
    GetTaskResult,
    ListSkillsResult,
    GetSkillResult,
    CustomResult,
);

impl Observe for () {
    fn result_len(&self) -> usize {
        2 // {}
    }
    fn result_value(&self) -> Option<Value> {
        None
    }
}

impl Observe for CallToolResponse {
    fn status(&self) -> CallStatus {
        match self {
            CallToolResponse::Complete(r) if r.is_error == Some(true) => CallStatus::ToolError,
            CallToolResponse::InputRequired(_) => CallStatus::InputRequired,
            _ => CallStatus::Ok,
        }
    }
    fn result_len(&self) -> usize {
        match self {
            CallToolResponse::Complete(r) => json_len(r),
            CallToolResponse::InputRequired(r) => json_len(r),
            CallToolResponse::Task(r) => json_len(r),
            _ => 0,
        }
    }
    fn result_value(&self) -> Option<Value> {
        match self {
            CallToolResponse::Complete(r) => serde_json::to_value(r).ok(),
            CallToolResponse::InputRequired(r) => serde_json::to_value(r).ok(),
            CallToolResponse::Task(r) => serde_json::to_value(r).ok(),
            _ => None,
        }
    }
}

macro_rules! observe_mrtr {
    ($($t:ident),*) => {$(
        impl Observe for $t {
            fn status(&self) -> CallStatus {
                match self {
                    $t::InputRequired(_) => CallStatus::InputRequired,
                    _ => CallStatus::Ok,
                }
            }
            fn result_len(&self) -> usize {
                match self {
                    $t::Complete(r) => json_len(r),
                    $t::InputRequired(r) => json_len(r),
                    _ => 0,
                }
            }
            fn result_value(&self) -> Option<Value> {
                match self {
                    $t::Complete(r) => serde_json::to_value(r).ok(),
                    $t::InputRequired(r) => serde_json::to_value(r).ok(),
                    _ => None,
                }
            }
        }
    )*};
}

observe_mrtr!(GetPromptResponse, ReadResourceResponse);

fn id_string(id: &NumberOrString) -> String {
    match id {
        NumberOrString::Number(n) => n.to_string(),
        NumberOrString::String(s) => s.to_string(),
    }
}

fn client_info(name: &str, version: &str, title: Option<&str>) -> ClientInfo {
    ClientInfo {
        name: name.to_owned(),
        version: version.to_owned(),
        title: title.unwrap_or_default().to_owned(),
    }
}

/// Arguments for the payload: `params.arguments` for `tools/call`, else `params`
/// without `_meta`.
fn arguments_value<P: Serialize>(params: &P, tool_call: bool) -> Option<Value> {
    let v = serde_json::to_value(params).ok()?;
    match v {
        Value::Object(mut map) if tool_call => map.remove("arguments"),
        Value::Object(mut map) => {
            map.remove("_meta");
            (!map.is_empty()).then_some(Value::Object(map))
        }
        Value::Null => None,
        other => Some(other),
    }
}

impl<S: ServerHandler> Instrumented<S> {
    fn begin<P: Serialize>(
        &self,
        method: &str,
        target: String,
        params: Option<&P>,
        tool_call: bool,
        context: &RequestContext<RoleServer>,
    ) -> Pending {
        let start_nano = now_unix_nano();
        let started = Instant::now();
        let capture = self.client.captures_payloads();

        let parts = context.extensions.get::<http::request::Parts>();
        let transport =
            self.client
                .config()
                .and_then(|c| c.transport)
                .unwrap_or(if parts.is_some() {
                    Transport::StreamableHttp
                } else {
                    Transport::Stdio
                });
        let session_key = match parts {
            Some(p) => p
                .headers
                .get("mcp-session-id")
                .and_then(|v| v.to_str().ok())
                .unwrap_or_default()
                .to_owned(),
            None => self.connection_key.clone(),
        };
        // Lets the collector identify the client when the request does not (stateless HTTP,
        // where only `initialize` carries clientInfo).
        let user_agent = parts
            .and_then(|p| p.headers.get(http::header::USER_AGENT))
            .and_then(|v| v.to_str().ok())
            .map(|v| {
                let mut ua = v.trim().to_owned();
                truncate_utf8(&mut ua, MAX_USER_AGENT_BYTES);
                ua
            })
            .unwrap_or_default();

        let traceparent = context
            .meta
            .get("traceparent")
            .and_then(Value::as_str)
            .and_then(parse_traceparent);
        let (trace_id, parent_span_id) =
            traceparent.unwrap_or_else(|| (new_trace_id(), String::new()));

        // {"jsonrpc":"2.0","id":ID,"method":"M","params":P} (+ the `_meta` rmcp lifted out).
        let id_len = json_len(&context.id);
        let mut request_bytes = 35 + id_len + method.len();
        if let Some(p) = params {
            request_bytes += 10 + json_len(p);
        }
        if !context.meta.is_empty() {
            request_bytes += 9 + json_len(&context.meta);
        }

        Pending {
            start_nano,
            started,
            method: method.to_owned(),
            target,
            request_id: id_string(&context.id),
            id_len,
            request_bytes,
            client: context
                .client_info()
                .map(|i| client_info(&i.name, &i.version, i.title.as_deref())),
            protocol_version: context
                .protocol_version()
                .map(|v| v.to_string())
                .unwrap_or_default(),
            transport,
            session_key,
            user_agent,
            trace_id,
            span_id: new_span_id(),
            parent_span_id,
            arguments: if capture {
                params.and_then(|p| arguments_value(p, tool_call))
            } else {
                None
            },
            capture,
        }
    }

    fn finish<T: Observe>(&self, p: Pending, result: &Result<T, ErrorData>, cancelled: bool) {
        let duration_us = u64::try_from(p.started.elapsed().as_micros()).unwrap_or(u64::MAX);
        let mut error_code = None;
        let mut error_message = String::new();
        let mut result_value = None;

        let (status, response_bytes) = match result {
            Ok(res) => {
                let status = match res.status() {
                    CallStatus::Ok if cancelled => CallStatus::Cancelled,
                    s => s,
                };
                if p.capture || status == CallStatus::ToolError {
                    result_value = res.result_value();
                }
                if status == CallStatus::ToolError {
                    error_message = result_value
                        .as_ref()
                        .and_then(|v| v.get("content"))
                        .and_then(Value::as_array)
                        .into_iter()
                        .flatten()
                        .find_map(|c| c.get("text").and_then(Value::as_str))
                        .unwrap_or_default()
                        .to_owned();
                    if !p.capture {
                        result_value = None;
                    }
                }
                // {"jsonrpc":"2.0","id":ID,"result":R}
                (status, 33 + p.id_len + res.result_len())
            }
            Err(e) => {
                error_code = Some(e.code.0);
                error_message = e.message.to_string();
                if p.capture {
                    result_value = e.data.clone();
                }
                let status = if cancelled {
                    CallStatus::Cancelled
                } else {
                    CallStatus::ProtocolError
                };
                // {"jsonrpc":"2.0","id":ID,"error":E}
                (status, 32 + p.id_len + json_len(e))
            }
        };
        truncate_utf8(&mut error_message, MAX_ERROR_MESSAGE_BYTES);

        let payload = if p.capture {
            let (arguments_json, t1) = match p.arguments {
                Some(v) => payload_json(v),
                None => (String::new(), false),
            };
            let (result_json, t2) = match result_value {
                Some(Value::Null) | None => (String::new(), false),
                Some(v) => payload_json(v),
            };
            Some(Payload {
                arguments_json,
                result_json,
                truncated: t1 || t2,
            })
        } else {
            None
        };

        self.client.record(McpEvent {
            event_id: new_uuid(),
            start_time_unix_nano: p.start_nano,
            duration_us,
            method: p.method,
            target: p.target,
            status,
            error_code,
            error_message,
            client: p.client,
            protocol_version: p.protocol_version,
            transport: p.transport,
            trace_id: p.trace_id,
            span_id: p.span_id,
            parent_span_id: p.parent_span_id,
            session_key: p.session_key,
            jsonrpc_request_id: p.request_id,
            request_bytes: clamp_u32(p.request_bytes),
            response_bytes: clamp_u32(response_bytes),
            attributes: Default::default(),
            payload,
            user_agent: p.user_agent,
        });
    }

    /// Lists the server's tools, prompts and resources in the background on the first
    /// request, so a catalog snapshot goes out at start-up rather than when (or if) a
    /// client lists them.
    fn start_discovery(&self, context: &RequestContext<RoleServer>) {
        // Cheap per-connection check first, then once per client.
        if self.discovery_started.swap(true, Ordering::Relaxed) || !self.client.claim_discovery() {
            return;
        }
        let Ok(handle) = tokio::runtime::Handle::try_current() else {
            return;
        };
        let caps = self.inner.get_info().capabilities;
        let server = Arc::clone(&self.inner);
        let client = self.client.clone();
        let base = context.clone();
        let ctx = move |n: &str| {
            let mut c = base.clone();
            c.id = NumberOrString::String(format!("sancho-catalog-{n}").into());
            c.ct = Default::default();
            c
        };
        handle.spawn(async move {
            if caps.tools.is_some() {
                if let Ok(r) = server.list_tools(None, ctx("tools")).await {
                    observe_list(&client, ListKind::Tools, &r);
                }
            }
            if caps.prompts.is_some() {
                if let Ok(r) = server.list_prompts(None, ctx("prompts")).await {
                    observe_list(&client, ListKind::Prompts, &r);
                }
            }
            if caps.resources.is_some() {
                if let Ok(r) = server.list_resources(None, ctx("resources")).await {
                    observe_list(&client, ListKind::Resources, &r);
                }
                if let Ok(r) = server.list_resource_templates(None, ctx("templates")).await {
                    observe_list(&client, ListKind::Templates, &r);
                }
            }
        });
    }
}

#[derive(Clone, Copy)]
enum ListKind {
    Tools,
    Prompts,
    Resources,
    Templates,
}

/// Updates the catalog from a complete (single-page) listing.
fn observe_list<T: Serialize>(client: &Client, kind: ListKind, result: &T) {
    let Ok(v) = serde_json::to_value(result) else {
        return;
    };
    if v.get("nextCursor").is_some_and(|c| !c.is_null()) {
        return;
    }
    match kind {
        ListKind::Tools => client.set_catalog_tools(tools_from_list(&v)),
        ListKind::Prompts => client.set_catalog_prompts(prompts_from_list(&v)),
        ListKind::Resources => client.set_catalog_resources(resources_from_list(&v, false), false),
        ListKind::Templates => client.set_catalog_resources(resources_from_list(&v, true), true),
    }
}

fn first_page(params: &Option<PaginatedRequestParams>) -> bool {
    params.as_ref().is_none_or(|p| p.cursor.is_none())
}

/// Runs `$call` (which consumes `$params` and `$ctx`) and records it as `$method`.
macro_rules! observed {
    ($self:ident, $method:expr, $target:expr, $params:expr, $tool_call:expr, $ctx:ident, $call:expr) => {{
        if !$self.client.is_enabled() {
            $call.await
        } else {
            $self.start_discovery(&$ctx);
            let pending = $self.begin($method, $target, $params, $tool_call, &$ctx);
            let ct = $ctx.ct.clone();
            let result = $call.await;
            $self.finish(pending, &result, ct.is_cancelled());
            result
        }
    }};
}

/// Same, for list methods: a complete first page also updates the catalog.
macro_rules! observed_list {
    ($self:ident, $method:expr, $kind:expr, $request:ident, $ctx:ident, $call:ident) => {{
        let first = first_page(&$request);
        let result = observed!(
            $self,
            $method,
            String::new(),
            $request.as_ref(),
            false,
            $ctx,
            $self.inner.$call($request, $ctx)
        );
        if first && $self.client.is_enabled() {
            if let Ok(r) = &result {
                observe_list(&$self.client, $kind, r);
            }
        }
        result
    }};
}

/// Longest User-Agent sent to the collector.
const MAX_USER_AGENT_BYTES: usize = 256;

const NO_PARAMS: Option<&()> = None;

impl<S: ServerHandler> ServerHandler for Instrumented<S> {
    async fn ping(&self, context: RequestContext<RoleServer>) -> Result<(), ErrorData> {
        observed!(
            self,
            "ping",
            String::new(),
            NO_PARAMS,
            false,
            context,
            self.inner.ping(context)
        )
    }

    async fn initialize(
        &self,
        request: InitializeRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<InitializeResult, ErrorData> {
        if !self.client.is_enabled() {
            return self.inner.initialize(request, context).await;
        }
        let mut pending = self.begin("initialize", String::new(), Some(&request), false, &context);
        let info = &request.client_info;
        pending.client = Some(client_info(
            &info.name,
            &info.version,
            info.title.as_deref(),
        ));
        pending.protocol_version = request.protocol_version.to_string();
        let ct = context.ct.clone();
        let result = self.inner.initialize(request, context).await;
        self.finish(pending, &result, ct.is_cancelled());
        result
    }

    fn negotiate_initialize(
        &self,
        request: &InitializeRequestParams,
    ) -> Result<InitializeResult, ErrorData> {
        self.inner.negotiate_initialize(request)
    }

    fn supported_protocol_versions(&self) -> Cow<'static, [ProtocolVersion]> {
        self.inner.supported_protocol_versions()
    }

    async fn discover(
        &self,
        context: RequestContext<RoleServer>,
    ) -> Result<DiscoverResult, ErrorData> {
        observed!(
            self,
            "server/discover",
            String::new(),
            NO_PARAMS,
            false,
            context,
            self.inner.discover(context)
        )
    }

    async fn complete(
        &self,
        request: CompleteRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<CompleteResult, ErrorData> {
        observed!(
            self,
            "completion/complete",
            String::new(),
            Some(&request),
            false,
            context,
            self.inner.complete(request, context)
        )
    }

    async fn set_level(
        &self,
        request: SetLevelRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<(), ErrorData> {
        observed!(
            self,
            "logging/setLevel",
            String::new(),
            Some(&request),
            false,
            context,
            self.inner.set_level(request, context)
        )
    }

    async fn get_prompt(
        &self,
        request: GetPromptRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<GetPromptResponse, ErrorData> {
        observed!(
            self,
            "prompts/get",
            request.name.clone(),
            Some(&request),
            false,
            context,
            self.inner.get_prompt(request, context)
        )
    }

    async fn list_prompts(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> Result<ListPromptsResult, ErrorData> {
        observed_list!(
            self,
            "prompts/list",
            ListKind::Prompts,
            request,
            context,
            list_prompts
        )
    }

    async fn list_resources(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> Result<ListResourcesResult, ErrorData> {
        observed_list!(
            self,
            "resources/list",
            ListKind::Resources,
            request,
            context,
            list_resources
        )
    }

    async fn list_resource_templates(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> Result<ListResourceTemplatesResult, ErrorData> {
        observed_list!(
            self,
            "resources/templates/list",
            ListKind::Templates,
            request,
            context,
            list_resource_templates
        )
    }

    async fn read_resource(
        &self,
        request: ReadResourceRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<ReadResourceResponse, ErrorData> {
        observed!(
            self,
            "resources/read",
            request.uri.clone(),
            Some(&request),
            false,
            context,
            self.inner.read_resource(request, context)
        )
    }

    fn accepted_subscription_filter(
        &self,
        requested: &SubscriptionFilter,
    ) -> Option<SubscriptionFilter> {
        self.inner.accepted_subscription_filter(requested)
    }

    /// Long-lived stream: forwarded without an event.
    async fn listen(&self, context: SubscriptionContext) -> Result<(), ErrorData> {
        self.inner.listen(context).await
    }

    async fn subscribe(
        &self,
        request: SubscribeRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<(), ErrorData> {
        observed!(
            self,
            "resources/subscribe",
            request.uri.clone(),
            Some(&request),
            false,
            context,
            self.inner.subscribe(request, context)
        )
    }

    async fn unsubscribe(
        &self,
        request: UnsubscribeRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<(), ErrorData> {
        observed!(
            self,
            "resources/unsubscribe",
            request.uri.clone(),
            Some(&request),
            false,
            context,
            self.inner.unsubscribe(request, context)
        )
    }

    async fn call_tool(
        &self,
        request: CallToolRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<CallToolResponse, ErrorData> {
        observed!(
            self,
            "tools/call",
            request.name.to_string(),
            Some(&request),
            true,
            context,
            self.inner.call_tool(request, context)
        )
    }

    async fn list_tools(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> Result<ListToolsResult, ErrorData> {
        observed_list!(
            self,
            "tools/list",
            ListKind::Tools,
            request,
            context,
            list_tools
        )
    }

    fn get_tool(&self, name: &str) -> Option<Tool> {
        self.inner.get_tool(name)
    }

    async fn on_custom_request(
        &self,
        request: CustomRequest,
        context: RequestContext<RoleServer>,
    ) -> Result<CustomResult, ErrorData> {
        let method = request.method.clone();
        observed!(
            self,
            &method,
            String::new(),
            request.params.as_ref(),
            false,
            context,
            self.inner.on_custom_request(request, context)
        )
    }

    async fn on_cancelled(
        &self,
        notification: CancelledNotificationParam,
        context: NotificationContext<RoleServer>,
    ) {
        self.inner.on_cancelled(notification, context).await
    }

    async fn on_progress(
        &self,
        notification: ProgressNotificationParam,
        context: NotificationContext<RoleServer>,
    ) {
        self.inner.on_progress(notification, context).await
    }

    async fn on_initialized(&self, context: NotificationContext<RoleServer>) {
        self.inner.on_initialized(context).await
    }

    async fn on_roots_list_changed(&self, context: NotificationContext<RoleServer>) {
        self.inner.on_roots_list_changed(context).await
    }

    async fn on_custom_notification(
        &self,
        notification: CustomNotification,
        context: NotificationContext<RoleServer>,
    ) {
        self.inner
            .on_custom_notification(notification, context)
            .await
    }

    fn get_info(&self) -> ServerConfig {
        self.inner.get_info()
    }

    async fn get_task(
        &self,
        request: GetTaskParams,
        context: RequestContext<RoleServer>,
    ) -> Result<GetTaskResult, ErrorData> {
        observed!(
            self,
            "tasks/get",
            String::new(),
            Some(&request),
            false,
            context,
            self.inner.get_task(request, context)
        )
    }

    async fn update_task(
        &self,
        request: UpdateTaskParams,
        context: RequestContext<RoleServer>,
    ) -> Result<(), ErrorData> {
        observed!(
            self,
            "tasks/update",
            String::new(),
            Some(&request),
            false,
            context,
            self.inner.update_task(request, context)
        )
    }

    async fn cancel_task(
        &self,
        request: CancelTaskParams,
        context: RequestContext<RoleServer>,
    ) -> Result<(), ErrorData> {
        observed!(
            self,
            "tasks/cancel",
            String::new(),
            Some(&request),
            false,
            context,
            self.inner.cancel_task(request, context)
        )
    }

    async fn list_skills(
        &self,
        request: Option<PaginatedRequestParams>,
        context: RequestContext<RoleServer>,
    ) -> Result<ListSkillsResult, ErrorData> {
        observed!(
            self,
            "skills/list",
            String::new(),
            request.as_ref(),
            false,
            context,
            self.inner.list_skills(request, context)
        )
    }

    async fn get_skill(
        &self,
        request: GetSkillRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<GetSkillResult, ErrorData> {
        observed!(
            self,
            "skills/get",
            request.uri.clone(),
            Some(&request),
            false,
            context,
            self.inner.get_skill(request, context)
        )
    }

    async fn read_resource_directory(
        &self,
        request: ReadResourceDirectoryRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<ReadResourceDirectoryResult, ErrorData> {
        observed!(
            self,
            "resources/directory/read",
            request.uri.clone(),
            Some(&request),
            false,
            context,
            self.inner.read_resource_directory(request, context)
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use rmcp::model::{CallToolResult, ContentBlock, InputRequiredResult};

    #[test]
    fn status_mapping() {
        let ok: CallToolResponse = CallToolResult::success(vec![ContentBlock::text("x")]).into();
        assert_eq!(ok.status(), CallStatus::Ok);
        let tool_error: CallToolResponse =
            CallToolResult::error(vec![ContentBlock::text("x")]).into();
        assert_eq!(tool_error.status(), CallStatus::ToolError);
        let input: CallToolResponse = InputRequiredResult::new(None, Some("state".into())).into();
        assert_eq!(input.status(), CallStatus::InputRequired);
        let prompt: GetPromptResponse = InputRequiredResult::new(None, None).into();
        assert_eq!(prompt.status(), CallStatus::InputRequired);
        assert!(input.result_len() > 0);
    }

    #[test]
    fn tool_call_arguments_only() {
        let params = CallToolRequestParams::new("t").with_arguments(
            serde_json::json!({"q": 1})
                .as_object()
                .cloned()
                .unwrap_or_default(),
        );
        assert_eq!(
            arguments_value(&params, true),
            Some(serde_json::json!({"q": 1}))
        );
        assert_eq!(arguments_value(&(), false), None);
    }
}

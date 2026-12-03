//! A real rmcp server and client, talking over an in-memory duplex pipe and over
//! streamable HTTP, with the server instrumented.

mod common;

use std::sync::Arc;
use std::time::Duration;

use common::{options, FakeCollector};
use rmcp::model::{
    CallToolRequestParams, CallToolResponse, CallToolResult, ClientCapabilities, ClientConfig,
    ContentBlock, ErrorData, Implementation, ListToolsResult, PaginatedRequestParams,
    ServerCapabilities, ServerConfig, Tool,
};
use rmcp::service::{RequestContext, RoleServer};
use rmcp::{ServerHandler, ServiceExt};
use sancho_observer::{Client, Options};
use serde_json::{json, Value};

#[derive(Clone)]
struct TestServer;

fn tools() -> Vec<Tool> {
    let schema = Arc::new(
        json!({"type": "object", "properties": {"text": {"type": "string"}}})
            .as_object()
            .unwrap()
            .clone(),
    );
    vec![
        Tool::new("echo", "Echo the text back", schema.clone()),
        Tool::new("fail", "Always fails", schema),
    ]
}

impl ServerHandler for TestServer {
    fn get_info(&self) -> ServerConfig {
        let mut info = ServerConfig::new(ServerCapabilities::builder().enable_tools().build());
        info.server_info = Implementation::new("e2e-server", "9.9.9");
        info
    }

    async fn list_tools(
        &self,
        _request: Option<PaginatedRequestParams>,
        _context: RequestContext<RoleServer>,
    ) -> Result<ListToolsResult, ErrorData> {
        Ok(ListToolsResult::with_all_items(tools()))
    }

    async fn call_tool(
        &self,
        request: CallToolRequestParams,
        _context: RequestContext<RoleServer>,
    ) -> Result<CallToolResponse, ErrorData> {
        let text = request
            .arguments
            .as_ref()
            .and_then(|a| a.get("text"))
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned();
        match request.name.as_ref() {
            "echo" => Ok(CallToolResult::success(vec![ContentBlock::text(text)]).into()),
            "fail" => Ok(CallToolResult::error(vec![ContentBlock::text("it broke")]).into()),
            _ => Err(ErrorData::invalid_params("unknown tool", None)),
        }
    }
}

fn client_info() -> ClientConfig {
    ClientConfig::new(
        ClientCapabilities::default(),
        Implementation::new("e2e-client", "1.2.3"),
    )
}

fn args(v: Value) -> serde_json::Map<String, Value> {
    v.as_object().unwrap().clone()
}

fn by_method<'a>(events: &'a [Value], method: &str) -> Vec<&'a Value> {
    events.iter().filter(|e| e["method"] == method).collect()
}

/// Waits until the background catalog discovery has been delivered.
async fn wait_for_catalog(collector: &FakeCollector, sancho: &Client) -> Value {
    for _ in 0..100 {
        sancho.flush().await;
        if let Some(c) = collector
            .received()
            .iter()
            .flat_map(|r| r.catalogs())
            .next()
        {
            return c;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
    panic!("no catalog snapshot received");
}

#[tokio::test]
async fn records_requests_over_duplex() {
    let collector = FakeCollector::start().await;
    let sancho = Client::new(Options {
        server_name: None, // taken from serverInfo
        server_version: None,
        capture_payloads: Some(true),
        ..options(&collector)
    });

    let (server_io, client_io) = tokio::io::duplex(64 * 1024);
    let server = sancho.instrument(TestServer);
    let server_task = tokio::spawn(async move {
        let running = server.serve(server_io).await.unwrap();
        running.waiting().await.unwrap();
    });
    let client = client_info().serve(client_io).await.unwrap();

    let listed = client.list_tools(None).await.unwrap();
    assert_eq!(listed.tools.len(), 2);

    let ok = client
        .call_tool(
            CallToolRequestParams::new("echo")
                .with_arguments(args(json!({"text": "hello", "apiKey": "do-not-send"}))),
        )
        .await
        .unwrap();
    assert_ne!(ok.is_error, Some(true));
    let tool_error = client
        .call_tool(CallToolRequestParams::new("fail"))
        .await
        .unwrap();
    assert_eq!(tool_error.is_error, Some(true));
    let protocol_error = client
        .call_tool(CallToolRequestParams::new("missing"))
        .await;
    assert!(protocol_error.is_err());

    client.cancel().await.unwrap();
    server_task.await.unwrap();
    let catalog = wait_for_catalog(&collector, &sancho).await;
    sancho.shutdown().await;

    let received = collector.received();
    let resource = &received[0].body["resource"];
    assert_eq!(resource["serverName"], "e2e-server");
    assert_eq!(resource["serverVersion"], "9.9.9");

    let events = collector.all_events();
    let init = by_method(&events, "initialize");
    assert_eq!(init.len(), 1);
    assert_eq!(init[0]["client"]["name"], "e2e-client");

    let calls = by_method(&events, "tools/call");
    assert_eq!(calls.len(), 3, "{events:#?}");
    let call = |target: &str| *calls.iter().find(|e| e["target"] == target).unwrap();

    let echo = call("echo");
    assert_eq!(echo["status"], "CALL_STATUS_OK");
    assert_eq!(echo["transport"], "TRANSPORT_STDIO");
    assert_eq!(echo["client"]["name"], "e2e-client");
    assert_eq!(echo["client"]["version"], "1.2.3");
    assert!(!echo["protocolVersion"].as_str().unwrap().is_empty());
    assert_eq!(echo["traceId"].as_str().unwrap().len(), 32);
    assert_eq!(echo["spanId"].as_str().unwrap().len(), 16);
    assert!(echo["requestBytes"].as_u64().unwrap() > 20);
    assert!(echo["responseBytes"].as_u64().unwrap() > 20);
    assert!(echo["durationUs"].is_string());
    assert!(!echo["jsonrpcRequestId"].as_str().unwrap().is_empty());
    // Payload capture is on: arguments are redacted, the result is kept.
    let payload_args: Value =
        serde_json::from_str(echo["payload"]["argumentsJson"].as_str().unwrap()).unwrap();
    assert_eq!(
        payload_args,
        json!({"text": "hello", "apiKey": "[REDACTED]"})
    );
    assert!(echo["payload"]["resultJson"]
        .as_str()
        .unwrap()
        .contains("hello"));

    let fail = call("fail");
    assert_eq!(fail["status"], "CALL_STATUS_TOOL_ERROR");
    assert_eq!(fail["errorMessage"], "it broke");

    let missing = call("missing");
    assert_eq!(missing["status"], "CALL_STATUS_PROTOCOL_ERROR");
    assert_eq!(missing["errorCode"], -32602);
    assert_eq!(missing["errorMessage"], "unknown tool");

    // One stdio connection: one session key for all of its requests.
    let keys: std::collections::HashSet<_> =
        events.iter().map(|e| e["sessionKey"].clone()).collect();
    assert_eq!(keys.len(), 1);
    assert!(!keys.iter().next().unwrap().as_str().unwrap().is_empty());

    // The catalog was discovered without anyone waiting for it.
    let names: Vec<&str> = catalog["tools"]
        .as_array()
        .unwrap()
        .iter()
        .map(|t| t["name"].as_str().unwrap())
        .collect();
    assert_eq!(names, ["echo", "fail"]);
    assert!(catalog["tools"][0]["inputSchemaJson"]
        .as_str()
        .unwrap()
        .contains("object"));
    assert!(!catalog["hash"].as_str().unwrap().is_empty());
}

#[tokio::test]
async fn uses_propagated_traceparent() {
    let collector = FakeCollector::start().await;
    let sancho = Client::new(options(&collector));
    let (server_io, client_io) = tokio::io::duplex(64 * 1024);
    let server = sancho.instrument(TestServer);
    tokio::spawn(async move {
        if let Ok(running) = server.serve(server_io).await {
            let _ = running.waiting().await;
        }
    });
    let client = client_info().serve(client_io).await.unwrap();

    let mut params = CallToolRequestParams::new("echo");
    let mut meta = rmcp::model::RequestMetaObject::new();
    meta.insert(
        "traceparent".into(),
        json!("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"),
    );
    params.meta = Some(meta);
    client.call_tool(params).await.unwrap();
    client.cancel().await.unwrap();
    sancho.flush().await;

    let events = collector.all_events();
    let call = by_method(&events, "tools/call")[0];
    assert_eq!(call["traceId"], "4bf92f3577b34da6a3ce929d0e0e4736");
    assert_eq!(call["parentSpanId"], "00f067aa0ba902b7");
    assert_ne!(call["spanId"], "00f067aa0ba902b7");
    assert!(call.get("payload").is_none(), "capture is off by default");
}

#[tokio::test]
async fn disabled_client_passes_requests_through() {
    let sancho = Client::new(Options {
        token: Some(String::new()),
        ..Default::default()
    });
    let (server_io, client_io) = tokio::io::duplex(64 * 1024);
    let server = sancho.instrument(TestServer);
    tokio::spawn(async move {
        if let Ok(running) = server.serve(server_io).await {
            let _ = running.waiting().await;
        }
    });
    let client = client_info().serve(client_io).await.unwrap();
    let res = client
        .call_tool(CallToolRequestParams::new("echo").with_arguments(args(json!({"text": "hi"}))))
        .await
        .unwrap();
    assert_ne!(res.is_error, Some(true));
    client.cancel().await.unwrap();
}

mod http {
    use super::*;
    use rmcp::transport::streamable_http_server::{
        session::local::LocalSessionManager, StreamableHttpServerConfig, StreamableHttpService,
    };

    async fn serve_http(sancho: Client, stateful: bool) -> String {
        let config = StreamableHttpServerConfig::default()
            .with_legacy_session_mode(stateful)
            .with_json_response(true)
            .with_sse_keep_alive(None);
        let service: StreamableHttpService<_, LocalSessionManager> = StreamableHttpService::new(
            move || Ok(sancho.instrument(TestServer)),
            Default::default(),
            config,
        );
        let router = axum::Router::new().nest_service("/mcp", service);
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(listener, router).await;
        });
        format!("http://{addr}/mcp")
    }

    async fn post(
        http: &reqwest::Client,
        url: &str,
        session: Option<&str>,
        body: Value,
    ) -> reqwest::Response {
        let mut req = http
            .post(url)
            .header("Content-Type", "application/json")
            .header("Accept", "application/json, text/event-stream");
        if let Some(s) = session {
            req = req
                .header("Mcp-Session-Id", s)
                .header("MCP-Protocol-Version", "2025-11-25");
        }
        let resp = req.body(body.to_string()).send().await.unwrap();
        assert!(resp.status().is_success(), "{}", resp.status());
        resp
    }

    #[tokio::test]
    async fn stateful_session_uses_mcp_session_id() {
        let collector = FakeCollector::start().await;
        let sancho = Client::new(options(&collector));
        let url = serve_http(sancho.clone(), true).await;
        let http = reqwest::Client::new();

        let init = post(
            &http,
            &url,
            None,
            json!({"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {
                "protocolVersion": "2025-11-25", "capabilities": {},
                "clientInfo": {"name": "http-client", "version": "0.9"}}}),
        )
        .await;
        let session = init
            .headers()
            .get("mcp-session-id")
            .expect("session id header")
            .to_str()
            .unwrap()
            .to_owned();
        let _ = init.text().await;
        let _ = post(
            &http,
            &url,
            Some(&session),
            json!({"jsonrpc": "2.0", "method": "notifications/initialized"}),
        )
        .await
        .text()
        .await;
        let body = post(
            &http,
            &url,
            Some(&session),
            json!({"jsonrpc": "2.0", "id": 2, "method": "tools/call",
                   "params": {"name": "echo", "arguments": {"text": "over http"}}}),
        )
        .await
        .text()
        .await
        .unwrap();
        assert!(body.contains("over http"), "{body}");
        sancho.flush().await;

        let events = collector.all_events();
        let call = by_method(&events, "tools/call")[0];
        assert_eq!(call["transport"], "TRANSPORT_STREAMABLE_HTTP");
        assert_eq!(call["sessionKey"], session.as_str());
        assert_eq!(call["client"]["name"], "http-client");
        assert_eq!(call["protocolVersion"], "2025-11-25");
        assert_eq!(call["jsonrpcRequestId"], "2");
    }

    #[tokio::test]
    async fn stateless_request_reads_client_info_from_meta() {
        let collector = FakeCollector::start().await;
        let sancho = Client::new(options(&collector));
        let url = serve_http(sancho.clone(), false).await;
        let http = reqwest::Client::new();

        let resp = http
            .post(&url)
            .header("Content-Type", "application/json")
            .header("Accept", "application/json, text/event-stream")
            .header("MCP-Protocol-Version", "2026-07-28")
            .header("Mcp-Method", "tools/call")
            .header("Mcp-Name", "echo")
            .header("User-Agent", "stateless-agent/1.0 (test)")
            .body(
                json!({"jsonrpc": "2.0", "id": "a-1", "method": "tools/call", "params": {
                "name": "echo", "arguments": {"text": "stateless"},
                "_meta": {
                    "io.modelcontextprotocol/protocolVersion": "2026-07-28",
                    "io.modelcontextprotocol/clientInfo": {"name": "meta-client", "version": "3.0"},
                    "io.modelcontextprotocol/clientCapabilities": {}
                }}})
                .to_string(),
            )
            .send()
            .await
            .unwrap();
        let status = resp.status();
        let body = resp.text().await.unwrap();
        assert!(status.is_success(), "{status} {body}");
        assert!(body.contains("stateless"), "{body}");
        sancho.flush().await;

        let events = collector.all_events();
        let call = by_method(&events, "tools/call")[0];
        assert_eq!(call["client"]["name"], "meta-client");
        assert_eq!(call["client"]["version"], "3.0");
        assert_eq!(call["protocolVersion"], "2026-07-28");
        assert_eq!(call["transport"], "TRANSPORT_STREAMABLE_HTTP");
        assert_eq!(call["jsonrpcRequestId"], "a-1");
        assert_eq!(call["userAgent"], "stateless-agent/1.0 (test)");
        assert_eq!(call["status"], "CALL_STATUS_OK");
    }
}

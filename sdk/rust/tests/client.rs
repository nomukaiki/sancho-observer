mod common;

use std::time::Duration;

use common::{options, FakeCollector};
use sancho_observer::{
    CallStatus, Catalog, CatalogTool, Client, ClientInfo, McpEvent, Options, Transport,
};

fn event(method: &str) -> McpEvent {
    McpEvent {
        method: method.into(),
        status: CallStatus::Ok,
        transport: Transport::Stdio,
        ..Default::default()
    }
}

#[tokio::test]
async fn sends_connect_json_body() {
    let collector = FakeCollector::start().await;
    let client = Client::new(options(&collector));
    assert!(client.is_enabled());

    client.record(McpEvent {
        start_time_unix_nano: 1_795_944_255_105_404_000,
        duration_us: 1530,
        method: "tools/call".into(),
        target: "search_issues".into(),
        status: CallStatus::ProtocolError,
        error_code: Some(-32602),
        error_message: "bad params".into(),
        client: Some(ClientInfo {
            name: "claude-code".into(),
            version: "2.3.1".into(),
            title: String::new(),
        }),
        protocol_version: "2026-07-28".into(),
        transport: Transport::StreamableHttp,
        trace_id: "4bf92f3577b34da6a3ce929d0e0e4736".into(),
        span_id: "00f067aa0ba902b7".into(),
        jsonrpc_request_id: "7".into(),
        request_bytes: 412,
        response_bytes: 9811,
        ..Default::default()
    });
    client.flush().await;

    let received = collector.received();
    assert_eq!(received.len(), 1);
    let r = &received[0];
    assert_eq!(r.authorization, "Bearer sancho_test_token");
    assert_eq!(r.content_type, "application/json");

    let resource = &r.body["resource"];
    assert_eq!(resource["sdkName"], "sancho-rust");
    assert_eq!(resource["sdkLanguage"], "rust");
    assert_eq!(resource["sdkVersion"], env!("CARGO_PKG_VERSION"));
    assert_eq!(resource["serverName"], "test-server");
    assert_eq!(resource["serverVersion"], "1.0.0");
    assert_eq!(resource["instanceId"].as_str().unwrap().len(), 36);

    let e = &r.events()[0];
    assert_eq!(e["eventId"].as_str().unwrap().len(), 36);
    // 64-bit integers are strings, enums are names.
    assert_eq!(e["startTimeUnixNano"], "1795944255105404000");
    assert_eq!(e["durationUs"], "1530");
    assert_eq!(e["method"], "tools/call");
    assert_eq!(e["target"], "search_issues");
    assert_eq!(e["status"], "CALL_STATUS_PROTOCOL_ERROR");
    assert_eq!(e["errorCode"], -32602);
    assert_eq!(e["errorMessage"], "bad params");
    assert_eq!(e["client"]["name"], "claude-code");
    assert_eq!(e["client"]["version"], "2.3.1");
    assert_eq!(e["protocolVersion"], "2026-07-28");
    assert_eq!(e["transport"], "TRANSPORT_STREAMABLE_HTTP");
    assert_eq!(e["traceId"], "4bf92f3577b34da6a3ce929d0e0e4736");
    assert_eq!(e["jsonrpcRequestId"], "7");
    assert_eq!(e["requestBytes"], 412);
    assert_eq!(e["responseBytes"], 9811);
    assert!(e.get("payload").is_none());
    client.shutdown().await;
}

#[tokio::test]
async fn flushes_when_batch_is_full() {
    let collector = FakeCollector::start().await;
    let client = Client::new(options(&collector)); // 60 s interval
    for _ in 0..100 {
        client.record(event("ping"));
    }
    // No flush() call: 100 queued events trigger a send on their own.
    collector.wait_for_requests(1, Duration::from_secs(5)).await;
    assert_eq!(collector.received()[0].events().len(), 100);
}

#[tokio::test]
async fn flushes_on_interval() {
    let collector = FakeCollector::start().await;
    let client = Client::new(Options {
        flush_interval: Some(Duration::from_millis(200)),
        ..options(&collector)
    });
    client.record(event("ping"));
    collector.wait_for_requests(1, Duration::from_secs(5)).await;
    assert_eq!(collector.all_events().len(), 1);
}

#[tokio::test]
async fn splits_requests_at_1000_events() {
    let collector = FakeCollector::start().await;
    let client = Client::new(Options {
        max_batch_size: Some(1000),
        ..options(&collector)
    });
    for _ in 0..1500 {
        client.record(event("ping"));
    }
    client.flush().await;
    let sizes: Vec<usize> = collector
        .received()
        .iter()
        .map(|r| r.events().len())
        .collect();
    assert_eq!(sizes.iter().sum::<usize>(), 1500);
    assert!(sizes.iter().all(|&n| n <= 1000), "{sizes:?}");
}

#[tokio::test]
async fn bounded_queue_drops_oldest() {
    let collector = FakeCollector::start().await;
    let client = Client::new(Options {
        max_queue_size: Some(5),
        ..options(&collector)
    });
    for i in 0..10 {
        client.record(McpEvent {
            target: i.to_string(),
            ..event("tools/call")
        });
    }
    client.flush().await;
    let targets: Vec<String> = collector
        .all_events()
        .iter()
        .map(|e| e["target"].as_str().unwrap().to_owned())
        .collect();
    assert_eq!(targets, ["5", "6", "7", "8", "9"]);
}

#[tokio::test]
async fn retries_with_the_same_event_ids() {
    let collector = FakeCollector::start().await;
    collector.respond(503, r#"{"code":"unavailable","message":"try later"}"#);
    collector.respond(
        429,
        r#"{"code":"resource_exhausted","message":"slow down"}"#,
    );
    let client = Client::new(options(&collector));
    client.record(event("tools/call"));
    client.record(event("tools/list"));
    client.flush().await;

    let received = collector.received();
    assert_eq!(received.len(), 3, "two failures then success");
    let ids = received[0].event_ids();
    assert_eq!(ids.len(), 2);
    assert_eq!(received[1].event_ids(), ids);
    assert_eq!(received[2].event_ids(), ids);
}

#[tokio::test]
async fn retries_network_errors() {
    // Reserve a port, then close it so the first attempts fail to connect.
    let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
    let addr = listener.local_addr().unwrap();
    drop(listener);
    let client = Client::new(Options {
        token: Some("t".into()),
        endpoint: Some(format!("http://{addr}")),
        ..Default::default()
    });
    client.record(event("ping"));
    // Gives up after the retries without panicking or blocking the caller forever.
    tokio::time::timeout(Duration::from_secs(60), client.flush())
        .await
        .expect("flush finished");
    assert!(client.is_enabled());
}

#[tokio::test]
async fn unauthenticated_stops_sending() {
    let collector = FakeCollector::start().await;
    collector.respond(
        401,
        r#"{"code":"unauthenticated","message":"unknown token"}"#,
    );
    let client = Client::new(options(&collector));
    client.record(event("ping"));
    client.flush().await;
    assert_eq!(collector.received().len(), 1);
    assert!(!client.is_enabled());

    client.record(event("ping"));
    client.set_catalog(Catalog::default());
    client.flush().await;
    tokio::time::sleep(Duration::from_millis(100)).await;
    assert_eq!(
        collector.received().len(),
        1,
        "nothing sent after unauthenticated"
    );
    client.shutdown().await;
}

#[tokio::test]
async fn invalid_argument_drops_the_batch() {
    let collector = FakeCollector::start().await;
    collector.respond(400, r#"{"code":"invalid_argument","message":"bad"}"#);
    let client = Client::new(options(&collector));
    client.record(event("first"));
    client.flush().await;
    client.record(event("second"));
    client.flush().await;
    let received = collector.received();
    assert_eq!(received.len(), 2);
    assert_eq!(received[1].events().len(), 1);
    assert_eq!(received[1].events()[0]["method"], "second");
}

#[tokio::test]
async fn no_token_is_a_no_op() {
    let collector = FakeCollector::start().await;
    let client = Client::new(Options {
        token: Some(String::new()), // explicitly empty: ignores SANCHO_TOKEN
        ..options(&collector)
    });
    assert!(!client.is_enabled());
    client.record(event("ping"));
    client.set_catalog(Catalog::default());
    client.flush().await;
    client.shutdown().await;
    assert!(collector.received().is_empty());
}

#[test]
fn no_token_needs_no_runtime() {
    // Outside any tokio runtime: creating and using a disabled client must not panic.
    let client = Client::new(Options {
        token: Some(String::new()),
        ..Default::default()
    });
    client.record(event("ping"));
    assert!(!client.is_enabled());
    // A token without an endpoint is disabled too (there is no default endpoint).
    let client = Client::new(Options {
        token: Some("t".into()),
        endpoint: Some(String::new()),
        ..Default::default()
    });
    assert!(!client.is_enabled());
}

#[test]
fn records_before_a_runtime_exists() {
    // Created outside a runtime: events wait in the queue and go out once one exists.
    let rt = tokio::runtime::Runtime::new().unwrap();
    let collector = rt.block_on(FakeCollector::start());
    let client = Client::new(options(&collector));
    client.record(event("early"));
    rt.block_on(client.flush());
    assert_eq!(collector.all_events().len(), 1);
}

#[tokio::test]
async fn catalog_is_sent_once_per_change() {
    let collector = FakeCollector::start().await;
    let client = Client::new(options(&collector));
    let tool = |name: &str| CatalogTool {
        name: name.into(),
        description: "d".into(),
        input_schema_json: r#"{"type":"object"}"#.into(),
        ..Default::default()
    };
    client.set_catalog(Catalog {
        tools: vec![tool("b"), tool("a")],
        ..Default::default()
    });
    client.flush().await;
    // Same contents, different order: same hash, not sent again.
    client.set_catalog(Catalog {
        tools: vec![tool("a"), tool("b")],
        ..Default::default()
    });
    client.flush().await;
    client.set_catalog(Catalog {
        tools: vec![tool("a")],
        ..Default::default()
    });
    client.flush().await;

    let catalogs: Vec<_> = collector
        .received()
        .iter()
        .flat_map(|r| r.catalogs())
        .collect();
    assert_eq!(catalogs.len(), 2);
    assert_eq!(catalogs[0]["tools"][0]["name"], "a");
    assert_eq!(catalogs[0]["tools"][1]["name"], "b");
    assert!(catalogs[0]["timeUnixNano"].is_string());
    assert_ne!(catalogs[0]["hash"], catalogs[1]["hash"]);
    assert_eq!(catalogs[1]["tools"].as_array().unwrap().len(), 1);
}

#[tokio::test]
async fn honours_backoff_ms() {
    let collector = FakeCollector::start().await;
    collector.respond(200, r#"{"acceptedEvents":1,"backoffMs":700}"#);
    let client = Client::new(options(&collector));
    client.record(event("one"));
    client.flush().await;
    client.record(event("two"));
    let started = std::time::Instant::now();
    client.flush().await;
    assert!(started.elapsed() >= Duration::from_millis(600));
    assert_eq!(collector.received().len(), 2);
}

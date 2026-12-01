//! A fake collector: records every Export request and answers with scripted responses.
#![allow(dead_code)]

use std::collections::VecDeque;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use axum::extract::State;
use axum::http::{HeaderMap, StatusCode};
use axum::routing::post;
use axum::Router;
use serde_json::Value;

pub const EXPORT_PATH: &str = "/sancho.collector.v1.CollectorService/Export";

#[derive(Debug, Clone)]
pub struct Received {
    pub authorization: String,
    pub content_type: String,
    pub body: Value,
}

impl Received {
    pub fn events(&self) -> Vec<Value> {
        self.body["events"].as_array().cloned().unwrap_or_default()
    }
    pub fn event_ids(&self) -> Vec<String> {
        self.events()
            .iter()
            .map(|e| e["eventId"].as_str().unwrap_or_default().to_owned())
            .collect()
    }
    pub fn catalogs(&self) -> Vec<Value> {
        self.body["catalogs"]
            .as_array()
            .cloned()
            .unwrap_or_default()
    }
}

#[derive(Default)]
struct Shared {
    received: Mutex<Vec<Received>>,
    /// Scripted (status, body) responses; when empty the collector accepts everything.
    script: Mutex<VecDeque<(u16, String)>>,
}

#[derive(Clone)]
pub struct FakeCollector {
    pub endpoint: String,
    shared: Arc<Shared>,
}

async fn export(
    State(shared): State<Arc<Shared>>,
    headers: HeaderMap,
    body: String,
) -> (StatusCode, String) {
    let header = |name: &str| {
        headers
            .get(name)
            .and_then(|v| v.to_str().ok())
            .unwrap_or_default()
            .to_owned()
    };
    let body: Value = serde_json::from_str(&body).expect("collector received invalid JSON");
    let n = body["events"].as_array().map_or(0, Vec::len);
    shared.received.lock().unwrap().push(Received {
        authorization: header("authorization"),
        content_type: header("content-type"),
        body,
    });
    match shared.script.lock().unwrap().pop_front() {
        Some((status, body)) => (StatusCode::from_u16(status).unwrap(), body),
        None => (StatusCode::OK, format!(r#"{{"acceptedEvents":{n}}}"#)),
    }
}

impl FakeCollector {
    pub async fn start() -> FakeCollector {
        let shared = Arc::new(Shared::default());
        let app = Router::new()
            .route(EXPORT_PATH, post(export))
            .with_state(shared.clone());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            let _ = axum::serve(listener, app).await;
        });
        FakeCollector {
            endpoint: format!("http://{addr}"),
            shared,
        }
    }

    /// Queues one scripted response.
    pub fn respond(&self, status: u16, body: &str) {
        self.shared
            .script
            .lock()
            .unwrap()
            .push_back((status, body.to_owned()));
    }

    pub fn received(&self) -> Vec<Received> {
        self.shared.received.lock().unwrap().clone()
    }

    pub fn all_events(&self) -> Vec<Value> {
        self.received().iter().flat_map(Received::events).collect()
    }

    /// Waits until at least `n` requests arrived (or panics after `timeout`).
    pub async fn wait_for_requests(&self, n: usize, timeout: Duration) {
        let deadline = tokio::time::Instant::now() + timeout;
        while self.received().len() < n {
            if tokio::time::Instant::now() > deadline {
                panic!("expected {n} requests, got {}", self.received().len());
            }
            tokio::time::sleep(Duration::from_millis(20)).await;
        }
    }
}

/// Options pointing at `collector`, independent of the environment.
pub fn options(collector: &FakeCollector) -> sancho_observer::Options {
    sancho_observer::Options {
        token: Some("sancho_test_token".into()),
        endpoint: Some(collector.endpoint.clone()),
        server_name: Some("test-server".into()),
        server_version: Some("1.0.0".into()),
        capture_payloads: Some(false),
        debug: Some(false),
        // Long interval: tests flush explicitly unless they test the timer.
        flush_interval: Some(Duration::from_secs(60)),
        ..Default::default()
    }
}

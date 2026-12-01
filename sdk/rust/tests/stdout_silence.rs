//! The SDK must never write to stdout: stdio MCP servers use it for the protocol.
//!
//! This test has its own `main` (no libtest harness, which prints to stdout itself). It
//! re-runs its own binary as a child that exercises the SDK with debug logging on, through
//! every logging path (enabled, retries, unauthenticated, no token), and checks that the
//! child's stdout is empty while its stderr has the SDK's logs.

mod common;

use std::process::Command;

use common::{options, FakeCollector};
use sancho_observer::{CallStatus, Catalog, Client, McpEvent, Options};

const CHILD_ENV: &str = "SANCHO_STDOUT_SILENCE_CHILD";

fn main() {
    if std::env::var_os(CHILD_ENV).is_some() {
        child();
        return;
    }
    let exe = std::env::current_exe().expect("current exe");
    let out = Command::new(exe)
        .env(CHILD_ENV, "1")
        .output()
        .expect("run child");
    let stdout = String::from_utf8_lossy(&out.stdout);
    let stderr = String::from_utf8_lossy(&out.stderr);
    assert!(out.status.success(), "child failed: {stderr}");
    assert!(stdout.is_empty(), "SDK wrote to stdout: {stdout:?}");
    assert!(stderr.contains("[sancho] enabled"), "{stderr}");
    assert!(stderr.contains("unauthenticated"), "{stderr}");
    assert!(stderr.contains("SANCHO_TOKEN is not set"), "{stderr}");
    eprintln!(
        "stdout_silence: ok ({} bytes of SDK logs on stderr)",
        stderr.len()
    );
}

fn child() {
    let rt = tokio::runtime::Runtime::new().expect("runtime");
    rt.block_on(async {
        let collector = FakeCollector::start().await;
        collector.respond(503, r#"{"code":"unavailable","message":"busy"}"#);
        collector.respond(400, r#"{"code":"invalid_argument","message":"bad"}"#);
        collector.respond(401, r#"{"code":"unauthenticated","message":"revoked"}"#);
        let client = Client::new(Options {
            debug: Some(true),
            capture_payloads: Some(true),
            ..options(&collector)
        });
        let event = || McpEvent {
            method: "tools/call".into(),
            status: CallStatus::Ok,
            ..Default::default()
        };
        client.record(event());
        client.set_catalog(Catalog::default());
        client.flush().await; // 503 then 400
        client.record(event());
        client.flush().await; // 401
        client.record(event());
        client.flush().await;
        client.shutdown().await;

        let disabled = Client::new(Options {
            token: Some(String::new()),
            debug: Some(true),
            ..Default::default()
        });
        disabled.record(event());
        disabled.flush().await;
    });
}

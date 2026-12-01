//! Sancho SDK for Rust: request-level observability for MCP servers.
//!
//! Wrap an [`rmcp`](https://docs.rs/rmcp) server and every MCP request becomes one event
//! (method, target, status, latency, client, sizes, trace ids) sent in batches to a Sancho
//! collector:
//!
//! ```no_run
//! # use rmcp::{ServerHandler, ServiceExt};
//! # #[derive(Clone)] struct MyServer;
//! # impl ServerHandler for MyServer {}
//! # async fn run() -> Result<(), Box<dyn std::error::Error>> {
//! let server = sancho_observer::instrument(MyServer, Default::default());
//! let sancho = server.client().clone();
//! server.serve(rmcp::transport::stdio()).await?.waiting().await?;
//! sancho.shutdown().await; // best-effort final flush
//! # Ok(()) }
//! ```
//!
//! Configuration comes from [`Options`] or the environment: `SANCHO_TOKEN` (without it the
//! SDK does nothing), `SANCHO_ENDPOINT`, `SANCHO_SERVER_NAME`, `SANCHO_SERVER_VERSION`,
//! `SANCHO_CAPTURE_PAYLOADS` and `SANCHO_DEBUG`.
//!
//! The SDK never panics into the host server, never writes to stdout (stdio servers use it
//! for the protocol) and never makes a request wait on the network.
//!
//! Without the default `rmcp` feature, [`Client::record`] sends events built by hand.

#![forbid(unsafe_code)]
#![warn(missing_docs)]
#![deny(clippy::unwrap_used, clippy::expect_used, clippy::panic)]
// Helpers only the rmcp integration uses.
#![cfg_attr(not(feature = "rmcp"), allow(dead_code))]

mod client;
mod config;
#[cfg(feature = "rmcp")]
mod instrument;
mod util;
mod wire;

pub use client::{Client, SDK_NAME, SDK_VERSION};
pub use config::Options;
#[cfg(feature = "rmcp")]
pub use instrument::{instrument, Instrumented};
pub use wire::{
    CallStatus, Catalog, CatalogPrompt, CatalogResource, CatalogTool, ClientInfo, McpEvent,
    Payload, Transport,
};

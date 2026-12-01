//! A small rmcp server over stdio, instrumented with Sancho.
//!
//! ```bash
//! SANCHO_TOKEN=... SANCHO_ENDPOINT=http://localhost:8081 SANCHO_DEBUG=1 \
//!   cargo run --example stdio_server
//! ```
//!
//! Point an MCP client at the command above (it speaks MCP on stdin/stdout). Without
//! `SANCHO_TOKEN` it runs exactly the same, with telemetry off.

use rmcp::handler::server::router::tool::ToolRouter;
use rmcp::handler::server::wrapper::Parameters;
use rmcp::{tool, tool_handler, tool_router, ServerHandler, ServiceExt};
use serde::Deserialize;

#[derive(Debug, Deserialize, rmcp::schemars::JsonSchema)]
#[schemars(crate = "rmcp::schemars")]
struct AddArgs {
    /// First number.
    a: i64,
    /// Second number.
    b: i64,
}

#[derive(Clone)]
struct Calculator {
    tool_router: ToolRouter<Self>,
}

#[tool_router]
impl Calculator {
    fn new() -> Self {
        Self {
            tool_router: Self::tool_router(),
        }
    }

    #[tool(description = "Add two numbers")]
    fn add(&self, Parameters(AddArgs { a, b }): Parameters<AddArgs>) -> String {
        (a + b).to_string()
    }
}

#[tool_handler(router = self.tool_router)]
impl ServerHandler for Calculator {}

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    // Reads SANCHO_* from the environment; Options set in code would override it.
    let server = sancho_observer::instrument(Calculator::new(), Default::default());
    let sancho = server.client().clone();

    let running = server.serve(rmcp::transport::stdio()).await?;
    running.waiting().await?;

    // Best-effort final flush (bounded by a timeout).
    sancho.shutdown().await;
    Ok(())
}

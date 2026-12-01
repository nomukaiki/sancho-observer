use std::time::{SystemTime, UNIX_EPOCH};

use serde_json::Value;

use crate::wire::{Catalog, CatalogPrompt, CatalogResource, CatalogTool};

/// Maximum size of each captured payload field.
pub(crate) const MAX_PAYLOAD_BYTES: usize = 64 * 1024;
/// Maximum size of an error message.
pub(crate) const MAX_ERROR_MESSAGE_BYTES: usize = 1024;

pub(crate) fn now_unix_nano() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| u64::try_from(d.as_nanos()).unwrap_or(u64::MAX))
        .unwrap_or(0)
}

pub(crate) fn new_uuid() -> String {
    uuid::Uuid::new_v4().to_string()
}

/// 32 random hex chars.
pub(crate) fn new_trace_id() -> String {
    uuid::Uuid::new_v4().simple().to_string()
}

/// 16 random hex chars.
pub(crate) fn new_span_id() -> String {
    let mut s = uuid::Uuid::new_v4().simple().to_string();
    s.truncate(16);
    s
}

fn is_hex(s: &str, len: usize) -> bool {
    s.len() == len && s.bytes().all(|b| b.is_ascii_hexdigit()) && s.bytes().any(|b| b != b'0')
}

/// Parses a W3C `traceparent` (`00-<trace-id>-<parent-id>-<flags>`) into
/// `(trace_id, parent_span_id)`.
pub(crate) fn parse_traceparent(v: &str) -> Option<(String, String)> {
    let mut parts = v.trim().split('-');
    let version = parts.next()?;
    let trace_id = parts.next()?;
    let parent_id = parts.next()?;
    let flags = parts.next()?;
    if version.len() != 2 || version == "ff" || flags.len() != 2 {
        return None;
    }
    if !is_hex(trace_id, 32) || !is_hex(parent_id, 16) {
        return None;
    }
    Some((
        trace_id.to_ascii_lowercase(),
        parent_id.to_ascii_lowercase(),
    ))
}

/// Truncates to at most `max` bytes on a char boundary. Returns whether it truncated.
pub(crate) fn truncate_utf8(s: &mut String, max: usize) -> bool {
    if s.len() <= max {
        return false;
    }
    let mut end = max;
    while end > 0 && !s.is_char_boundary(end) {
        end -= 1;
    }
    s.truncate(end);
    true
}

const REDACTED: &str = "[REDACTED]";

fn is_sensitive_key(key: &str) -> bool {
    let k: String = key
        .chars()
        .filter(|c| !matches!(c, '-' | '_' | '.' | ' '))
        .flat_map(char::to_lowercase)
        .collect();
    const CONTAINS: [&str; 8] = [
        "password",
        "passwd",
        "passphrase",
        "secret",
        "credential",
        "privatekey",
        "apikey",
        "cookie",
    ];
    // Suffixes, so `max_tokens` or `author` are kept.
    const ENDS_WITH: [&str; 6] = [
        "token",
        "auth",
        "authorization",
        "sessionid",
        "accesskey",
        "signature",
    ];
    CONTAINS.iter().any(|n| k.contains(n)) || ENDS_WITH.iter().any(|n| k.ends_with(n))
}

/// Replaces the values of keys that look like credentials with `"[REDACTED]"`.
pub(crate) fn redact(v: &mut Value) {
    match v {
        Value::Object(map) => {
            for (k, val) in map.iter_mut() {
                if is_sensitive_key(k) && !val.is_null() {
                    *val = Value::String(REDACTED.to_owned());
                } else {
                    redact(val);
                }
            }
        }
        Value::Array(items) => items.iter_mut().for_each(redact),
        _ => {}
    }
}

/// Redacts and serializes `v`, truncated to 64 KiB. Returns `(json, truncated)`.
pub(crate) fn payload_json(mut v: Value) -> (String, bool) {
    redact(&mut v);
    let mut s = serde_json::to_string(&v).unwrap_or_default();
    let truncated = truncate_utf8(&mut s, MAX_PAYLOAD_BYTES);
    (s, truncated)
}

/// An `io::Write` that only counts bytes, to measure serialized sizes without allocating.
#[derive(Default)]
pub(crate) struct ByteCounter(pub usize);

impl std::io::Write for ByteCounter {
    fn write(&mut self, buf: &[u8]) -> std::io::Result<usize> {
        self.0 += buf.len();
        Ok(buf.len())
    }
    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

pub(crate) fn json_len<T: serde::Serialize + ?Sized>(v: &T) -> usize {
    let mut c = ByteCounter::default();
    match serde_json::to_writer(&mut c, v) {
        Ok(()) => c.0,
        Err(_) => 0,
    }
}

pub(crate) fn clamp_u32(n: usize) -> u32 {
    u32::try_from(n).unwrap_or(u32::MAX)
}

fn str_field(v: &Value, key: &str) -> String {
    v.get(key)
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned()
}

fn json_field(v: &Value, key: &str) -> String {
    match v.get(key) {
        Some(Value::Null) | None => String::new(),
        Some(x) => serde_json::to_string(x).unwrap_or_default(),
    }
}

/// Tools from a `tools/list` result.
pub(crate) fn tools_from_list(result: &Value) -> Vec<CatalogTool> {
    let items = result.get("tools").and_then(Value::as_array);
    items
        .into_iter()
        .flatten()
        .filter_map(|t| {
            let name = str_field(t, "name");
            (!name.is_empty()).then(|| CatalogTool {
                name,
                title: str_field(t, "title"),
                description: str_field(t, "description"),
                input_schema_json: json_field(t, "inputSchema"),
                output_schema_json: json_field(t, "outputSchema"),
            })
        })
        .collect()
}

/// Prompts from a `prompts/list` result.
pub(crate) fn prompts_from_list(result: &Value) -> Vec<CatalogPrompt> {
    let items = result.get("prompts").and_then(Value::as_array);
    items
        .into_iter()
        .flatten()
        .filter_map(|p| {
            let name = str_field(p, "name");
            (!name.is_empty()).then(|| CatalogPrompt {
                name,
                title: str_field(p, "title"),
                description: str_field(p, "description"),
            })
        })
        .collect()
}

/// Resources from a `resources/list` result, or templates from
/// `resources/templates/list` (`templates = true`).
pub(crate) fn resources_from_list(result: &Value, templates: bool) -> Vec<CatalogResource> {
    let (list_key, uri_key) = if templates {
        ("resourceTemplates", "uriTemplate")
    } else {
        ("resources", "uri")
    };
    let items = result.get(list_key).and_then(Value::as_array);
    items
        .into_iter()
        .flatten()
        .filter_map(|r| {
            let uri = str_field(r, uri_key);
            (!uri.is_empty()).then(|| CatalogResource {
                uri,
                name: str_field(r, "name"),
                description: str_field(r, "description"),
                mime_type: str_field(r, "mimeType"),
                is_template: templates,
            })
        })
        .collect()
}

/// FNV-1a 64-bit.
struct Fnv(u64);

impl Fnv {
    fn new() -> Self {
        Fnv(0xcbf2_9ce4_8422_2325)
    }
    fn write(&mut self, s: &str) {
        for b in s.bytes().chain(std::iter::once(0xff)) {
            self.0 ^= u64::from(b);
            self.0 = self.0.wrapping_mul(0x0000_0100_0000_01b3);
        }
    }
}

impl Catalog {
    /// Sorts every list by name / URI so the hash does not depend on order.
    pub(crate) fn normalize(&mut self) {
        self.tools.sort_by(|a, b| a.name.cmp(&b.name));
        self.tools.dedup_by(|a, b| a.name == b.name);
        self.prompts.sort_by(|a, b| a.name.cmp(&b.name));
        self.prompts.dedup_by(|a, b| a.name == b.name);
        self.resources
            .sort_by(|a, b| (a.is_template, &a.uri).cmp(&(b.is_template, &b.uri)));
        self.resources
            .dedup_by(|a, b| a.uri == b.uri && a.is_template == b.is_template);
    }

    /// Stable hash of the (normalized) catalog contents.
    pub(crate) fn hash(&self) -> String {
        let mut h = Fnv::new();
        h.write("tools");
        for t in &self.tools {
            for f in [
                &t.name,
                &t.title,
                &t.description,
                &t.input_schema_json,
                &t.output_schema_json,
            ] {
                h.write(f);
            }
        }
        h.write("prompts");
        for p in &self.prompts {
            for f in [&p.name, &p.title, &p.description] {
                h.write(f);
            }
        }
        h.write("resources");
        for r in &self.resources {
            for f in [&r.uri, &r.name, &r.description, &r.mime_type] {
                h.write(f);
            }
            h.write(if r.is_template { "t" } else { "r" });
        }
        format!("{:016x}", h.0)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn traceparent() {
        let tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
        assert_eq!(
            parse_traceparent(tp),
            Some((
                "4bf92f3577b34da6a3ce929d0e0e4736".into(),
                "00f067aa0ba902b7".into()
            ))
        );
        assert_eq!(parse_traceparent("garbage"), None);
        assert_eq!(
            parse_traceparent("00-00000000000000000000000000000000-00f067aa0ba902b7-01"),
            None
        );
    }

    #[test]
    fn ids_have_w3c_lengths() {
        assert_eq!(new_trace_id().len(), 32);
        assert_eq!(new_span_id().len(), 16);
    }

    #[test]
    fn redacts_nested_secrets() {
        let mut v = json!({"query": "x", "apiKey": "k", "nested": [{"Password": "p", "n": 1}],
                           "authorization": "Bearer y", "max_tokens": 5, "author": "a",
                           "github_token": "t"});
        redact(&mut v);
        assert_eq!(
            v,
            json!({"query": "x", "apiKey": "[REDACTED]",
                   "nested": [{"Password": "[REDACTED]", "n": 1}],
                   "authorization": "[REDACTED]", "max_tokens": 5, "author": "a",
                   "github_token": "[REDACTED]"})
        );
    }

    #[test]
    fn truncates_on_char_boundary() {
        let mut s = "é".repeat(40_000); // 80 000 bytes
        assert!(truncate_utf8(&mut s, MAX_PAYLOAD_BYTES));
        assert!(s.len() <= MAX_PAYLOAD_BYTES);
        let (json, truncated) = payload_json(json!({"text": "é".repeat(40_000)}));
        assert!(truncated);
        assert!(json.len() <= MAX_PAYLOAD_BYTES);
    }

    #[test]
    fn catalog_hash_is_order_independent() {
        let list = json!({"tools": [
            {"name": "b", "inputSchema": {"type": "object"}},
            {"name": "a", "description": "first"}
        ]});
        let mut c1 = Catalog {
            tools: tools_from_list(&list),
            ..Default::default()
        };
        let mut c2 = c1.clone();
        c2.tools.reverse();
        c1.normalize();
        c2.normalize();
        assert_eq!(c1.hash(), c2.hash());
        assert_eq!(c1.tools[0].name, "a");
        assert_eq!(c1.tools[1].input_schema_json, r#"{"type":"object"}"#);
        let mut c3 = c1.clone();
        c3.tools[0].description = "changed".into();
        assert_ne!(c1.hash(), c3.hash());
    }
}

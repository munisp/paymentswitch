//! HTTP front-end for the FX pricing engine (std-only, thread-per-connection).
//!
//!   POST /rate   body: from=USD&to=NGN&mid_scaled=1600000000000&max_age_secs=60
//!                [&published_at_unix=1735689600]  — REQUIRES header X-Engine-Key
//!   GET  /quote?from=USD&to=NGN   -> {"rate_scaled":...,"ttl_secs":...,"fetched_at_unix":...}
//!   GET  /health                 -> {"status":"ok","pairs":N}
//!
//! Errors fail closed: unknown pair / stale source -> HTTP 422 with
//! {"error":"unknown_pair"|"stale_source"}; the Go adapters treat any
//! non-200 as a hard failure.
//!
//! Write authentication: POST /rate requires the header `X-Engine-Key` to
//! match the FX_ADMIN_KEY env var (constant-time compare, 401 on mismatch).
//! If FX_ADMIN_KEY is unset the engine logs a loud startup warning and
//! REFUSES all writes (fail-closed) — quotes still serve from seeded rates.

use fx_pricing_engine::{PricingEngine, QuoteError};
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// Constant-time comparison of two keys; length mismatch is still false but
/// does not early-exit on the shared prefix.
fn constant_time_eq(a: &str, b: &str) -> bool {
    let (a, b) = (a.as_bytes(), b.as_bytes());
    let mut diff = a.len() ^ b.len();
    for i in 0..a.len().max(b.len()) {
        diff |= (a.get(i).copied().unwrap_or(0) ^ b.get(i).copied().unwrap_or(0)) as usize;
    }
    diff == 0
}

fn main() {
    let bind = std::env::var("FX_ENGINE_BIND").unwrap_or_else(|_| "0.0.0.0:8180".into());
    let spread_bps: u32 = std::env::var("FX_SPREAD_BPS")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(20);
    let quote_ttl_secs: u64 = std::env::var("FX_QUOTE_TTL_SECS")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(30);

    let engine = Arc::new(PricingEngine::new(spread_bps, Duration::from_secs(quote_ttl_secs)));
    // Bootstrapped rates; refreshed via POST /rate from the market-data feed.
    let now = SystemTime::now();
    engine.update_rate("USD", "NGN", 1_600_000_000_000, Duration::from_secs(300), now);
    engine.update_rate("USD", "KES", 129_000_000_000, Duration::from_secs(300), now);
    engine.update_rate("USD", "GHS", 15_500_000_000, Duration::from_secs(300), now);
    engine.update_rate("USD", "XOF", 605_000_000_000, Duration::from_secs(300), now);

    // Write auth key. Fail-closed: if unset, ALL /rate writes are refused.
    let admin_key = std::env::var("FX_ADMIN_KEY").ok().filter(|k| !k.is_empty());
    if admin_key.is_none() {
        eprintln!(
            "*** WARNING *** FX_ADMIN_KEY is NOT set: fx-pricing-engine is running \
             FAIL-CLOSED — every POST /rate write will be refused (401). \
             Set FX_ADMIN_KEY and supply it as the X-Engine-Key header to enable writes."
        );
    }
    let admin_key = Arc::new(admin_key);

    let listener = TcpListener::bind(&bind).expect("bind fx engine");
    eprintln!("fx-pricing-engine listening on {bind} (spread {spread_bps}bps, ttl {quote_ttl_secs}s)");
    for stream in listener.incoming() {
        if let Ok(s) = stream {
            let e = Arc::clone(&engine);
            let k = Arc::clone(&admin_key);
            std::thread::spawn(move || handle(s, e, k));
        }
    }
}

fn handle(mut stream: TcpStream, engine: Arc<PricingEngine>, admin_key: Arc<Option<String>>) {
    let _ = stream.set_read_timeout(Some(Duration::from_secs(5)));
    let mut reader = BufReader::new(stream.try_clone().unwrap());
    let mut request_line = String::new();
    if reader.read_line(&mut request_line).is_err() {
        return;
    }
    let mut parts = request_line.trim().split_whitespace();
    let (method, path) = match (parts.next(), parts.next()) {
        (Some(m), Some(p)) => (m.to_string(), p.to_string()),
        _ => return,
    };
    // Consume headers; capture content-length and the write-auth key.
    let mut content_length = 0usize;
    let mut engine_key: Option<String> = None;
    loop {
        let mut line = String::new();
        if reader.read_line(&mut line).is_err() || line.trim().is_empty() {
            break;
        }
        let lower = line.to_ascii_lowercase();
        if let Some(v) = lower.strip_prefix("content-length:") {
            content_length = v.trim().parse().unwrap_or(0);
        } else if lower.starts_with("x-engine-key:") {
            engine_key = line.split_once(':').map(|(_, v)| v.trim().to_string());
        }
    }
    let mut body = vec![0u8; content_length];
    let _ = reader.read_exact(&mut body);

    let (status, payload) = route(&engine, &method, &path, &body, &admin_key, engine_key.as_deref());
    let resp = format!(
        "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{payload}",
        payload.len()
    );
    let _ = stream.write_all(resp.as_bytes());
}

fn route(
    e: &PricingEngine,
    method: &str,
    path: &str,
    body: &[u8],
    admin_key: &Option<String>,
    engine_key: Option<&str>,
) -> (&'static str, String) {
    let (path_only, query) = match path.split_once('?') {
        Some((p, q)) => (p, q),
        None => (path, ""),
    };
    match (method, path_only) {
        ("GET", "/health") => ("200 OK", "{\"status\":\"ok\"}".into()),
        ("GET", "/quote") => {
            let params = parse_kv(query);
            let (from, to) = (params.get("from"), params.get("to"));
            match (from, to) {
                (Some(f), Some(t)) => match e.quote(f, t) {
                    Ok(q) => {
                        let ts = q
                            .fetched_at
                            .duration_since(UNIX_EPOCH)
                            .unwrap_or_default()
                            .as_secs();
                        (
                            "200 OK",
                            format!(
                                "{{\"from\":\"{}\",\"to\":\"{}\",\"rate_scaled\":{},\"ttl_secs\":{},\"fetched_at_unix\":{}}}",
                                q.from, q.to, q.rate_scaled, q.ttl.as_secs(), ts
                            ),
                        )
                    }
                    Err(QuoteError::UnknownPair) => {
                        ("422 Unprocessable Entity", "{\"error\":\"unknown_pair\"}".into())
                    }
                    Err(QuoteError::StaleSource) => {
                        ("422 Unprocessable Entity", "{\"error\":\"stale_source\"}".into())
                    }
                },
                _ => ("400 Bad Request", "{\"error\":\"missing from/to\"}".into()),
            }
        }
        ("POST", "/rate") => {
            // Fail-closed write auth: no configured key -> no writes, ever.
            let authorized = match (admin_key, engine_key) {
                (Some(expected), Some(provided)) => constant_time_eq(expected, provided),
                _ => false,
            };
            if !authorized {
                return (
                    "401 Unauthorized",
                    "{\"error\":\"unauthorized: valid X-Engine-Key header required\"}".into(),
                );
            }
            let params = parse_kv(std::str::from_utf8(body).unwrap_or(""));
            match (
                params.get("from"),
                params.get("to"),
                params.get("mid_scaled").and_then(|v| v.parse::<i64>().ok()),
            ) {
                (Some(f), Some(t), Some(mid)) if mid > 0 => {
                    let max_age = params
                        .get("max_age_secs")
                        .and_then(|v| v.parse::<u64>().ok())
                        .unwrap_or(300);
                    // Publication timestamp comes from the pusher; default to
                    // now only when absent.
                    let published_at = params
                        .get("published_at_unix")
                        .and_then(|v| v.parse::<u64>().ok())
                        .map(|s| UNIX_EPOCH + Duration::from_secs(s))
                        .unwrap_or_else(SystemTime::now);
                    e.update_rate(f, t, mid, Duration::from_secs(max_age), published_at);
                    ("200 OK", "{\"status\":\"updated\"}".into())
                }
                _ => ("400 Bad Request", "{\"error\":\"bad rate payload\"}".into()),
            }
        }
        _ => ("404 Not Found", "{\"error\":\"not_found\"}".into()),
    }
}

fn parse_kv(s: &str) -> std::collections::HashMap<String, String> {
    s.split('&')
        .filter_map(|p| p.split_once('='))
        .map(|(k, v)| (urldecode(k), urldecode(v)))
        .collect()
}

fn urldecode(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let b = s.as_bytes();
    let mut i = 0;
    while i < b.len() {
        if b[i] == b'%' && i + 2 < b.len() {
            if let Ok(v) = u8::from_str_radix(&s[i + 1..i + 3], 16) {
                out.push(v as char);
                i += 3;
                continue;
            }
        }
        out.push(if b[i] == b'+' { ' ' } else { b[i] as char });
        i += 1;
    }
    out
}

// Silence unused-import warning for SystemTime when tests aren't built.
#[allow(dead_code)]
fn _t(_: SystemTime) {}

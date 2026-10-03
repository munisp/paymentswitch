//! HTTP front-end for the sanctions screening engine (std-only).
//!
//!   GET /screen?name=Abubakar%20Shekau  -> {"score":0.97,"match":"ABUBAKAR SHEKAU"}
//!   GET /health                         -> {"status":"ok","entries":N}
//!   GET /stats                          -> {"entries":N,"list_hash":H}  (FNV-1a, audit)
//!   POST /reload  body = `name|program|list` lines   -> {"entries":N}
//!        (REPLACE semantics: the old list is cleared first, never appended)
//!
//! List source: SANCTIONS_LIST_PATH env (default: consolidated seed list).
//! FAIL-CLOSED: an empty list screens EVERY name as score 1.0 so the Go side
//! refuses the transfer — an unloaded list never silently clears anyone.

use sanctions_engine::ScreeningEngine;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::Arc;
use std::time::Duration;

fn main() {
    let bind = std::env::var("SANCTIONS_ENGINE_BIND").unwrap_or_else(|_| "0.0.0.0:8181".into());
    let engine = Arc::new(ScreeningEngine::new());

    let list_path = std::env::var("SANCTIONS_LIST_PATH")
        .unwrap_or_else(|_| "/etc/paymentswitch/sanctions.txt".into());
    match std::fs::read_to_string(&list_path) {
        Ok(data) => {
            let n = engine.load_lines(&data);
            eprintln!("sanctions-engine loaded {n} entries from {list_path}");
        }
        Err(_) => {
            // Seed list so a misconfigured mount never silently screens nothing.
            let n = engine.load_lines(SEED_LIST);
            eprintln!(
                "sanctions-engine: {list_path} not found, seeded {n} entries (CONFIGURE A REAL LIST). \
                 FAIL-CLOSED: if the loaded list is ever empty, every screen returns score 1.0 \
                 and the Go side REFUSES the transfer."
            );
        }
    }
    if engine.len() == 0 {
        eprintln!(
            "*** WARNING *** sanctions list is EMPTY: running FAIL-CLOSED — every /screen \
             returns score 1.0 and all transfers will be REFUSED until a list is loaded \
             via POST /reload."
        );
    }

    let listener = TcpListener::bind(&bind).expect("bind sanctions engine");
    eprintln!("sanctions-engine listening on {bind}");
    for stream in listener.incoming() {
        if let Ok(s) = stream {
            let e = Arc::clone(&engine);
            std::thread::spawn(move || handle(s, e));
        }
    }
}

const SEED_LIST: &str = include_str!("../seed_list.txt");

fn handle(mut stream: TcpStream, engine: Arc<ScreeningEngine>) {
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
    let mut content_length = 0usize;
    loop {
        let mut line = String::new();
        if reader.read_line(&mut line).is_err() || line.trim().is_empty() {
            break;
        }
        if let Some(v) = line.to_ascii_lowercase().strip_prefix("content-length:") {
            content_length = v.trim().parse().unwrap_or(0).min(8 * 1024 * 1024);
        }
    }
    let mut body = vec![0u8; content_length];
    let _ = reader.read_exact(&mut body);

    let (status, payload) = route(&engine, &method, &path, &body);
    let resp = format!(
        "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{payload}",
        payload.len()
    );
    let _ = stream.write_all(resp.as_bytes());
}

fn route(e: &ScreeningEngine, method: &str, path: &str, body: &[u8]) -> (&'static str, String) {
    let (path_only, query) = match path.split_once('?') {
        Some((p, q)) => (p, q),
        None => (path, ""),
    };
    match (method, path_only) {
        ("GET", "/health") => (
            "200 OK",
            format!("{{\"status\":\"ok\",\"entries\":{}}}", e.len()),
        ),
        ("GET", "/screen") => {
            let name = query
                .split('&')
                .filter_map(|p| p.split_once('='))
                .find(|(k, _)| *k == "name")
                .map(|(_, v)| urldecode(v));
            match name {
                Some(n) if !n.is_empty() => {
                    let (score, matched) = e.screen(&n);
                    (
                        "200 OK",
                        format!(
                            "{{\"score\":{:.4},\"match\":\"{}\"}}",
                            score,
                            matched.replace('"', "")
                        ),
                    )
                }
                _ => ("400 Bad Request", "{\"error\":\"missing name\"}".into()),
            }
        }
        ("GET", "/stats") => {
            let (n, h) = e.stats();
            ("200 OK", format!("{{\"entries\":{n},\"list_hash\":{h}}}"))
        }
        ("POST", "/reload") => {
            // load_lines REPLACES the list (clear then load), never appends.
            let n = e.load_lines(std::str::from_utf8(body).unwrap_or(""));
            if n == 0 {
                eprintln!(
                    "*** WARNING *** /reload installed an EMPTY list: engine is now \
                     FAIL-CLOSED (every screen scores 1.0, Go refuses transfers)."
                );
            }
            ("200 OK", format!("{{\"entries\":{n}}}"))
        }
        _ => ("404 Not Found", "{\"error\":\"not_found\"}".into()),
    }
}

fn urldecode(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let b = s.as_bytes();
    let mut i = 0;
    while i < b.len() {
        if b[i] == b'%' && i + 2 < b.len() {
            if let Ok(v) = u8::from_str_radix(&s[i + 1..i + 3], 16) {
                if v.is_ascii() {
                    out.push(v as char);
                }
                i += 3;
                continue;
            }
        }
        out.push(if b[i] == b'+' { ' ' } else { b[i] as char });
        i += 1;
    }
    out
}

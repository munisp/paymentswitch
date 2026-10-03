//! Fuzzy sanctions screening. Consumed by the Go eNaira bridge (`Screener`)
//! and corridor service (`SanctionsScreener`) over HTTP.
//!
//! Matching: name normalisation (uppercase, strip punctuation/diacritics-lite,
//! collapse whitespace, drop stop-words) then max of:
//!   * Jaro-Winkler similarity on the full normalised string, and
//!   * token-set score (best JW over aligned token pairs + coverage penalty).
//!
//! Fail-closed contract: the engine always returns a deterministic score in
//! [0,1]; the GO side owns the reject threshold (0.85) and refuses the
//! transfer if this service is unreachable. Score semantics: 1.0 = certain
//! match, 0.0 = no resemblance.

use std::sync::RwLock;

#[derive(Clone, Debug)]
pub struct Entry {
    pub name: String,
    pub normalized: String,
    pub tokens: Vec<String>,
    pub program: String,
    pub list: String,
}

pub struct ScreeningEngine {
    entries: RwLock<Vec<Entry>>,
}

/// Only truly identity-empty tokens are dropped. MOHAMMED/MUHAMMAD/MOHAMMAD
/// and AL/BIN/IBN/ABU were REMOVED: in this jurisdiction they carry real
/// identity signal (they distinguish e.g. "MOHAMMED YUSUF" from "YUSUF
/// ABUBAKAR") and dropping them let partial single-token queries clear.
const STOPWORDS: &[&str] = &["THE", "OF", "DE", "VAN", "EL"];

pub fn normalize(name: &str) -> String {
    let mut out = String::with_capacity(name.len());
    let mut last_space = true;
    for c in name.chars().flat_map(|c| c.to_uppercase()) {
        if c.is_ascii_alphanumeric() {
            out.push(c);
            last_space = false;
        } else if !last_space {
            out.push(' ');
            last_space = true;
        }
    }
    out.trim().to_string()
}

pub fn tokens(normalized: &str) -> Vec<String> {
    normalized
        .split_whitespace()
        .filter(|t| !STOPWORDS.contains(t))
        .map(|t| t.to_string())
        .collect()
}

/// Jaro similarity.
pub fn jaro(a: &str, b: &str) -> f64 {
    let (a, b): (Vec<char>, Vec<char>) = (a.chars().collect(), b.chars().collect());
    if a.is_empty() && b.is_empty() {
        return 1.0;
    }
    if a.is_empty() || b.is_empty() {
        return 0.0;
    }
    let window = (a.len().max(b.len()) / 2).saturating_sub(1);
    let mut a_match = vec![false; a.len()];
    let mut b_match = vec![false; b.len()];
    let mut matches = 0usize;
    for i in 0..a.len() {
        let lo = i.saturating_sub(window);
        let hi = (i + window + 1).min(b.len());
        for j in lo..hi {
            if !b_match[j] && a[i] == b[j] {
                a_match[i] = true;
                b_match[j] = true;
                matches += 1;
                break;
            }
        }
    }
    if matches == 0 {
        return 0.0;
    }
    let mut transpositions = 0usize;
    let mut j = 0usize;
    for i in 0..a.len() {
        if a_match[i] {
            while !b_match[j] {
                j += 1;
            }
            if a[i] != b[j] {
                transpositions += 1;
            }
            j += 1;
        }
    }
    let m = matches as f64;
    (m / a.len() as f64 + m / b.len() as f64 + (m - transpositions as f64 / 2.0) / m) / 3.0
}

/// Jaro-Winkler: boosts common prefixes (max 4 chars) by 0.1.
pub fn jaro_winkler(a: &str, b: &str) -> f64 {
    let j = jaro(a, b);
    let prefix = a
        .chars()
        .zip(b.chars())
        .take(4)
        .take_while(|(x, y)| x == y)
        .count();
    j + prefix as f64 * 0.1 * (1.0 - j)
}

/// Token-set score: greedy best-match of query tokens against entry tokens,
/// penalised by token coverage so "BALA" alone can't match "BALA AHMED BELLO".
pub fn token_set_score(query_tokens: &[String], entry_tokens: &[String]) -> f64 {
    if query_tokens.is_empty() || entry_tokens.is_empty() {
        return 0.0;
    }
    let mut used = vec![false; entry_tokens.len()];
    let mut sum = 0.0;
    for qt in query_tokens {
        let mut best = 0.0f64;
        let mut best_j = None;
        for (i, et) in entry_tokens.iter().enumerate() {
            if used[i] {
                continue;
            }
            let s = jaro_winkler(qt, et);
            if s > best {
                best = s;
                best_j = Some(i);
            }
        }
        if let Some(j) = best_j {
            if best >= 0.80 {
                used[j] = true;
                sum += best;
            }
        }
    }
    // Per-query-token match quality, discounted by a coverage exponent so a
    // query naming FEWER tokens than the entry is less certain. Exponent 0.3
    // is tuned so a single exact token vs a two-token entry lands at
    // (1/2)^0.3 ≈ 0.81: ABOVE 0.75 (a distinctive surname like "SHEKAU" vs
    // "ABUBAKAR SHEKAU" still flags for review) but BELOW the 0.85 reject
    // threshold (a common single token like "YUSUF" vs "MOHAMMED YUSUF"
    // cannot clear alone).
    let quality = sum / query_tokens.len() as f64;
    let coverage = (query_tokens.len().min(entry_tokens.len())) as f64
        / query_tokens.len().max(entry_tokens.len()) as f64;
    quality * coverage.powf(0.3)
}

impl ScreeningEngine {
    pub fn new() -> Self {
        Self {
            entries: RwLock::new(Vec::new()),
        }
    }

    /// Load entries in `name|program|list` line format (one per line).
    /// REPLACE semantics: the existing list is cleared first — a reload never
    /// appends, so a removed designated name cannot survive a list refresh.
    pub fn load_lines(&self, data: &str) -> usize {
        let mut entries = self.entries.write().unwrap();
        entries.clear();
        for line in data.lines() {
            let line = line.trim();
            if line.is_empty() || line.starts_with('#') {
                continue;
            }
            let mut parts = line.splitn(3, '|');
            let name = parts.next().unwrap_or("").trim();
            let program = parts.next().unwrap_or("UNKNOWN").trim().to_string();
            let list = parts.next().unwrap_or("LOCAL").trim().to_string();
            if name.is_empty() {
                continue;
            }
            let n = normalize(name);
            entries.push(Entry {
                name: name.to_string(),
                tokens: tokens(&n),
                normalized: n,
                program,
                list,
            });
        }
        entries.len()
    }

    pub fn len(&self) -> usize {
        self.entries.read().unwrap().len()
    }

    /// Audit snapshot: entry count plus an FNV-1a hash over the concatenated
    /// entry names, so compliance can prove which list content produced a
    /// screening decision without exposing the list itself.
    pub fn stats(&self) -> (usize, u64) {
        const FNV_OFFSET: u64 = 0xcbf29ce484222325;
        const FNV_PRIME: u64 = 0x100000001b3;
        let entries = self.entries.read().unwrap();
        let mut h = FNV_OFFSET;
        for e in entries.iter() {
            for b in e.name.as_bytes() {
                h = (h ^ *b as u64).wrapping_mul(FNV_PRIME);
            }
            // separator so ["AB","C"] and ["A","BC"] hash differently
            h = (h ^ 0xff).wrapping_mul(FNV_PRIME);
        }
        (entries.len(), h)
    }

    /// Score a name against the list. Returns (score, matched name or "").
    /// FAIL-CLOSED: with an EMPTY list every screen returns 1.0 (certain
    /// match) so the Go side refuses the transfer — screening nothing is
    /// never interpreted as clearing everyone.
    pub fn screen(&self, name: &str) -> (f64, String) {
        let n = normalize(name);
        let qt = tokens(&n);
        let entries = self.entries.read().unwrap();
        if entries.is_empty() {
            return (1.0, String::new());
        }
        let mut best = (0.0f64, String::new());
        for e in entries.iter() {
            // Full-string JW is only trusted in proportion to how many query
            // tokens actually matched a list token — otherwise a long shared
            // first-name prefix ("ABUBAKAR ...") inflates partial matches.
            let matched = qt
                .iter()
                .filter(|t| e.tokens.iter().any(|et| jaro_winkler(t, et) >= 0.80))
                .count();
            let match_ratio = if qt.is_empty() {
                0.0
            } else {
                matched as f64 / qt.len() as f64
            };
            let full = jaro_winkler(&n, &e.normalized) * match_ratio;
            let tok = token_set_score(&qt, &e.tokens);
            let s = full.max(tok);
            if s > best.0 {
                best = (s, e.name.clone());
            }
        }
        best
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn engine() -> ScreeningEngine {
        let e = ScreeningEngine::new();
        e.load_lines(
            "ABUBAKAR SHEKAU|SDGT|OFAC\n\
             HAFIZ MUHAMMAD SAEED|SDGT|UN\n\
             JOHN DOE|TEST|LOCAL\n",
        );
        e
    }

    #[test]
    fn exact_match_scores_one() {
        let (s, _) = engine().screen("Abubakar Shekau");
        assert!(s > 0.99, "score {s}");
    }

    #[test]
    fn transliteration_variant_scores_high() {
        let (s, m) = engine().screen("Abubaker Shekau");
        assert!(s > 0.85, "score {s} ({m})");
    }

    #[test]
    fn stopword_reordered_match() {
        let (s, _) = engine().screen("Shekau, Abubakar");
        assert!(s > 0.85, "score {s}");
    }

    #[test]
    fn unrelated_name_scores_low() {
        let (s, _) = engine().screen("Chinwe Okafor");
        assert!(s < 0.65, "score {s}"); // well below the 0.85 reject threshold
    }

    #[test]
    fn partial_token_cannot_clear_alone() {
        // Only first name overlapping should not reach reject threshold.
        let (s, _) = engine().screen("Abubakar Musa");
        assert!(s < 0.85, "score {s}");
    }

    #[test]
    fn distinctive_single_token_flags_above_075() {
        // "Shekau" alone vs ABUBAKAR SHEKAU: distinctive surname must still
        // surface for review (> 0.75) even though it can't auto-reject.
        let (s, m) = engine().screen("Shekau");
        assert!(s > 0.75, "score {s} ({m})");
        assert!(s < 0.85, "single token must not auto-reject: score {s}");
        assert_eq!(m, "ABUBAKAR SHEKAU");
    }

    #[test]
    fn common_single_token_stays_below_085() {
        // With MOHAMMED retained as an identity token, "Yusuf" alone vs
        // MOHAMMED YUSUF must NOT reach the 0.85 reject threshold.
        let e = ScreeningEngine::new();
        e.load_lines("MOHAMMED YUSUF|SDGT|OFAC\n");
        let (s, m) = e.screen("Yusuf");
        assert!(s < 0.85, "score {s} ({m})");
        assert_eq!(m, "MOHAMMED YUSUF");
    }

    #[test]
    fn empty_list_fails_closed() {
        // Zero entries -> score 1.0 (certain match) so the Go side refuses.
        let e = ScreeningEngine::new();
        let (s, _) = e.screen("Chinwe Okafor");
        assert_eq!(s, 1.0, "empty list must fail closed, score {s}");
    }

    #[test]
    fn reload_replaces_never_appends() {
        let e = ScreeningEngine::new();
        e.load_lines("JOHN DOE|TEST|LOCAL\nJANE DOE|TEST|LOCAL\n");
        assert_eq!(e.len(), 2);
        e.load_lines("ONLY ONE|TEST|LOCAL\n");
        assert_eq!(e.len(), 1, "reload must replace, not append");
        let (s, _) = e.screen("John Doe");
        assert!(s < 0.85, "removed entry must not match after reload: {s}");
    }

    #[test]
    fn stats_track_count_and_hash() {
        let e = engine();
        let (n1, h1) = e.stats();
        assert_eq!(n1, 3);
        e.load_lines("JOHN DOE|TEST|LOCAL\n");
        let (n2, h2) = e.stats();
        assert_eq!(n2, 1);
        assert_ne!(h1, h2, "list hash must change with content");
    }

    #[test]
    fn jaro_winkler_prefix_boost() {
        assert!(jaro_winkler("MARTHA", "MARHTA") > jaro("MARTHA", "MARHTA"));
    }

    #[test]
    fn normalize_strips_punctuation() {
        assert_eq!(normalize("  okafor,  chinwe-ada "), "OKAFOR CHINWE ADA");
    }
}

// SPDX-License-Identifier: GPL-3.0-or-later

//! The `/` filter: space separated terms that must all match, optionally
//! scoped (`phase:stalled`) or negated (`-phase:passed`); best matches first.

pub const ID: usize = 0;
pub const TITLE: usize = 1;
pub const PHASE: usize = 2;
pub const WORKFLOW: usize = 3;
pub const HOST: usize = 4;
pub const STORE: usize = 5;
const FIELDS: usize = 6;

pub struct Term {
    /// `None` searches every field.
    pub field: Option<usize>,
    /// Lower case.
    pub text: String,
    pub negate: bool,
}

pub fn parse(query: &str) -> Vec<Term> {
    query
        .to_lowercase()
        .split_whitespace()
        .filter_map(|word| {
            let (negate, mut word) = match word.strip_prefix('-') {
                Some(rest) if !rest.is_empty() => (true, rest),
                _ => (false, word),
            };
            let mut field = None;
            if let Some((name, rest)) = word.split_once(':') {
                let known = match name {
                    "id" => Some(ID),
                    "title" => Some(TITLE),
                    "phase" => Some(PHASE),
                    "wf" | "workflow" => Some(WORKFLOW),
                    "host" => Some(HOST),
                    "store" => Some(STORE),
                    _ => None,
                };
                if known.is_some() {
                    (field, word) = (known, rest);
                }
            }
            (!word.is_empty()).then(|| Term {
                field,
                text: word.to_string(),
                negate,
            })
        })
        .collect()
}

impl Term {
    /// Lower is better; `None` is no match. `value` is lower case.
    fn score(&self, field: usize, value: &str) -> Option<usize> {
        if self.field.is_some_and(|f| f != field) {
            return None;
        }
        if value == self.text {
            Some(field)
        } else if value.starts_with(&self.text) {
            Some(FIELDS + field)
        } else if field == TITLE && value.contains(&format!(" {}", self.text)) {
            Some(2 * FIELDS)
        } else {
            value.contains(&self.text).then_some(2 * FIELDS + 1 + field)
        }
    }
}

/// The row's score against every term, or `None` when it is filtered out.
pub fn score(terms: &[Term], fields: &[String; FIELDS]) -> Option<usize> {
    let lower = fields.each_ref().map(|f| f.to_lowercase());
    let mut total = 0;
    for term in terms {
        let best = lower
            .iter()
            .enumerate()
            .filter(|(i, v)| term.field == Some(*i) || !v.is_empty())
            .filter_map(|(i, v)| term.score(i, v))
            .min();
        match (best, term.negate) {
            (Some(_), true) | (None, false) => return None,
            (Some(s), false) => total += s,
            (None, true) => {}
        }
    }
    Some(total)
}

/// `text` split into (piece, matched) for the terms that apply to `field`.
pub fn mark(terms: &[Term], field: usize, text: &str) -> Vec<(String, bool)> {
    let lower = text.to_lowercase();
    let mut marked = vec![false; text.len()];
    // Case folding that changes byte lengths cannot be mapped back.
    if lower.len() == text.len() {
        for term in terms {
            if term.negate || term.field.is_some_and(|f| f != field) {
                continue;
            }
            for (at, found) in lower.match_indices(&term.text) {
                marked[at..at + found.len()].fill(true);
            }
        }
    }
    let mut out: Vec<(String, bool)> = Vec::new();
    for (i, c) in text.char_indices() {
        match out.last_mut() {
            Some((piece, hit)) if *hit == marked[i] => piece.push(c),
            _ => out.push((c.to_string(), marked[i])),
        }
    }
    out
}

/// Subsequence match for the command palette; lower is better.
pub fn fuzzy(query: &str, label: &str) -> Option<usize> {
    let mut chars = label.chars().flat_map(char::to_lowercase).enumerate();
    let (mut first, mut last, mut gaps) = (None, 0, 0);
    for q in query.chars().flat_map(char::to_lowercase) {
        let (i, _) = chars.find(|&(_, c)| c == q)?;
        if first.is_some() {
            gaps += i - last - 1;
        }
        first.get_or_insert(i);
        last = i;
    }
    Some(gaps * 4 + first.unwrap_or(0))
}

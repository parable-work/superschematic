//! Post-execution test-report ingestion and assertion evaluation.
//!
//! Parses declared JUnit XML test reports produced by a task, aggregates
//! pass/fail/error/skip counts and duration into a structured
//! [`TestReportSummary`], and enforces declared `minTests`, `minPassed`, and
//! `forbidSkipPatterns` rules.

use std::collections::BTreeMap;
use std::fs;
use std::path::Path;

use quick_xml::events::{BytesStart, Event};
use quick_xml::Reader;
use regex::Regex;
use serde::{Deserialize, Serialize};
use superschematic_tasks::{has_wildcard, TestReport, TEST_REPORT_JUNIT};

use crate::error::Error;
use crate::host_exec::collect_matching_paths_optional;
use crate::runner::{shell_glob, shell_quote, ARCHIVE_SIZE_MARKER};

/// Stdout marker emitted by [`build_pack_optional_paths_script`] when zero
/// declared report files exist in the pod workspace.
pub(crate) const NO_MATCH_MARKER: &str = "__TASKS_RUNNER_NO_MATCH__";

/// Aggregated test-case counts and duration parsed from one or more test reports.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TestReportSummary {
    pub total: u64,
    pub passed: u64,
    pub failed: u64,
    pub errors: u64,
    pub skipped: u64,
    pub duration_ms: u64,
    pub files_parsed: usize,
}

impl TestReportSummary {
    /// Merges another summary's counts and duration into `self`.
    pub fn merge(&mut self, other: &Self) {
        self.total = self.total.saturating_add(other.total);
        self.passed = self.passed.saturating_add(other.passed);
        self.failed = self.failed.saturating_add(other.failed);
        self.errors = self.errors.saturating_add(other.errors);
        self.skipped = self.skipped.saturating_add(other.skipped);
        self.duration_ms = self.duration_ms.saturating_add(other.duration_ms);
        self.files_parsed = self.files_parsed.saturating_add(other.files_parsed);
    }
}

/// One skipped test case parsed from a JUnit XML report.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SkippedTestCase {
    pub classname: String,
    pub name: String,
    pub message: String,
    pub body: String,
}

impl SkippedTestCase {
    /// Returns a human-readable identifier (`classname::name` or `name`).
    pub fn display_name(&self) -> String {
        if self.classname.is_empty() {
            self.name.clone()
        } else if self.name.is_empty() {
            self.classname.clone()
        } else {
            format!("{}::{}", self.classname, self.name)
        }
    }

    /// Returns the combined skip reason text checked against `forbidSkipPatterns`.
    pub fn reason_text(&self) -> String {
        let msg = self.message.trim();
        let body = self.body.trim();
        match (msg.is_empty(), body.is_empty()) {
            (true, true) => String::new(),
            (false, true) => msg.to_string(),
            (true, false) => body.to_string(),
            (false, false) if msg == body => msg.to_string(),
            (false, false) => format!("{msg}\n{body}"),
        }
    }
}

/// Per-testcase duration and outcome extracted from JUnit XML for dynamic sharding.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ParsedTestCaseTiming {
    pub key: String,
    pub duration_ms: u64,
    pub outcome: String,
}

pub const MAX_REPORTED_TEST_TIMINGS: usize = 2000;

/// Parsed JUnit XML report counts plus individual skipped test cases and timings.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ParsedJunitReport {
    pub summary: TestReportSummary,
    pub skipped_cases: Vec<SkippedTestCase>,
    pub timings: Vec<ParsedTestCaseTiming>,
}

/// Combined result of evaluating all `testReports` declared on a task.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TestReportEvaluation {
    pub summary: TestReportSummary,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub by_format: BTreeMap<String, TestReportSummary>,
    pub violations: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub timings: Vec<ParsedTestCaseTiming>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum CaseOutcome {
    Passed,
    Skipped,
    Failed,
    Errored,
}

impl CaseOutcome {
    fn upgrade(self, next: Self) -> Self {
        let rank = |o: Self| match o {
            Self::Passed => 0,
            Self::Skipped => 1,
            Self::Failed => 2,
            Self::Errored => 3,
        };
        if rank(next) > rank(self) {
            next
        } else {
            self
        }
    }
}

struct ActiveTestCase {
    classname: String,
    name: String,
    duration_ms: u64,
    outcome: CaseOutcome,
    skip_message: String,
    skip_body: String,
    in_skipped: bool,
}

/// Parses one JUnit XML document (`<testsuites>`, `<testsuite>`, `<testcase>`,
/// `<failure>`, `<error>`, `<skipped>`) into a [`ParsedJunitReport`].
pub fn parse_junit_xml(xml: &[u8]) -> Result<ParsedJunitReport, Error> {
    let mut reader = Reader::from_reader(xml);
    reader.config_mut().trim_text(false);

    let mut buf = Vec::new();
    let mut saw_junit_root = false;
    let mut testsuite_depth: usize = 0;
    let mut suite_duration_secs: f64 = 0.0;
    let mut case_duration_secs: f64 = 0.0;
    let mut saw_case_time = false;

    let mut summary = TestReportSummary {
        files_parsed: 1,
        ..TestReportSummary::default()
    };
    let mut skipped_cases = Vec::new();
    let mut timings = Vec::new();
    let mut active_case: Option<ActiveTestCase> = None;

    loop {
        match reader.read_event_into(&mut buf) {
            Ok(Event::Start(ref e)) => {
                handle_start_or_empty(
                    e,
                    false,
                    &mut saw_junit_root,
                    &mut testsuite_depth,
                    &mut suite_duration_secs,
                    &mut case_duration_secs,
                    &mut saw_case_time,
                    &mut summary,
                    &mut skipped_cases,
                    &mut timings,
                    &mut active_case,
                )?;
            }
            Ok(Event::Empty(ref e)) => {
                handle_start_or_empty(
                    e,
                    true,
                    &mut saw_junit_root,
                    &mut testsuite_depth,
                    &mut suite_duration_secs,
                    &mut case_duration_secs,
                    &mut saw_case_time,
                    &mut summary,
                    &mut skipped_cases,
                    &mut timings,
                    &mut active_case,
                )?;
            }
            Ok(Event::End(ref e)) => {
                let qname = e.name();
                match local_tag_name(qname.as_ref()) {
                    b"testsuite" => {
                        testsuite_depth = testsuite_depth.saturating_sub(1);
                    }
                    b"skipped" => {
                        if let Some(ref mut tc) = active_case {
                            tc.in_skipped = false;
                        }
                    }
                    b"testcase" => {
                        if let Some(tc) = active_case.take() {
                            finish_testcase(tc, &mut summary, &mut skipped_cases, &mut timings);
                        }
                    }
                    _ => {}
                }
            }
            Ok(Event::Text(ref e)) => {
                if let Some(ref mut tc) = active_case {
                    if tc.in_skipped {
                        let text = e.decode().map_err(|err| {
                            Error::Execution(format!("invalid JUnit text: {err}"))
                        })?;
                        tc.skip_body.push_str(&text);
                    }
                }
            }
            Ok(Event::CData(ref e)) => {
                if let Some(ref mut tc) = active_case {
                    if tc.in_skipped {
                        tc.skip_body.push_str(&String::from_utf8_lossy(e.as_ref()));
                    }
                }
            }
            Ok(Event::GeneralRef(ref e)) => {
                if let Some(ref mut tc) = active_case {
                    if tc.in_skipped {
                        let resolved = resolve_xml_ref(e)?;
                        tc.skip_body.push_str(&resolved);
                    }
                }
            }
            Ok(Event::Eof) => break,
            Ok(_) => {}
            Err(err) => {
                return Err(Error::Execution(format!(
                    "invalid JUnit XML at byte {}: {err}",
                    reader.error_position()
                )));
            }
        }
        buf.clear();
    }

    if let Some(tc) = active_case.take() {
        finish_testcase(tc, &mut summary, &mut skipped_cases, &mut timings);
    }

    if !saw_junit_root {
        return Err(Error::Execution(
            "XML document has no <testsuites>, <testsuite>, or <testcase> element".into(),
        ));
    }

    let total_secs = if saw_case_time && case_duration_secs > 0.0 {
        case_duration_secs
    } else if suite_duration_secs > 0.0 {
        suite_duration_secs
    } else {
        case_duration_secs
    };
    summary.duration_ms = secs_to_ms(total_secs);

    Ok(ParsedJunitReport {
        summary,
        skipped_cases,
        timings,
    })
}

#[allow(clippy::too_many_arguments)]
fn handle_start_or_empty(
    e: &BytesStart<'_>,
    is_empty: bool,
    saw_junit_root: &mut bool,
    testsuite_depth: &mut usize,
    suite_duration_secs: &mut f64,
    case_duration_secs: &mut f64,
    saw_case_time: &mut bool,
    summary: &mut TestReportSummary,
    skipped_cases: &mut Vec<SkippedTestCase>,
    timings: &mut Vec<ParsedTestCaseTiming>,
    active_case: &mut Option<ActiveTestCase>,
) -> Result<(), Error> {
    let qname = e.name();
    match local_tag_name(qname.as_ref()) {
        b"testsuites" => {
            *saw_junit_root = true;
        }
        b"testsuite" => {
            *saw_junit_root = true;
            if *testsuite_depth == 0 {
                if let Some(t) = parse_time_attr(e)? {
                    *suite_duration_secs += t;
                }
            }
            if !is_empty {
                *testsuite_depth += 1;
            }
        }
        b"testcase" => {
            *saw_junit_root = true;
            if let Some(prev) = active_case.take() {
                finish_testcase(prev, summary, skipped_cases, timings);
            }
            let classname = attr_string(e, b"classname")?.unwrap_or_default();
            let name = attr_string(e, b"name")?.unwrap_or_default();
            let duration_ms = match parse_time_attr(e)? {
                Some(t) => {
                    *case_duration_secs += t;
                    *saw_case_time = true;
                    secs_to_ms(t)
                }
                None => 0,
            };
            let tc = ActiveTestCase {
                classname,
                name,
                duration_ms,
                outcome: CaseOutcome::Passed,
                skip_message: String::new(),
                skip_body: String::new(),
                in_skipped: false,
            };
            if is_empty {
                finish_testcase(tc, summary, skipped_cases, timings);
            } else {
                *active_case = Some(tc);
            }
        }
        b"failure" => {
            if let Some(ref mut tc) = active_case {
                tc.outcome = tc.outcome.upgrade(CaseOutcome::Failed);
            }
        }
        b"error" => {
            if let Some(ref mut tc) = active_case {
                tc.outcome = tc.outcome.upgrade(CaseOutcome::Errored);
            }
        }
        b"skipped" => {
            if let Some(ref mut tc) = active_case {
                tc.outcome = tc.outcome.upgrade(CaseOutcome::Skipped);
                if let Some(msg) = attr_string(e, b"message")? {
                    if tc.skip_message.is_empty() {
                        tc.skip_message = msg;
                    }
                }
                if !is_empty {
                    tc.in_skipped = true;
                }
            }
        }
        _ => {}
    }
    Ok(())
}

fn finish_testcase(
    tc: ActiveTestCase,
    summary: &mut TestReportSummary,
    skipped_cases: &mut Vec<SkippedTestCase>,
    timings: &mut Vec<ParsedTestCaseTiming>,
) {
    summary.total = summary.total.saturating_add(1);
    let outcome_str = match tc.outcome {
        CaseOutcome::Passed => {
            summary.passed = summary.passed.saturating_add(1);
            "passed"
        }
        CaseOutcome::Failed => {
            summary.failed = summary.failed.saturating_add(1);
            "failed"
        }
        CaseOutcome::Errored => {
            summary.errors = summary.errors.saturating_add(1);
            "errored"
        }
        CaseOutcome::Skipped => {
            summary.skipped = summary.skipped.saturating_add(1);
            "skipped"
        }
    };
    if timings.len() < MAX_REPORTED_TEST_TIMINGS {
        let key = if tc.classname.is_empty() {
            tc.name.clone()
        } else if tc.name.is_empty() {
            tc.classname.clone()
        } else {
            format!("{}::{}", tc.classname, tc.name)
        };
        let key: String = key.chars().take(512).collect();
        if !key.is_empty() {
            timings.push(ParsedTestCaseTiming {
                key,
                duration_ms: tc.duration_ms.min(86_400_000),
                outcome: outcome_str.to_owned(),
            });
        }
    }
    if tc.outcome == CaseOutcome::Skipped {
        skipped_cases.push(SkippedTestCase {
            classname: tc.classname,
            name: tc.name,
            message: tc.skip_message,
            body: tc.skip_body,
        });
    }
}

fn local_tag_name(raw: &[u8]) -> &[u8] {
    match raw.iter().rposition(|&b| b == b':') {
        Some(pos) => &raw[pos + 1..],
        None => raw,
    }
}

fn attr_string(e: &BytesStart<'_>, target: &[u8]) -> Result<Option<String>, Error> {
    for attr in e.attributes().with_checks(false) {
        let attr =
            attr.map_err(|err| Error::Execution(format!("invalid JUnit attribute: {err}")))?;
        if local_tag_name(attr.key.as_ref()) == target {
            let val = attr
                .normalized_value(quick_xml::XmlVersion::Implicit1_0)
                .map_err(|err| Error::Execution(format!("invalid JUnit attribute value: {err}")))?;
            return Ok(Some(val.into_owned()));
        }
    }
    Ok(None)
}

fn parse_time_attr(e: &BytesStart<'_>) -> Result<Option<f64>, Error> {
    let Some(raw) = attr_string(e, b"time")? else {
        return Ok(None);
    };
    let cleaned = raw.trim().replace(',', "");
    if cleaned.is_empty() {
        return Ok(None);
    }
    match cleaned.parse::<f64>() {
        Ok(secs) if secs.is_finite() && secs >= 0.0 => Ok(Some(secs)),
        _ => Ok(None),
    }
}

fn resolve_xml_ref(e: &quick_xml::events::BytesRef<'_>) -> Result<String, Error> {
    if let Some(ch) = e
        .resolve_char_ref()
        .map_err(|err| Error::Execution(format!("invalid JUnit char reference: {err}")))?
    {
        return Ok(ch.to_string());
    }
    let name = e
        .decode()
        .map_err(|err| Error::Execution(format!("invalid JUnit entity reference: {err}")))?;
    let resolved = match name.as_ref() {
        "lt" => "<",
        "gt" => ">",
        "amp" => "&",
        "quot" => "\"",
        "apos" => "'",
        other => return Ok(format!("&{other};")),
    };
    Ok(resolved.to_string())
}

fn secs_to_ms(secs: f64) -> u64 {
    if !secs.is_finite() || secs <= 0.0 {
        return 0;
    }
    let ms = (secs * 1000.0).round();
    if ms >= u64::MAX as f64 {
        u64::MAX
    } else {
        ms as u64
    }
}

/// Evaluates all declared `testReports` against files located under `root`.
///
/// Missing files, malformed XML, or failed `minTests` / `minPassed` /
/// `forbidSkipPatterns` assertions are recorded in
/// [`TestReportEvaluation::violations`] so callers can fail the check with a
/// clear diagnostic rather than aborting as an internal runner error.
pub fn evaluate_test_reports_in_dir(
    root: &Path,
    specs: &[TestReport],
) -> Result<TestReportEvaluation, Error> {
    let mut eval = TestReportEvaluation::default();
    for spec in specs {
        if spec.format != TEST_REPORT_JUNIT {
            eval.violations.push(format!(
                "test report (paths={:?}): unsupported format {:?}",
                spec.paths, spec.format
            ));
            continue;
        }

        let mut compiled_patterns: Vec<(&str, Regex)> =
            Vec::with_capacity(spec.forbid_skip_patterns.len());
        let mut regex_failed = false;
        for pat in &spec.forbid_skip_patterns {
            match Regex::new(pat) {
                Ok(re) => compiled_patterns.push((pat.as_str(), re)),
                Err(err) => {
                    eval.violations.push(format!(
                        "test report (junit, paths={:?}): invalid forbidSkipPatterns regex {pat:?}: {err}",
                        spec.paths
                    ));
                    regex_failed = true;
                }
            }
        }
        if regex_failed {
            continue;
        }

        let matched = if root.is_dir() {
            collect_matching_paths_optional(root, &spec.paths)?
        } else {
            Vec::new()
        };
        if matched.is_empty() {
            eval.violations.push(format!(
                "test report (junit, paths={:?}): matched no report files",
                spec.paths
            ));
            continue;
        }

        let mut spec_summary = TestReportSummary::default();
        let mut spec_skips: Vec<(String, SkippedTestCase)> = Vec::new();
        for rel in &matched {
            let full = root.join(rel);
            let bytes = match fs::read(&full) {
                Ok(b) => b,
                Err(err) => {
                    eval.violations.push(format!(
                        "test report (junit, file {rel:?}): failed to read: {err}"
                    ));
                    continue;
                }
            };
            match parse_junit_xml(&bytes) {
                Ok(parsed) => {
                    spec_summary.merge(&parsed.summary);
                    for sk in parsed.skipped_cases {
                        spec_skips.push((rel.clone(), sk));
                    }
                    let remaining = MAX_REPORTED_TEST_TIMINGS.saturating_sub(eval.timings.len());
                    if remaining > 0 {
                        eval.timings
                            .extend(parsed.timings.into_iter().take(remaining));
                    }
                }
                Err(err) => {
                    eval.violations.push(format!(
                        "test report (junit, file {rel:?}): failed to parse JUnit XML: {err}"
                    ));
                }
            }
        }

        eval.summary.merge(&spec_summary);
        if spec_summary.files_parsed > 0 {
            eval.by_format
                .entry(spec.format.clone())
                .or_default()
                .merge(&spec_summary);
        }

        if spec.min_tests > 0 && spec_summary.total < spec.min_tests {
            eval.violations.push(format!(
                "test report (junit, paths={:?}): total tests {} < minTests {} (passed={}, failed={}, errors={}, skipped={})",
                spec.paths,
                spec_summary.total,
                spec.min_tests,
                spec_summary.passed,
                spec_summary.failed,
                spec_summary.errors,
                spec_summary.skipped,
            ));
        }
        if spec.min_passed > 0 && spec_summary.passed < spec.min_passed {
            eval.violations.push(format!(
                "test report (junit, paths={:?}): passed tests {} < minPassed {} (total={}, failed={}, errors={}, skipped={})",
                spec.paths,
                spec_summary.passed,
                spec.min_passed,
                spec_summary.total,
                spec_summary.failed,
                spec_summary.errors,
                spec_summary.skipped,
            ));
        }
        for (rel, sk) in &spec_skips {
            let reason = sk.reason_text();
            for (pat_str, re) in &compiled_patterns {
                if re.is_match(&reason) {
                    eval.violations.push(format!(
                        "test report (junit, file {rel:?}): skipped test {:?} matched forbidden skip pattern {pat_str:?} (reason: {:?})",
                        sk.display_name(),
                        reason,
                    ));
                    break;
                }
            }
        }
    }
    Ok(eval)
}

/// Formats a concise structured summary line (plus any assertion violations)
/// appended to a check's reported summary.
pub fn format_test_report_summary(eval: &TestReportEvaluation) -> String {
    let s = &eval.summary;
    let mut lines = vec![format!(
        "test_reports: total={} passed={} failed={} errors={} skipped={} duration_ms={} files={}",
        s.total, s.passed, s.failed, s.errors, s.skipped, s.duration_ms, s.files_parsed
    )];
    for v in &eval.violations {
        lines.push(format!("test_report_violation: {v}"));
    }
    lines.join("\n")
}

/// Builds a shell script that packs any matching files under `$WS/repo` into
/// `$WS/<remote_rel>`. Unlike `build_pack_paths_script`, exits 0 and emits
/// [`NO_MATCH_MARKER`] when zero paths match so callers can surface a clean
/// missing-report assertion violation.
pub fn build_pack_optional_paths_script(remote_rel: &str, paths: &[String]) -> String {
    let any_glob = paths.iter().any(|p| has_wildcard(p));
    let rel_q = shell_quote(remote_rel);
    let size_suffix =
        format!("sz=$(wc -c < \"$WS/\"{rel_q} | tr -d ' '); echo \"{ARCHIVE_SIZE_MARKER}$sz\"");
    if any_glob {
        let globs = paths
            .iter()
            .map(|p| shell_glob(p))
            .collect::<Vec<_>>()
            .join(" ");
        format!(
            "set -e; WS=\"$PWD\"; cd \"$WS/repo\"; bash -e -c {} _ \"$WS/{}\"",
            shell_quote(&format!(
                "shopt -s nullglob dotglob; shopt -s globstar 2>/dev/null || true; existing=(); \
                 for p in {globs}; do if [ -e \"$p\" ] || [ -L \"$p\" ]; then existing+=(\"$p\"); fi; done; \
                 if [ \"${{#existing[@]}}\" -eq 0 ]; then echo \"{NO_MATCH_MARKER}\"; exit 0; fi; \
                 tar -czf \"$1\" -- \"${{existing[@]}}\"; \
                 sz=$(wc -c < \"$1\" | tr -d ' '); echo \"{ARCHIVE_SIZE_MARKER}$sz\""
            )),
            remote_rel
        )
    } else {
        let args = paths
            .iter()
            .map(|p| shell_quote(p))
            .collect::<Vec<_>>()
            .join(" ");
        format!(
            "set -e; WS=\"$PWD\"; cd \"$WS/repo\"; set -- {args}; found=0; \
             for p in \"$@\"; do if [ -e \"$p\" ] || [ -L \"$p\" ]; then set -- \"$@\" \"$p\"; found=1; fi; shift; done; \
             if [ \"$found\" -eq 0 ]; then echo \"{NO_MATCH_MARKER}\"; exit 0; fi; \
             tar -czf \"$WS/\"{rel_q} -- \"$@\"; {size_suffix}"
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parse_junit_xml_extracts_per_testcase_timings_and_outcomes() {
        let xml = br#"<testsuite name="ponder" tests="3">
            <testcase classname="specs/a.spec.ts" name="loads dashboard" time="1.250" />
            <testcase classname="specs/b.spec.ts" name="handles error" time="0.500"><failure message="boom"/></testcase>
            <testcase classname="" name="standalone" time="2.0"><skipped message="env"/></testcase>
        </testsuite>"#;
        let parsed = parse_junit_xml(xml).unwrap();
        assert_eq!(parsed.summary.total, 3);
        assert_eq!(parsed.summary.passed, 1);
        assert_eq!(parsed.summary.failed, 1);
        assert_eq!(parsed.summary.skipped, 1);
        assert_eq!(parsed.timings.len(), 3);
        assert_eq!(parsed.timings[0].key, "specs/a.spec.ts::loads dashboard");
        assert_eq!(parsed.timings[0].duration_ms, 1250);
        assert_eq!(parsed.timings[0].outcome, "passed");
        assert_eq!(parsed.timings[1].key, "specs/b.spec.ts::handles error");
        assert_eq!(parsed.timings[1].duration_ms, 500);
        assert_eq!(parsed.timings[1].outcome, "failed");
        assert_eq!(parsed.timings[2].key, "standalone");
        assert_eq!(parsed.timings[2].duration_ms, 2000);
        assert_eq!(parsed.timings[2].outcome, "skipped");
    }
}

//! The file of an import (#820), read as it arrives and kept in parts.
//!
//! A file is CSV (RFC 4180: a header row, then a record a row, a cell
//! quoted when it holds a comma, a quote or a line end) or NDJSON (an
//! object a line, as a generated export writes them), in UTF-8, with or
//! without a byte order mark. [`FileReader`] takes it a chunk at a time and
//! hands out its records, so no more than a record and a part of the file
//! is held at once, and refuses a file it cannot read, one with a byte of
//! another encoding, and one past the importer's limits, naming the line. A
//! record it can tell apart and not read, one of too many cells or that is
//! no JSON object, is a record with why: its line is refused, and the ones
//! after it go on.
//!
//! A part is what the worker reads: a line of the file's header, then a
//! line a record, with the number the record's first line has in the file.
//! The TypeScript and Go runtimes write and read the same parts, and
//! `testdata/import_files_parity.json` holds the files the three are tested
//! with.

use std::collections::HashSet;
use std::fmt;

use serde::de::{Deserializer, IgnoredAny, MapAccess, Visitor};
use serde::Deserialize;
use serde_json::Value;

/// What a file may hold (`importplan.Importer`).
#[derive(Clone, Copy, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub(super) struct FileLimits {
    pub max_bytes: u64,
    pub max_lines: usize,
    pub max_line_bytes: usize,
}

/// The most columns a file may name.
const MAX_COLUMNS: usize = 1000;

/// A record of the file: its line, and what it holds.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct Record {
    pub n: usize,
    pub held: Held,
}

/// What a record holds.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) enum Held {
    /// Its cells, in the header's order.
    Cells(Vec<String>),
    /// The JSON text of the object it is.
    Object(String),
    /// Why it is refused.
    Refused(String),
}

impl Record {
    /// The record as a line of a part.
    fn line(&self) -> String {
        let n = self.n;
        match &self.held {
            Held::Cells(cells) => {
                let cells: Vec<String> = cells.iter().map(|cell| quoted(cell)).collect();
                format!("{{\"n\":{n},\"c\":[{}]}}\n", cells.join(","))
            }
            Held::Object(text) => format!("{{\"n\":{n},\"o\":{text}}}\n"),
            Held::Refused(why) => format!("{{\"n\":{n},\"e\":{}}}\n", quoted(why)),
        }
    }
}

/// Why a file is refused: a rule and a message, at the input's file member.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct FileError {
    pub validator: &'static str,
    pub message: String,
}

fn refuse(validator: &'static str, message: String) -> FileError {
    FileError { validator, message }
}

/// The form a file is in.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum Format {
    Csv,
    Ndjson,
}

/// The format a file's name says, or none.
pub(super) fn format_of(file_name: &str) -> Option<Format> {
    let name = file_name.to_lowercase();
    if name.ends_with(".csv") {
        Some(Format::Csv)
    } else if name.ends_with(".ndjson") || name.ends_with(".jsonl") {
        Some(Format::Ndjson)
    } else {
        None
    }
}

const BYTE_ORDER_MARK: [u8; 3] = [0xef, 0xbb, 0xbf];

/// Where the reader is in a CSV record.
#[derive(Clone, Copy, PartialEq, Eq)]
enum At {
    /// At a cell's start.
    Start,
    /// In a bare cell.
    Bare,
    /// In a quoted cell.
    Quoted,
    /// Past a quote in a quoted cell.
    Quote,
    /// Past a closing quote's carriage return, which only a line end
    /// follows.
    Return,
}

/// Reads a file a chunk at a time.
pub(super) struct FileReader {
    pub format: Format,
    limits: FileLimits,
    /// A CSV file's columns, once its header is read; for NDJSON, each
    /// member its objects name, in the order met.
    pub columns: Vec<String>,
    named: HashSet<String>,
    /// How many records the file holds, its header aside.
    pub lines: usize,
    bytes: u64,
    held: Vec<u8>,
    at: At,
    /// The line the next byte is on.
    line: usize,
    /// The line the record began on.
    began: usize,
    header: bool,
    /// How much of a byte order mark the file has begun with.
    mark: usize,
    ended: bool,
}

impl FileReader {
    pub fn new(format: Format, limits: FileLimits) -> Self {
        Self {
            format,
            limits,
            columns: Vec::new(),
            named: HashSet::new(),
            lines: 0,
            bytes: 0,
            held: Vec::new(),
            at: At::Start,
            line: 1,
            began: 1,
            header: false,
            mark: 0,
            ended: false,
        }
    }

    /// Takes the next bytes, and adds each record that ends in them to
    /// `out`.
    pub fn read(&mut self, chunk: &[u8], out: &mut Vec<Record>) -> Result<(), FileError> {
        self.bytes += chunk.len() as u64;
        if self.bytes > self.limits.max_bytes {
            return Err(refuse(
                "uploadMaxBytes",
                format!("file is over the {} bytes allowed", self.limits.max_bytes),
            ));
        }
        for &byte in chunk {
            // A byte order mark says how the file is written, and is none
            // of it.
            if self.mark < BYTE_ORDER_MARK.len() {
                if byte == BYTE_ORDER_MARK[self.mark] {
                    self.mark += 1;
                    continue;
                }
                self.unmark()?;
            }
            if byte == b'\n' && self.at != At::Quoted {
                self.end(out)?;
                self.line += 1;
                self.began = self.line;
            } else {
                self.keep(byte)?;
            }
        }
        Ok(())
    }

    /// Ends the file, and adds its last record to `out`.
    pub fn close(&mut self, out: &mut Vec<Record>) -> Result<(), FileError> {
        if self.mark < BYTE_ORDER_MARK.len() {
            self.unmark()?;
        }
        if self.at == At::Quoted {
            return Err(refuse(
                "importCsv",
                format!("line {} opens a quote that is not closed", self.began),
            ));
        }
        self.end(out)?;
        if self.format == Format::Csv && !self.header {
            return Err(refuse(
                "importHeader",
                "the file has no header row".to_owned(),
            ));
        }
        Ok(())
    }

    /// Keeps the bytes that began as a byte order mark does.
    fn unmark(&mut self) -> Result<(), FileError> {
        let held = &BYTE_ORDER_MARK[..self.mark];
        self.mark = BYTE_ORDER_MARK.len();
        held.iter().try_for_each(|&byte| self.keep(byte))
    }

    fn keep(&mut self, byte: u8) -> Result<(), FileError> {
        if byte == 0 {
            return Err(not_text(self.line));
        }
        if self.format == Format::Csv {
            self.step(byte)?;
        }
        if byte == b'\n' {
            self.line += 1;
        }
        if self.held.len() == self.limits.max_line_bytes {
            return Err(refuse(
                "importMaxLineBytes",
                format!(
                    "line {} is over the {} bytes allowed",
                    self.began, self.limits.max_line_bytes
                ),
            ));
        }
        self.held.push(byte);
        Ok(())
    }

    fn step(&mut self, byte: u8) -> Result<(), FileError> {
        self.at = match (self.at, byte) {
            (At::Start, b'"') | (At::Quote, b'"') => At::Quoted,
            (At::Start | At::Bare | At::Quote, b',') => At::Start,
            (At::Start | At::Bare, _) => At::Bare,
            (At::Quoted, b'"') => At::Quote,
            (At::Quoted, _) => At::Quoted,
            (At::Quote, b'\r') => At::Return,
            (At::Quote | At::Return, _) => {
                return Err(refuse(
                    "importCsv",
                    format!("line {} has text after a closing quote", self.began),
                ))
            }
        };
        Ok(())
    }

    /// The end of a record.
    fn end(&mut self, out: &mut Vec<Record>) -> Result<(), FileError> {
        let (held, n) = (std::mem::take(&mut self.held), self.began);
        self.at = At::Start;
        let text = std::str::from_utf8(&held).map_err(|_| not_text(n))?;
        let text = text.strip_suffix('\r').unwrap_or(text);
        if text.is_empty() || (self.format == Format::Ndjson && text.trim().is_empty()) {
            return Ok(());
        }
        if self.format == Format::Csv && !self.header {
            self.header = true;
            return self.names(&cells_of(text));
        }
        let held = if self.format == Format::Csv {
            let cells = cells_of(text);
            if cells.len() == self.columns.len() {
                Held::Cells(cells)
            } else {
                Held::Refused(format!(
                    "the line has {} cells, and the header {}",
                    cells.len(),
                    self.columns.len()
                ))
            }
        } else {
            match self.object(n, text)? {
                Some(held) => held,
                None => return Ok(()),
            }
        };
        self.lines += 1;
        if self.lines > self.limits.max_lines {
            return Err(refuse(
                "importMaxLines",
                format!(
                    "file holds more than the {} lines allowed",
                    self.limits.max_lines
                ),
            ));
        }
        out.push(Record { n, held });
        Ok(())
    }

    fn names(&mut self, cells: &[String]) -> Result<(), FileError> {
        if cells.len() > MAX_COLUMNS {
            return Err(refuse(
                "importHeader",
                format!("the header names more than the {MAX_COLUMNS} columns allowed"),
            ));
        }
        for (i, cell) in cells.iter().enumerate() {
            let name = cell.trim();
            if name.is_empty() {
                return Err(refuse(
                    "importHeader",
                    format!("column {} of the header has no name", i + 1),
                ));
            }
            if !self.named.insert(name.to_owned()) {
                return Err(refuse(
                    "importHeader",
                    format!("the header names {} twice", quoted(name)),
                ));
            }
            self.columns.push(name.to_owned());
        }
        Ok(())
    }

    /// What a line of NDJSON holds, or none for the line that ends an
    /// export.
    fn object(&mut self, n: usize, text: &str) -> Result<Option<Held>, FileError> {
        let read: Result<Members<IgnoredAny>, _> = serde_json::from_str(text);
        if self.ended {
            return Err(refuse(
                "importEnd",
                format!("line {n} follows the line that ends the file"),
            ));
        }
        let Ok(Members(members)) = read else {
            return Ok(Some(Held::Refused("the line is no JSON object".to_owned())));
        };
        let mut names: Vec<String> = Vec::with_capacity(members.len());
        let mut seen = HashSet::new();
        for (name, _) in members {
            if seen.insert(name.clone()) {
                names.push(name);
            }
        }
        match names.as_slice() {
            [only] if only == "$error" => {
                return Err(refuse(
                    "importEnd",
                    "the file ends in an error: the export that wrote it did not finish".to_owned(),
                ))
            }
            [only] if only == "$end" => {
                let end: Value = serde_json::from_str(text).unwrap_or_default();
                let rows = end["$end"]["rows"].as_f64();
                if rows != Some(self.lines as f64) {
                    let said = rows.map_or("an unknown number of".to_owned(), number_text);
                    return Err(refuse(
                        "importEnd",
                        format!(
                            "the file says it holds {said} rows, and holds {}",
                            self.lines
                        ),
                    ));
                }
                self.ended = true;
                return Ok(None);
            }
            _ => {}
        }
        for name in names {
            if self.named.contains(&name) {
                continue;
            }
            if self.columns.len() == MAX_COLUMNS {
                return Err(refuse(
                    "importHeader",
                    format!("the file names more than the {MAX_COLUMNS} columns allowed"),
                ));
            }
            self.named.insert(name.clone());
            self.columns.push(name);
        }
        Ok(Some(Held::Object(text.to_owned())))
    }
}

fn not_text(line: usize) -> FileError {
    refuse("importText", format!("line {line} is not UTF-8 text"))
}

/// The members of a JSON object in the order it names them.
pub(super) struct Members<T>(pub Vec<(String, T)>);

impl<'de, T: Deserialize<'de>> Deserialize<'de> for Members<T> {
    fn deserialize<D: Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct Each<T>(std::marker::PhantomData<T>);
        impl<'de, T: Deserialize<'de>> Visitor<'de> for Each<T> {
            type Value = Members<T>;
            fn expecting(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
                f.write_str("a JSON object")
            }
            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut members = Vec::new();
                while let Some(member) = map.next_entry()? {
                    members.push(member);
                }
                Ok(Members(members))
            }
        }
        deserializer.deserialize_map(Each(std::marker::PhantomData))
    }
}

/// `text` as a JSON string.
pub(super) fn quoted(text: &str) -> String {
    Value::from(text).to_string()
}

/// A number as JSON writes it.
pub(super) fn number_text(value: f64) -> String {
    number_of(value).to_string()
}

/// A number, a whole one as JSON's integers.
pub(super) fn number_of(value: f64) -> Value {
    if value == value.trunc() && value.abs() < 1e15 {
        Value::from(value as i64)
    } else {
        Value::from(value)
    }
}

/// A record's cells. Its quotes are whole: the reader checked them.
fn cells_of(text: &str) -> Vec<String> {
    let mut cells = Vec::new();
    let mut rest = text;
    loop {
        if let Some(mut quoted) = rest.strip_prefix('"') {
            let mut cell = String::new();
            loop {
                let Some(close) = quoted.find('"') else {
                    cell.push_str(quoted);
                    cells.push(cell);
                    return cells;
                };
                cell.push_str(&quoted[..close]);
                quoted = &quoted[close + 1..];
                match quoted.strip_prefix('"') {
                    Some(more) => {
                        cell.push('"');
                        quoted = more;
                    }
                    None => break,
                }
            }
            cells.push(cell);
            rest = quoted;
        } else {
            let end = rest.find(',').unwrap_or(rest.len());
            cells.push(rest[..end].to_owned());
            rest = &rest[end..];
        }
        match rest.strip_prefix(',') {
            Some(more) => rest = more,
            None => return cells,
        }
    }
}

/// The records a part holds at most.
const PART_LINES: usize = 500;
/// The bytes a part holds at most, a record of more being one of its own.
const PART_BYTES: usize = 1 << 20;

/// Gathers a file's records into parts.
#[derive(Default)]
pub(super) struct FileParts {
    held: String,
    lines: usize,
    bytes: usize,
}

impl FileParts {
    /// Adds a record, and answers the part it fills. `header` are the
    /// file's columns, none for NDJSON, whose objects name theirs.
    pub fn add(&mut self, record: &Record, header: &[String]) -> Option<String> {
        if self.lines == 0 {
            let names: Vec<String> = header.iter().map(|name| quoted(name)).collect();
            self.held
                .push_str(&format!("{{\"header\":[{}]}}\n", names.join(",")));
        }
        let line = record.line();
        self.held.push_str(&line);
        self.lines += 1;
        self.bytes += line.len();
        if self.lines >= PART_LINES || self.bytes >= PART_BYTES {
            return self.take();
        }
        None
    }

    /// The part gathered so far, or none.
    pub fn take(&mut self) -> Option<String> {
        if self.lines == 0 {
            return None;
        }
        (self.lines, self.bytes) = (0, 0);
        Some(std::mem::take(&mut self.held))
    }
}

#[derive(Deserialize)]
struct PartHeader {
    header: Vec<String>,
}

#[derive(Deserialize)]
struct PartLine {
    n: usize,
    c: Option<Vec<String>>,
    o: Option<Value>,
    e: Option<String>,
}

/// A record as the worker reads it of a part.
pub(super) struct Kept {
    pub n: usize,
    pub held: KeptAs,
}

/// What a record of a part holds.
pub(super) enum KeptAs {
    Cells(Vec<String>),
    Object(Value),
    Refused(String),
}

/// A part as the worker reads it: its header, and its records.
pub(super) fn part_of(text: &[u8]) -> Result<(Vec<String>, Vec<Kept>), serde_json::Error> {
    let mut lines = text
        .split(|&byte| byte == b'\n')
        .filter(|line| !line.is_empty());
    let first: PartHeader = serde_json::from_slice(lines.next().unwrap_or_default())?;
    let records = lines
        .map(|line| {
            let read: PartLine = serde_json::from_slice(line)?;
            let held = match (read.e, read.c) {
                (Some(why), _) => KeptAs::Refused(why),
                (None, Some(cells)) => KeptAs::Cells(cells),
                (None, None) => KeptAs::Object(read.o.unwrap_or_default()),
            };
            Ok(Kept { n: read.n, held })
        })
        .collect::<Result<_, serde_json::Error>>()?;
    Ok((first.header, records))
}

#[cfg(test)]
mod tests {
    use base64::Engine;

    use super::*;

    #[derive(Deserialize)]
    struct Corpus {
        limits: FileLimits,
        files: Vec<File>,
    }

    #[derive(Deserialize)]
    struct File {
        name: String,
        format: String,
        #[serde(default)]
        text: String,
        base64: Option<String>,
        limits: Option<FileLimits>,
        #[serde(default)]
        columns: Vec<String>,
        #[serde(default)]
        records: Vec<Value>,
        refused: Option<Refused>,
    }

    #[derive(Deserialize)]
    struct Refused {
        validator: String,
        message: String,
    }

    fn read(
        reader: &mut FileReader,
        text: &[u8],
        size: usize,
        out: &mut Vec<Record>,
    ) -> Result<(), FileError> {
        for chunk in text.chunks(size) {
            reader.read(chunk, out)?;
        }
        reader.close(out)
    }

    /// The files the three runtimes read alike.
    #[test]
    fn files_are_read_as_the_other_runtimes_read_them() {
        let path = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../testdata/import_files_parity.json"
        );
        let corpus: Corpus = serde_json::from_str(&std::fs::read_to_string(path).unwrap()).unwrap();
        assert!(!corpus.files.is_empty());
        for file in &corpus.files {
            for size in [1, 3, 1 << 16] {
                let name = format!("{}, {size} bytes at a time", file.name);
                let text = match &file.base64 {
                    Some(text) => base64::engine::general_purpose::STANDARD
                        .decode(text)
                        .unwrap(),
                    None => file.text.clone().into_bytes(),
                };
                let format = if file.format == "csv" {
                    Format::Csv
                } else {
                    Format::Ndjson
                };
                let mut reader = FileReader::new(format, file.limits.unwrap_or(corpus.limits));
                let mut records = Vec::new();
                let outcome = read(&mut reader, &text, size, &mut records);
                if let Some(refused) = &file.refused {
                    let err = outcome.expect_err(&name);
                    assert_eq!(
                        (err.validator, &err.message),
                        (refused.validator.as_str(), &refused.message),
                        "{name}"
                    );
                    continue;
                }
                assert_eq!(outcome, Ok(()), "{name}");
                let held: Vec<Value> = records
                    .iter()
                    .map(|record| serde_json::from_str(&record.line()).unwrap())
                    .collect();
                assert_eq!(held, file.records, "{name}");
                assert_eq!(reader.columns, file.columns, "{name}");
                assert_eq!(reader.lines, records.len(), "{name}");
            }
        }
    }

    #[test]
    fn a_part_holds_a_bounded_number_of_records_and_the_header() {
        let mut parts = FileParts::default();
        let header = ["a".to_owned()];
        let mut kept = Vec::new();
        for n in 2..1303 {
            let record = Record {
                n,
                held: Held::Cells(vec![n.to_string()]),
            };
            kept.extend(parts.add(&record, &header));
        }
        kept.extend(parts.take());
        assert!(parts.take().is_none());
        let mut n = 2;
        for (part, want) in kept.iter().zip([500, 500, 301]) {
            let (names, records) = part_of(part.as_bytes()).unwrap();
            assert_eq!((names.as_slice(), records.len()), (&header[..], want));
            for record in records {
                let KeptAs::Cells(cells) = record.held else {
                    panic!("line {n} holds no cells")
                };
                assert_eq!((record.n, cells), (n, vec![n.to_string()]));
                n += 1;
            }
        }
        assert_eq!((kept.len(), n), (3, 1303));
    }

    #[test]
    fn a_files_name_says_its_format() {
        for (name, want) in [
            ("a.CSV", Some(Format::Csv)),
            ("b.ndjson", Some(Format::Ndjson)),
            ("c.jsonl", Some(Format::Ndjson)),
            ("d.xlsx", None),
            ("csv", None),
        ] {
            assert_eq!(format_of(name), want, "{name}");
        }
    }
}

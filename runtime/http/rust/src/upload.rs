//! A multipart file upload input (D81). An operation whose input type has file
//! fields (`FileUpload<C>`, or a file-upload scalar) takes its body as
//! `multipart/form-data`: each file in a part named as its field, and the
//! input's other fields as JSON in the `data` part. A JSON body, with no file,
//! is read as any input is. The route checks the files first, in the input's
//! field order: a required one missing, one over its limit, one whose
//! `Content-Type` or filename extension its field does not admit. A refused
//! file is a refused input (D42): 400 `bad_request`,
//! `"Request body does not match the declared input"`, reason
//! `"validation failed"`, and the file's error at its field in `errors`. Then
//! the JSON fields are parsed and validated as a JSON body's are, the file
//! fields set aside.

#[cfg(feature = "server")]
use axum::extract::{FromRequest, Multipart};
use bytes::Bytes;
use http::header::CONTENT_TYPE;
use http::HeaderMap;
use serde::de::DeserializeOwned;
use serde_json::{Map, Value};
use std::collections::HashMap;

use crate::body::json_body_bytes;
use crate::operation::input_refusal;
use crate::schema::{Entry, ParseError, UnknownFields, ValidationError, ValidationErrors};
use crate::{ApiError, ObjectPrepare};

/// The detail of a body that is neither `multipart/form-data` nor JSON.
pub const BODY_NOT_MULTIPART: &str = "Request body is not multipart/form-data";

/// The part that holds the input's JSON fields.
pub const DATA_PART: &str = "data";

/// The media type a file part without a `Content-Type` has (RFC 7578, section 4.4).
pub const DEFAULT_PART_CONTENT_TYPE: &str = "application/octet-stream";

/// The most parts a multipart body may hold, matching Go's `ReadForm` and TypeScript.
pub const MAX_MULTIPART_PARTS: usize = 1000;

/// The most header lines a body's file parts may hold in all.
pub const MAX_MULTIPART_HEADER_LINES: usize = 10_000;

/// The most bytes a body's part headers may hold in all (10 MiB).
pub const MAX_MULTIPART_HEADER_BYTES: usize = 10 << 20;

/// One uploaded file of a multipart input (D81).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct UploadedFile {
    pub filename: String,
    pub content_type: String,
    pub bytes: Bytes,
}

impl UploadedFile {
    /// Creates an uploaded file from its filename, content type and raw bytes.
    pub fn new(
        filename: impl Into<String>,
        content_type: impl Into<String>,
        bytes: impl Into<Bytes>,
    ) -> Self {
        Self {
            filename: filename.into(),
            content_type: content_type.into(),
            bytes: bytes.into(),
        }
    }

    /// The size of the uploaded file in bytes.
    pub fn size(&self) -> usize {
        self.bytes.len()
    }
}

/// The uploaded files of an operation, keyed by wire field name.
pub type UploadedFiles = HashMap<String, UploadedFile>;

/// One file upload field's schema constraints (D81).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct UploadFieldSpec {
    pub name: &'static str,
    pub required: bool,
    pub max_bytes: usize,
    pub content_types: &'static [&'static str],
    pub extensions: &'static [&'static str],
}

/// The body cap of an operation with file parts and no `@bodyLimit`: every
/// file at its limit, beside the JSON cap for the rest of the body.
pub fn upload_body_limit_bytes(uploads: &[UploadFieldSpec], json_limit_bytes: usize) -> usize {
    uploads.iter().fold(json_limit_bytes, |total, upload| {
        total.saturating_add(upload.max_bytes)
    })
}

/// The media type of a `Content-Type`, lowercased, without its parameters;
/// `application/octet-stream` when empty.
pub fn media_type_of(content_type: &str) -> String {
    let media_type = content_type
        .split(';')
        .next()
        .unwrap_or("")
        .trim()
        .to_ascii_lowercase();
    if media_type.is_empty() {
        DEFAULT_PART_CONTENT_TYPE.to_owned()
    } else {
        media_type
    }
}

/// Checks one file part against its field: present when required, at most
/// `max_bytes`, of an admitted media type and with an admitted extension.
pub fn check_upload(
    spec: &UploadFieldSpec,
    file: Option<&UploadedFile>,
) -> Option<ValidationError> {
    let Some(file) = file else {
        return spec
            .required
            .then(|| ValidationError::new("required", "required file"));
    };
    if file.bytes.len() > spec.max_bytes {
        return Some(ValidationError::new(
            "uploadMaxBytes",
            format!(
                "file is {} bytes, over the {} allowed",
                file.bytes.len(),
                spec.max_bytes
            ),
        ));
    }
    let media_type = media_type_of(&file.content_type);
    if !spec.content_types.is_empty() && !spec.content_types.contains(&media_type.as_str()) {
        return Some(ValidationError::new(
            "uploadContentType",
            format!(
                "file is {media_type}, not one of {}",
                spec.content_types.join(", ")
            ),
        ));
    }
    if !spec.extensions.is_empty() {
        let lower_name = file.filename.to_lowercase();
        let allowed = spec
            .extensions
            .iter()
            .any(|ext| lower_name.ends_with(&ext.to_lowercase()));
        if !allowed {
            return Some(ValidationError::new(
                "uploadExtension",
                format!("file name does not end in {}", spec.extensions.join(", ")),
            ));
        }
    }
    None
}

/// Validates every upload field in `uploads` against `files`, returning the
/// standard 400 input refusal if any file fails validation.
pub fn check_uploads(uploads: &[UploadFieldSpec], files: &UploadedFiles) -> Result<(), ApiError> {
    let mut errors = ValidationErrors::new();
    for spec in uploads {
        if let Some(error) = check_upload(spec, files.get(spec.name)) {
            errors.push(spec.name, error);
        }
    }
    if !errors.is_empty() {
        return Err(input_refusal(ParseError::Invalid(errors)));
    }
    Ok(())
}

/// Decoded upload request body: the JSON fields (if any), whether the request
/// arrived as `multipart/form-data`, and the validated uploaded files.
#[derive(Debug, Clone)]
pub struct DecodedUpload {
    pub body: Option<Value>,
    pub multipart: bool,
    pub files: UploadedFiles,
}

/// Reads and validates the files and JSON fields of an upload request from raw
/// headers and bytes (works both with and without the `server` feature).
pub fn decode_uploads_bytes(
    headers: &HeaderMap,
    bytes: &Bytes,
    uploads: &[UploadFieldSpec],
) -> Result<DecodedUpload, ApiError> {
    let content_type = headers
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");
    let media_type = media_type_of(content_type);
    let mut files = UploadedFiles::new();
    let (multipart, text) = if media_type == "application/json" {
        (false, bytes.as_ref().to_vec())
    } else if media_type == "multipart/form-data" {
        let boundary = multipart_boundary(content_type)
            .ok_or_else(|| ApiError::bad_request(BODY_NOT_MULTIPART))?;
        let parts = parse_multipart(bytes, &boundary)
            .map_err(|_| ApiError::bad_request(BODY_NOT_MULTIPART))?;
        for spec in uploads {
            if let Some(part) = parts
                .iter()
                .find(|part| part.name == spec.name && part.filename.is_some())
            {
                files.insert(
                    spec.name.to_owned(),
                    UploadedFile {
                        filename: part.filename.clone().unwrap_or_default(),
                        content_type: part.content_type.clone(),
                        bytes: Bytes::copy_from_slice(part.body),
                    },
                );
            }
        }
        let data = parts
            .iter()
            .find(|part| part.name == DATA_PART && part.filename.is_none())
            .map(|part| part.body.to_vec())
            .unwrap_or_default();
        (true, data)
    } else {
        return Err(ApiError::bad_request(BODY_NOT_MULTIPART));
    };

    check_uploads(uploads, &files)?;

    let body = json_body_bytes(&text)?;
    Ok(DecodedUpload {
        body,
        multipart,
        files,
    })
}

/// Reads and validates an upload request through axum's `Multipart` extractor
/// when `Content-Type` is `multipart/form-data`, or as JSON when
/// `application/json`.
#[cfg(feature = "server")]
pub async fn decode_uploads_server(
    headers: &HeaderMap,
    body: Result<Bytes, axum::extract::rejection::BytesRejection>,
    uploads: &[UploadFieldSpec],
) -> Result<DecodedUpload, ApiError> {
    let bytes = body.map_err(|rejection| {
        let status = rejection.status();
        ApiError::new(
            status,
            crate::response::status_code_name(status),
            rejection.body_text(),
        )
    })?;
    let content_type = headers
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("");
    let media_type = media_type_of(content_type);
    if media_type == "application/json" {
        let files = UploadedFiles::new();
        check_uploads(uploads, &files)?;
        let json = json_body_bytes(&bytes)?;
        return Ok(DecodedUpload {
            body: json,
            multipart: false,
            files,
        });
    }
    if media_type != "multipart/form-data" {
        return Err(ApiError::bad_request(BODY_NOT_MULTIPART));
    }
    // Check boundary & header limits up front so malformed or abusive multipart
    // bodies are rejected consistently with Go and TypeScript.
    let boundary = multipart_boundary(content_type)
        .ok_or_else(|| ApiError::bad_request(BODY_NOT_MULTIPART))?;
    let parsed_parts = parse_multipart(&bytes, &boundary)
        .map_err(|_| ApiError::bad_request(BODY_NOT_MULTIPART))?;
    let _ = parsed_parts;

    let mut req_builder = http::Request::builder();
    if let Some(ct) = headers.get(CONTENT_TYPE) {
        req_builder = req_builder.header(CONTENT_TYPE, ct.clone());
    }
    let request = req_builder
        .body(axum::body::Body::from(bytes))
        .map_err(|_| ApiError::bad_request(BODY_NOT_MULTIPART))?;
    let mut multipart = Multipart::from_request(request, &())
        .await
        .map_err(|_| ApiError::bad_request(BODY_NOT_MULTIPART))?;

    let mut files = UploadedFiles::new();
    let mut data_bytes: Option<Vec<u8>> = None;
    let mut part_count = 0usize;
    while let Some(field) = multipart
        .next_field()
        .await
        .map_err(|_| ApiError::bad_request(BODY_NOT_MULTIPART))?
    {
        part_count += 1;
        if part_count > MAX_MULTIPART_PARTS {
            return Err(ApiError::bad_request(BODY_NOT_MULTIPART));
        }
        let name = field.name().unwrap_or("").to_owned();
        let filename_from_header = field
            .headers()
            .get(http::header::CONTENT_DISPOSITION)
            .and_then(|v| v.to_str().ok())
            .and_then(|disp| disp.split_once(';').map(|(_, rest)| rest))
            .and_then(|rest| parse_header_params(rest).remove("filename*"));
        let filename = filename_from_header
            .as_deref()
            .or_else(|| field.file_name())
            .and_then(clean_part_filename);
        let part_content_type = field.content_type().unwrap_or("").to_owned();
        let data = field
            .bytes()
            .await
            .map_err(|_| ApiError::bad_request(BODY_NOT_MULTIPART))?;
        if let Some(filename) = filename {
            if uploads.iter().any(|spec| spec.name == name) && !files.contains_key(&name) {
                files.insert(
                    name,
                    UploadedFile {
                        filename,
                        content_type: part_content_type,
                        bytes: data,
                    },
                );
            }
        } else if name == DATA_PART && data_bytes.is_none() {
            data_bytes = Some(data.to_vec());
        }
    }

    check_uploads(uploads, &files)?;

    let json = json_body_bytes(data_bytes.as_deref().unwrap_or(&[]))?;
    Ok(DecodedUpload {
        body: json,
        multipart: true,
        files,
    })
}

fn is_upload_path(path: &str, uploads: &[UploadFieldSpec]) -> bool {
    uploads.iter().any(|upload| {
        path == upload.name
            || path
                .strip_prefix(upload.name)
                .is_some_and(|rest| rest.starts_with('.') || rest.starts_with('['))
    })
}

fn filter_upload_errors(
    errors: &ValidationErrors,
    uploads: &[UploadFieldSpec],
) -> ValidationErrors {
    let mut kept = ValidationErrors::new();
    for (path, entry) in errors.iter() {
        if is_upload_path(path, uploads) {
            continue;
        }
        match entry {
            Entry::Errors(list) => kept.set(path.clone(), list.clone()),
            Entry::Nested(nested) => kept.nest(path.clone(), nested.clone()),
        }
    }
    kept
}

/// Parses an upload operation's JSON fields with its input type's `prepare`
/// function, setting aside validation errors at its file fields (which live in
/// `files`), and filling each uploaded file's filename into the object before
/// decoding `T`.
pub fn parse_upload_input<T: DeserializeOwned>(
    decoded: &DecodedUpload,
    required: bool,
    uploads: &[UploadFieldSpec],
    prepare: Option<ObjectPrepare>,
    unknown_fields: UnknownFields,
) -> Result<Option<T>, ApiError> {
    let body = match (&decoded.body, decoded.multipart) {
        (None, false) => {
            if required {
                return Err(ApiError::bad_request("Request body is required"));
            }
            return Ok(None);
        }
        (None, true) => Value::Object(Map::new()),
        (Some(value), _) => value.clone(),
    };

    let Value::Object(mut fields) = body else {
        if let Some(prepare) = prepare {
            return match prepare(body, unknown_fields) {
                Ok(value) => serde_json::from_value(value)
                    .map(Some)
                    .map_err(|err| input_refusal(ParseError::Decode(err))),
                Err(err) => Err(input_refusal(err)),
            };
        }
        return serde_json::from_value(body)
            .map(Some)
            .map_err(|err| input_refusal(ParseError::Decode(err)));
    };

    for upload in uploads {
        fields.remove(upload.name);
    }

    if let Some(prepare) = prepare {
        match prepare(Value::Object(fields.clone()), unknown_fields) {
            Ok(Value::Object(prepared)) => {
                fields = prepared;
            }
            Ok(other) => {
                return serde_json::from_value(other)
                    .map(Some)
                    .map_err(|err| input_refusal(ParseError::Decode(err)));
            }
            Err(ParseError::Invalid(errors)) => {
                let kept = filter_upload_errors(&errors, uploads);
                if !kept.is_empty() {
                    return Err(input_refusal(ParseError::Invalid(kept)));
                }
                // Populate uploaded filenames so a second prepare pass can fill
                // any `@default` values on non-file fields.
                let mut with_files = fields.clone();
                populate_upload_fields(&mut with_files, uploads, &decoded.files);
                if let Ok(Value::Object(prepared)) =
                    prepare(Value::Object(with_files), UnknownFields::Allow)
                {
                    fields = prepared;
                }
            }
            Err(err) => return Err(input_refusal(err)),
        }
    }

    populate_upload_fields(&mut fields, uploads, &decoded.files);
    serde_json::from_value(Value::Object(fields))
        .map(Some)
        .map_err(|err| input_refusal(ParseError::Decode(err)))
}

/// Parses a required upload operation input, returning `T`.
pub fn required_upload_input<T: DeserializeOwned>(
    decoded: &DecodedUpload,
    uploads: &[UploadFieldSpec],
    prepare: Option<ObjectPrepare>,
    unknown_fields: UnknownFields,
) -> Result<T, ApiError> {
    parse_upload_input(decoded, true, uploads, prepare, unknown_fields)?
        .ok_or_else(|| ApiError::bad_request("Request body is required"))
}

/// Checks an in-process upload input against `uploads` and `prepare`, setting
/// aside file-field validation errors just as the router does.
pub fn check_upload_input<T: serde::Serialize>(
    input: &T,
    uploads: &[UploadFieldSpec],
    files: &UploadedFiles,
    prepare: Option<ObjectPrepare>,
) -> Result<(), ApiError> {
    check_uploads(uploads, files)?;
    let Some(prepare) = prepare else {
        return Ok(());
    };
    let value =
        serde_json::to_value(input).map_err(|err| input_refusal(ParseError::Decode(err)))?;
    let Value::Object(mut fields) = value else {
        return prepare(value, UnknownFields::Refuse)
            .map(drop)
            .map_err(input_refusal);
    };
    for upload in uploads {
        fields.remove(upload.name);
    }
    match prepare(Value::Object(fields), UnknownFields::Refuse) {
        Ok(_) => Ok(()),
        Err(ParseError::Invalid(errors)) => {
            let kept = filter_upload_errors(&errors, uploads);
            if kept.is_empty() {
                Ok(())
            } else {
                Err(input_refusal(ParseError::Invalid(kept)))
            }
        }
        Err(err) => Err(input_refusal(err)),
    }
}

fn populate_upload_fields(
    fields: &mut Map<String, Value>,
    uploads: &[UploadFieldSpec],
    files: &UploadedFiles,
) {
    for upload in uploads {
        if let Some(file) = files.get(upload.name) {
            fields.insert(upload.name.to_owned(), Value::String(file.filename.clone()));
        } else if upload.required {
            fields
                .entry(upload.name.to_owned())
                .or_insert_with(|| Value::String(String::new()));
        }
    }
}

struct RawPart<'a> {
    name: String,
    filename: Option<String>,
    content_type: String,
    body: &'a [u8],
}

fn find_bytes(haystack: &[u8], needle: &[u8], from: usize, before: usize) -> Option<usize> {
    if needle.is_empty() || from >= haystack.len() {
        return None;
    }
    let window_end = haystack.len().min(before.saturating_add(needle.len() - 1));
    if from + needle.len() > window_end {
        return None;
    }
    let limit = before.min(window_end - needle.len() + 1);
    let first = needle[0];
    let mut i = from;
    while i < limit {
        if haystack[i] == first && &haystack[i..i + needle.len()] == needle {
            return Some(i);
        }
        i += 1;
    }
    None
}

pub(crate) fn multipart_boundary(content_type: &str) -> Option<String> {
    let (_, rest) = content_type.split_once(';')?;
    let params = parse_header_params(rest);
    let boundary = params.get("boundary")?;
    if boundary.is_empty() || boundary.len() > 70 {
        return None;
    }
    Some(boundary.clone())
}

fn parse_multipart<'a>(body: &'a [u8], boundary: &str) -> Result<Vec<RawPart<'a>>, &'static str> {
    let delimiter = format!("--{boundary}");
    let delimiter_bytes = delimiter.as_bytes();
    let part_end = format!("\r\n--{boundary}");
    let part_end_bytes = part_end.as_bytes();
    let blank_line = b"\r\n\r\n";

    let mut parts = Vec::new();
    let mut count = 0usize;
    let mut header_lines_left = MAX_MULTIPART_HEADER_LINES;
    let mut header_bytes_left = MAX_MULTIPART_HEADER_BYTES;

    let Some(mut at) = find_bytes(body, delimiter_bytes, 0, body.len()) else {
        return Err("multipart body without its boundary");
    };
    if at > 0 && (at < 2 || body[at - 2] != b'\r' || body[at - 1] != b'\n') {
        return Err("multipart body without its boundary");
    }

    loop {
        let mut cursor = at + delimiter_bytes.len();
        if body.get(cursor..cursor + 2) == Some(b"--") {
            return Ok(parts);
        }
        while matches!(body.get(cursor), Some(b' ' | b'\t')) {
            cursor += 1;
        }
        if body.get(cursor..cursor + 2) != Some(b"\r\n") {
            return Err("multipart delimiter without its line end");
        }
        cursor += 2;
        count += 1;
        if count > MAX_MULTIPART_PARTS {
            return Err("multipart body has too many parts");
        }
        let Some(next) = find_bytes(body, part_end_bytes, cursor, body.len()) else {
            return Err("multipart body without its closing boundary");
        };
        let (lines, content_start) = if body.get(cursor..cursor + 2) == Some(b"\r\n") {
            (Vec::new(), cursor + 2)
        } else {
            let search_end = next.min(cursor.saturating_add(header_bytes_left).saturating_add(1));
            let Some(headers_end) = find_bytes(body, blank_line, cursor, search_end) else {
                return Err("multipart part without the end of its headers");
            };
            header_bytes_left = header_bytes_left.saturating_sub(headers_end - cursor);
            let header_text = String::from_utf8_lossy(&body[cursor..headers_end]);
            let lines: Vec<String> = header_text.split("\r\n").map(str::to_owned).collect();
            (lines, headers_end + 4)
        };
        if lines.len() > header_lines_left {
            return Err("multipart headers exceed line limit");
        }
        let mut headers = HashMap::new();
        for line in &lines {
            if let Some((key, value)) = line.split_once(':') {
                let key = key.trim().to_ascii_lowercase();
                if !key.is_empty() {
                    headers.insert(key, value.trim().to_owned());
                }
            }
        }
        let disposition = headers
            .get("content-disposition")
            .map(String::as_str)
            .unwrap_or("");
        let (disp_type, disp_rest) = disposition.split_once(';').unwrap_or((disposition, ""));
        let params = parse_header_params(disp_rest);
        if disp_type.trim().eq_ignore_ascii_case("form-data") {
            if let Some(name) = params.get("name") {
                let raw_filename = params
                    .get("filename*")
                    .or_else(|| params.get("filename"))
                    .map(String::as_str);
                let filename = raw_filename.and_then(clean_part_filename);
                if filename.is_some() {
                    header_lines_left = header_lines_left.saturating_sub(lines.len());
                }
                parts.push(RawPart {
                    name: name.clone(),
                    filename,
                    content_type: headers.remove("content-type").unwrap_or_default(),
                    body: &body[content_start..next],
                });
            }
        }
        at = next + 2;
    }
}

pub(crate) fn clean_part_filename(raw: &str) -> Option<String> {
    if raw.is_empty() {
        return None;
    }
    let trimmed = raw.trim_end_matches('/');
    let name = match trimmed.rfind('/') {
        Some(idx) => &trimmed[idx + 1..],
        None => trimmed,
    };
    if name.is_empty() || name == "." {
        None
    } else {
        Some(name.to_owned())
    }
}

pub(crate) fn parse_header_params(text: &str) -> HashMap<String, String> {
    let mut params = HashMap::new();
    let bytes = text.as_bytes();
    let mut i = 0usize;
    while i < bytes.len() {
        while i < bytes.len() && (bytes[i].is_ascii_whitespace() || bytes[i] == b';') {
            i += 1;
        }
        if i >= bytes.len() {
            break;
        }
        let key_start = i;
        while i < bytes.len() && bytes[i] != b'=' && bytes[i] != b';' {
            i += 1;
        }
        let key = text[key_start..i].trim().to_ascii_lowercase();
        if i >= bytes.len() || bytes[i] != b'=' {
            continue;
        }
        i += 1; // skip '='
        while i < bytes.len() && bytes[i].is_ascii_whitespace() {
            i += 1;
        }
        let value = if i < bytes.len() && bytes[i] == b'"' {
            i += 1;
            let mut out = String::new();
            while i < bytes.len() {
                if bytes[i] == b'\\' && i + 1 < bytes.len() {
                    i += 1;
                    let ch = text[i..].chars().next().unwrap();
                    out.push(ch);
                    i += ch.len_utf8();
                } else if bytes[i] == b'"' {
                    i += 1;
                    break;
                } else {
                    let ch = text[i..].chars().next().unwrap();
                    out.push(ch);
                    i += ch.len_utf8();
                }
            }
            while i < bytes.len() && bytes[i] != b';' {
                i += 1;
            }
            out
        } else {
            let val_start = i;
            while i < bytes.len() && bytes[i] != b';' {
                i += 1;
            }
            text[val_start..i].trim().to_owned()
        };
        if key.is_empty() {
            continue;
        }
        let decoded = if key.ends_with('*') {
            let Some((charset, rest)) = value.split_once('\'') else {
                continue;
            };
            if !charset.eq_ignore_ascii_case("utf-8") {
                continue;
            }
            let Some((_, encoded)) = rest.split_once('\'') else {
                continue;
            };
            let Some(decoded) = percent_decode_utf8(encoded) else {
                continue;
            };
            decoded
        } else {
            value
        };
        params.entry(key).or_insert(decoded);
    }
    params
}

fn percent_decode_utf8(input: &str) -> Option<String> {
    let bytes = input.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' {
            let hi = bytes.get(i + 1).copied().and_then(hex_nibble)?;
            let lo = bytes.get(i + 2).copied().and_then(hex_nibble)?;
            out.push((hi << 4) | lo);
            i += 3;
        } else {
            out.push(bytes[i]);
            i += 1;
        }
    }
    String::from_utf8(out).ok()
}

fn hex_nibble(byte: u8) -> Option<u8> {
    match byte {
        b'0'..=b'9' => Some(byte - b'0'),
        b'a'..=b'f' => Some(byte - b'a' + 10),
        b'A'..=b'F' => Some(byte - b'A' + 10),
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use http::StatusCode;

    const STATEMENT: UploadFieldSpec = UploadFieldSpec {
        name: "statement",
        required: true,
        max_bytes: 16,
        content_types: &["text/csv", "application/x-ofx"],
        extensions: &[".csv", ".ofx"],
    };

    const RECEIPT: UploadFieldSpec = UploadFieldSpec {
        name: "receipt",
        required: false,
        max_bytes: 1024,
        content_types: &[],
        extensions: &[],
    };

    type MultipartPart<'a> = (&'a str, Option<&'a str>, Option<&'a str>, &'a [u8]);

    fn build_multipart(boundary: &str, parts: &[MultipartPart<'_>]) -> Bytes {
        let mut out = Vec::new();
        for (name, filename, content_type, body) in parts {
            out.extend_from_slice(format!("--{boundary}\r\n").as_bytes());
            if let Some(filename) = filename {
                out.extend_from_slice(
                    format!("Content-Disposition: form-data; name=\"{name}\"; filename=\"{filename}\"\r\n")
                        .as_bytes(),
                );
            } else {
                out.extend_from_slice(
                    format!("Content-Disposition: form-data; name=\"{name}\"\r\n").as_bytes(),
                );
            }
            if let Some(ct) = content_type {
                out.extend_from_slice(format!("Content-Type: {ct}\r\n").as_bytes());
            }
            out.extend_from_slice(b"\r\n");
            out.extend_from_slice(body);
            out.extend_from_slice(b"\r\n");
        }
        out.extend_from_slice(format!("--{boundary}--\r\n").as_bytes());
        Bytes::from(out)
    }

    #[test]
    fn multipart_uploads_check_constraints_and_extract_files() {
        let boundary = "----test-boundary";
        let mut headers = HeaderMap::new();
        headers.insert(
            CONTENT_TYPE,
            format!("multipart/form-data; boundary={boundary}")
                .parse()
                .unwrap(),
        );
        let body = build_multipart(
            boundary,
            &[
                (
                    "data",
                    None,
                    Some("application/json"),
                    br#"{"accountId":"a1"}"#,
                ),
                (
                    "statement",
                    Some("march.csv"),
                    Some("text/csv; charset=utf-8"),
                    b"date,amt\n1,2",
                ),
            ],
        );
        let decoded = decode_uploads_bytes(&headers, &body, &[STATEMENT, RECEIPT]).unwrap();
        assert!(decoded.multipart);
        assert_eq!(decoded.files["statement"].filename, "march.csv");
        assert_eq!(
            decoded.files["statement"].bytes,
            Bytes::from_static(b"date,amt\n1,2")
        );
        assert!(!decoded.files.contains_key("receipt"));
        assert_eq!(decoded.body.as_ref().unwrap()["accountId"], "a1");

        // Too large
        let big = build_multipart(
            boundary,
            &[(
                "statement",
                Some("big.csv"),
                Some("text/csv"),
                b"01234567890123456789",
            )],
        );
        let err = decode_uploads_bytes(&headers, &big, &[STATEMENT]).unwrap_err();
        assert_eq!(err.status, StatusCode::BAD_REQUEST);
        assert_eq!(
            err.errors.as_ref().unwrap()["statement"][0]["validator"],
            "uploadMaxBytes"
        );

        // Wrong content type
        let bad_ct = build_multipart(
            boundary,
            &[("statement", Some("march.csv"), Some("image/png"), b"abc")],
        );
        let err = decode_uploads_bytes(&headers, &bad_ct, &[STATEMENT]).unwrap_err();
        assert_eq!(
            err.errors.as_ref().unwrap()["statement"][0]["validator"],
            "uploadContentType"
        );

        // Wrong extension
        let bad_ext = build_multipart(
            boundary,
            &[("statement", Some("march.xlsx"), Some("text/csv"), b"abc")],
        );
        let err = decode_uploads_bytes(&headers, &bad_ext, &[STATEMENT]).unwrap_err();
        assert_eq!(
            err.errors.as_ref().unwrap()["statement"][0]["validator"],
            "uploadExtension"
        );

        // Missing required file
        let missing = build_multipart(boundary, &[("data", None, None, b"{}")]);
        let err = decode_uploads_bytes(&headers, &missing, &[STATEMENT]).unwrap_err();
        assert_eq!(
            err.errors.as_ref().unwrap()["statement"][0]["validator"],
            "required"
        );
    }

    #[test]
    fn non_multipart_non_json_content_type_is_refused() {
        let mut headers = HeaderMap::new();
        headers.insert(CONTENT_TYPE, "text/plain".parse().unwrap());
        let err =
            decode_uploads_bytes(&headers, &Bytes::from_static(b"hi"), &[RECEIPT]).unwrap_err();
        assert_eq!(err.status, StatusCode::BAD_REQUEST);
        assert_eq!(err.message, BODY_NOT_MULTIPART);
    }

    #[test]
    fn rfc8187_utf8_filename_star_is_decoded() {
        let raw = concat!(
            "--b1\r\n",
            "Content-Disposition: form-data; name=\"statement\"; filename=\"M_rz.csv\"; filename*=UTF-8''M%C3%A4rz.csv\r\n",
            "Content-Type: text/csv\r\n",
            "\r\n",
            "a,b\r\n",
            "--b1--\r\n"
        );
        let mut headers = HeaderMap::new();
        headers.insert(
            CONTENT_TYPE,
            "multipart/form-data; boundary=b1".parse().unwrap(),
        );
        let decoded =
            decode_uploads_bytes(&headers, &Bytes::from(raw.as_bytes()), &[STATEMENT]).unwrap();
        assert_eq!(decoded.files["statement"].filename, "M\u{00e4}rz.csv");
    }

    #[cfg(feature = "server")]
    #[tokio::test]
    async fn server_multipart_extractor_decodes_utf8_and_checks_constraints() {
        let raw = concat!(
            "--b1\r\n",
            "Content-Disposition: form-data; name=\"data\"\r\n",
            "Content-Type: application/json\r\n",
            "\r\n",
            "{\"accountId\":\"a1\"}\r\n",
            "--b1\r\n",
            "Content-Disposition: form-data; name=\"statement\"; filename=\"M_rz.csv\"; filename*=UTF-8''M%C3%A4rz.csv\r\n",
            "Content-Type: text/csv\r\n",
            "\r\n",
            "a,b\r\n",
            "--b1--\r\n"
        );
        let mut headers = HeaderMap::new();
        headers.insert(
            CONTENT_TYPE,
            "multipart/form-data; boundary=b1".parse().unwrap(),
        );
        let decoded = decode_uploads_server(
            &headers,
            Ok(Bytes::from(raw.as_bytes())),
            &[STATEMENT, RECEIPT],
        )
        .await
        .unwrap();
        assert!(decoded.multipart);
        assert_eq!(decoded.files["statement"].filename, "M\u{00e4}rz.csv");
        assert_eq!(decoded.files["statement"].bytes, Bytes::from_static(b"a,b"));
        assert_eq!(decoded.body.as_ref().unwrap()["accountId"], "a1");
    }
}

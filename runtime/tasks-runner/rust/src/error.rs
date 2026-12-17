use std::fmt;

/// Error returned by the tasks runner CLI, forge client, pod backend, or executor.
#[derive(Debug)]
pub enum Error {
    Config(String),
    Http {
        status: u16,
        url: String,
        message: String,
    },
    Forge(String),
    /// The server may have accepted the original result and released its lease.
    UnconfirmedReport(&'static str),
    Pods(String),
    Execution(String),
    Tasks(superschematic_tasks::Error),
    Json(serde_json::Error),
    Io(std::io::Error),
    Base64(base64::DecodeError),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Config(msg) => write!(f, "config: {msg}"),
            Self::Http {
                status,
                url,
                message,
            } => write!(f, "http {status} from {url}: {message}"),
            Self::Forge(msg) => write!(f, "forge: {msg}"),
            Self::UnconfirmedReport(op) => write!(f, "forge: {op} outcome unconfirmed"),
            Self::Pods(msg) => write!(f, "pods: {msg}"),
            Self::Execution(msg) => write!(f, "execution: {msg}"),
            Self::Tasks(err) => write!(f, "tasks: {err}"),
            Self::Json(err) => write!(f, "json: {err}"),
            Self::Io(err) => write!(f, "io: {err}"),
            Self::Base64(err) => write!(f, "base64: {err}"),
        }
    }
}

impl std::error::Error for Error {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            Self::Tasks(err) => Some(err),
            Self::Json(err) => Some(err),
            Self::Io(err) => Some(err),
            Self::Base64(err) => Some(err),
            _ => None,
        }
    }
}

impl From<superschematic_tasks::Error> for Error {
    fn from(err: superschematic_tasks::Error) -> Self {
        Self::Tasks(err)
    }
}

impl From<serde_json::Error> for Error {
    fn from(err: serde_json::Error) -> Self {
        Self::Json(err)
    }
}

impl From<std::io::Error> for Error {
    fn from(err: std::io::Error) -> Self {
        Self::Io(err)
    }
}

impl From<base64::DecodeError> for Error {
    fn from(err: base64::DecodeError) -> Self {
        Self::Base64(err)
    }
}

/// Formats diagnostic fields from an RFC 9457 / SDK API error response into a
/// single message string so callers and logs see validation details and field
/// errors alongside the top-level detail message.
pub(crate) fn format_api_error(
    message: &str,
    code: Option<&str>,
    body: &str,
    details: Option<&serde_json::Value>,
    validation_errors: Option<&serde_json::Value>,
) -> String {
    let mut parts = vec![message.to_string()];
    if let Some(code) = code {
        if !code.is_empty() && !message.contains(code) {
            parts.push(format!("code={code}"));
        }
    }
    if let Some(details) = details {
        parts.push(format!("details={details}"));
    }
    if let Some(errors) = validation_errors {
        parts.push(format!("errors={errors}"));
    }
    if details.is_none() && validation_errors.is_none() {
        let trimmed = body.trim();
        if !trimmed.is_empty() && !message.contains(trimmed) {
            parts.push(format!("body={trimmed}"));
        }
    }
    parts.join("; ")
}

/// Formats a `reqwest::Error` with transport classification tags (timeout,
/// connect, body) and its full `std::error::Error::source()` cause chain so
/// streaming transfer failures report the underlying root cause clearly.
pub(crate) fn format_reqwest_error(err: &reqwest::Error) -> String {
    let mut tags = Vec::new();
    if err.is_timeout() {
        tags.push("timeout");
    }
    if err.is_connect() {
        tags.push("connect");
    }
    if err.is_body() {
        tags.push("body");
    }
    let mut out = if tags.is_empty() {
        err.to_string()
    } else {
        format!("[{}] {err}", tags.join(","))
    };
    let mut cur: Option<&(dyn std::error::Error + 'static)> = std::error::Error::source(err);
    while let Some(cause) = cur {
        let cause_str = cause.to_string();
        if !cause_str.is_empty() && !out.contains(&cause_str) {
            out.push_str(": ");
            out.push_str(&cause_str);
        }
        cur = cause.source();
    }
    out
}

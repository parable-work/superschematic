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
    Pods(String),
    Execution(String),
    Tasks(superschematic_tasks::Error),
    Transport(reqwest::Error),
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
            Self::Pods(msg) => write!(f, "pods: {msg}"),
            Self::Execution(msg) => write!(f, "execution: {msg}"),
            Self::Tasks(err) => write!(f, "tasks: {err}"),
            Self::Transport(err) => write!(f, "transport: {err}"),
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
            Self::Transport(err) => Some(err),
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

impl From<reqwest::Error> for Error {
    fn from(err: reqwest::Error) -> Self {
        Self::Transport(err)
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

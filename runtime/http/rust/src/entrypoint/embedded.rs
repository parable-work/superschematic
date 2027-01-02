//! Command line and loopback listener of an embedded environment (D116).

use std::future::Future;
use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::path::PathBuf;
use std::process::ExitCode;

use axum::Router;
use tokio::runtime::Runtime;

use super::Failure;
use crate::logging;
use crate::telemetry::{self, Defaults};

/// What the command line asks for.
#[derive(Debug, Default, PartialEq)]
struct Arguments {
    data: Option<PathBuf>,
    listen: Option<String>,
    every_interface: bool,
    help: bool,
}

/// Parse an embedded host's flags before starting Tokio or configuring
/// telemetry. The host chooses its runtime and supplies the environment.
pub fn main<F: Future<Output = Result<(), Failure>>>(
    binary: &str,
    stack: &str,
    default_port: u16,
    runtime: impl FnOnce() -> std::io::Result<Runtime>,
    run: impl FnOnce(SocketAddr, PathBuf) -> F,
) -> ExitCode {
    let usage = format!(
        "\
usage: {binary} [--data <directory>] [--listen <address>[:<port>]] [--every-interface]

  --data <directory>   where the databases' files live (default: data)
  --listen <address>   the address to listen on, with or without a port
                       (default: 127.0.0.1 at $PORT, {default_port} when unset)
  --every-interface    listen on every interface of the machine
"
    );

    let arguments = match parse(std::env::args().skip(1)) {
        Ok(arguments) => arguments,
        Err(err) => {
            eprintln!("{binary}: {err}\n\n{usage}");
            return ExitCode::from(2);
        }
    };
    if arguments.help {
        print!("{usage}");
        return ExitCode::SUCCESS;
    }
    let address = match address(
        &arguments,
        std::env::var("PORT").ok().as_deref(),
        default_port,
    ) {
        Ok(address) => address,
        Err(err) => {
            eprintln!("{binary}: {err}");
            return ExitCode::from(2);
        }
    };
    let runtime = match runtime() {
        Ok(runtime) => runtime,
        Err(err) => {
            eprintln!("{binary}: start the runtime: {err}");
            return ExitCode::FAILURE;
        }
    };
    let data = arguments.data.unwrap_or_else(|| PathBuf::from("data"));
    let defaults = Defaults {
        stack,
        kind: logging::SERVER,
        name: binary,
    };
    runtime.block_on(telemetry::run(
        defaults,
        async { run(address, data).await },
        "stopped",
    ))
}

/// Like [`super::serve`], listening on the address selected by the CLI and
/// naming the environment on the listening line.
pub async fn serve(
    address: SocketAddr,
    app: Router,
    stack: &str,
    environment: &str,
    on_signal: impl Future<Output = ()>,
) -> Result<(), Failure> {
    super::serve_at(
        address,
        address.to_string(),
        app,
        |addr| tracing::info!(stack, environment, addr = %addr, "listening"),
        on_signal,
    )
    .await
}

/// Reads the command line.
fn parse(mut arguments: impl Iterator<Item = String>) -> Result<Arguments, String> {
    let mut parsed = Arguments::default();
    while let Some(argument) = arguments.next() {
        let (flag, inline) = match argument.split_once('=') {
            Some((flag, value)) => (flag.to_owned(), Some(value.to_owned())),
            None => (argument, None),
        };
        let mut value = |flag: &str| {
            inline
                .clone()
                .or_else(|| arguments.next())
                .filter(|value| !value.is_empty())
                .ok_or_else(|| format!("{flag} takes a value"))
        };
        match flag.as_str() {
            "--data" => parsed.data = Some(PathBuf::from(value("--data")?)),
            "--listen" => parsed.listen = Some(value("--listen")?),
            "--every-interface" if inline.is_none() => parsed.every_interface = true,
            "--help" | "-h" if inline.is_none() => parsed.help = true,
            other => return Err(format!("{other} is no flag of this binary")),
        }
    }
    Ok(parsed)
}

/// The address to listen on: 127.0.0.1 at the port PORT names, the environment default
/// when it is unset, unless `--listen` names another address, with or
/// without a port. Every interface is listened on only when
/// `--every-interface` says so.
fn address(
    arguments: &Arguments,
    port: Option<&str>,
    default_port: u16,
) -> Result<SocketAddr, String> {
    let port = super::parse_port(port, default_port)?;
    let loopback = IpAddr::V4(Ipv4Addr::LOCALHOST);
    let address = match arguments.listen.as_deref() {
        Some(listen) => match (listen.parse::<SocketAddr>(), listen.parse::<IpAddr>()) {
            (Ok(address), _) => address,
            (_, Ok(ip)) => SocketAddr::new(ip, port),
            _ => {
                return Err(format!(
                    "--listen {listen} is no address: name an IP address, with or without a port"
                ))
            }
        },
        None if arguments.every_interface => {
            SocketAddr::new(IpAddr::V4(Ipv4Addr::UNSPECIFIED), port)
        }
        None => SocketAddr::new(loopback, port),
    };
    match (address.ip().is_unspecified(), arguments.every_interface) {
        (true, false) => Err(format!(
            "--listen {address} names every interface of the machine: pass --every-interface to listen on every interface"
        )),
        (false, true) if arguments.listen.is_some() => Err(format!(
            "--every-interface and --listen {address} name two addresses: pass one"
        )),
        _ => Ok(address),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    const DEFAULT_PORT: u16 = 4170;

    fn arguments(line: &[&str]) -> Arguments {
        parse(line.iter().map(|argument| (*argument).to_owned())).expect("a command line")
    }

    #[test]
    fn it_listens_on_loopback_at_the_port_unless_told_another_address() {
        let listen = |line: &[&str], port: Option<&str>| {
            address(&arguments(line), port, DEFAULT_PORT).map(|address| address.to_string())
        };
        let default = format!("127.0.0.1:{DEFAULT_PORT}");
        assert_eq!(listen(&[], None), Ok(default.clone()));
        assert_eq!(listen(&[], Some("")), Ok(default));
        assert_eq!(listen(&[], Some("9123")), Ok("127.0.0.1:9123".to_owned()));
        assert_eq!(
            listen(&["--listen", "127.0.0.2"], Some("9123")),
            Ok("127.0.0.2:9123".to_owned())
        );
        assert_eq!(
            listen(&["--listen=[::1]:7000"], Some("9123")),
            Ok("[::1]:7000".to_owned())
        );
        assert!(listen(&[], Some("http")).is_err());
        assert!(listen(&["--listen", "localhost"], None).is_err());
    }

    #[test]
    fn it_listens_on_every_interface_only_when_told_to_in_those_words() {
        let listen = |line: &[&str]| {
            address(&arguments(line), Some("9123"), DEFAULT_PORT).map(|address| address.to_string())
        };
        assert_eq!(
            listen(&["--every-interface"]),
            Ok("0.0.0.0:9123".to_owned())
        );
        for refused in ["0.0.0.0", "0.0.0.0:80", "[::]:80"] {
            let err = listen(&["--listen", refused]).expect_err("every interface is refused");
            assert!(err.contains("--every-interface"), "{err}");
        }
        assert!(listen(&["--every-interface", "--listen", "127.0.0.1"]).is_err());
    }

    #[test]
    fn it_reads_its_flags_and_refuses_any_other() {
        assert_eq!(
            arguments(&["--data", "/var/lib/notes", "--every-interface"]),
            Arguments {
                data: Some(PathBuf::from("/var/lib/notes")),
                every_interface: true,
                ..Arguments::default()
            }
        );
        assert!(arguments(&["--help"]).help);
        for refused in [
            &["--port", "1"][..],
            &["--data"],
            &["--every-interface=yes"],
        ] {
            assert!(parse(refused.iter().map(|argument| (*argument).to_owned())).is_err());
        }
    }
}

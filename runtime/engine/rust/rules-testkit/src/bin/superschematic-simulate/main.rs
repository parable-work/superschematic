//! Run a behavior scenario against a fresh reference host, optionally twice.

mod scenario;

use std::env;
use std::fs;
use std::process::ExitCode;

use serde::de::DeserializeOwned;

const USAGE: &str =
    "Usage: superschematic-simulate SCENARIO.json [--against VARIANT.json] [--explain]
Run commands in memory and write a JSON report. Exit 1 for unmet expectations
or changed outcomes, 2 for invalid input.";

fn load<T: DeserializeOwned>(file: &str) -> Result<T, String> {
    let data = fs::read(file).map_err(|error| format!("{file}: {error}"))?;
    serde_json::from_slice(&data).map_err(|error| format!("{file}: {error}"))
}

fn run() -> Result<ExitCode, String> {
    let mut args = env::args().skip(1);
    let mut input = None;
    let mut against = None;
    let mut explain = false;
    while let Some(arg) = args.next() {
        match arg.as_str() {
            "-h" | "--help" => {
                println!("{USAGE}");
                return Ok(ExitCode::SUCCESS);
            }
            "--explain" => explain = true,
            "--against" if against.is_none() => {
                against = Some(args.next().ok_or(USAGE)?);
            }
            _ if !arg.starts_with('-') && input.is_none() => input = Some(arg),
            _ => return Err(format!("unexpected argument {arg}\n{USAGE}")),
        }
    }
    let file = input.ok_or(USAGE)?;
    let scenario: scenario::Scenario = load(&file)?;
    let variant = against.as_deref().map(load).transpose()?;
    let report = scenario.simulate(variant, explain)?;
    println!(
        "{}",
        serde_json::to_string_pretty(&report).map_err(|e| e.to_string())?
    );
    Ok(if report.passed {
        ExitCode::SUCCESS
    } else {
        ExitCode::FAILURE
    })
}

fn main() -> ExitCode {
    run().unwrap_or_else(|error| {
        eprintln!("superschematic-simulate: {error}");
        ExitCode::from(2)
    })
}

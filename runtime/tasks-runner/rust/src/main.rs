use std::process::ExitCode;

use superschematic_tasks_runner::{parse_args, shutdown_signal, ParsedArgs, Runner};

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let cfg = match parse_args(&args) {
        Ok(ParsedArgs::Help(text)) => {
            println!("{text}");
            return ExitCode::SUCCESS;
        }
        Ok(ParsedArgs::Run(cfg)) => *cfg,
        Err(err) => {
            eprintln!("error: {err}");
            eprintln!();
            eprintln!("{}", superschematic_tasks_runner::usage());
            return ExitCode::from(2);
        }
    };

    let mut runner = match Runner::new(cfg) {
        Ok(r) => r,
        Err(err) => {
            eprintln!("superschematic-tasks-runner: configuration error: {err}");
            return ExitCode::from(2);
        }
    };
    match runner.run_until_shutdown(shutdown_signal()).await {
        Ok(count) => {
            eprintln!("superschematic-tasks-runner: completed {count} check(s)");
            ExitCode::SUCCESS
        }
        Err(err) => {
            eprintln!("superschematic-tasks-runner: fatal error: {err}");
            ExitCode::FAILURE
        }
    }
}

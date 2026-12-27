mod cluster;
mod components;
mod credentials;
mod supervisor;
mod windows;

use anyhow::{Context, Result};
use clap::{Parser, Subcommand};
use std::{env, path::PathBuf};

#[derive(Parser)]
#[command(version, about)]
struct Cli {
    #[command(subcommand)]
    action: Action,
}

#[derive(Subcommand)]
enum Action {
    /// Run the local control plane in the foreground until Ctrl+C.
    Up {
        /// Dedicated cluster directory. Defaults to %LOCALAPPDATA%\winKube.
        #[arg(long)]
        state: Option<PathBuf>,
        /// Directory with the matching control plane executables and kubectl.
        #[arg(long)]
        bin_dir: Option<PathBuf>,
    },
}

fn main() -> Result<()> {
    let Action::Up { state, bin_dir } = Cli::parse().action;
    let dir = match state {
        Some(path) => path,
        None => {
            PathBuf::from(env::var_os("LOCALAPPDATA").context("specify --state")?).join("winKube")
        }
    };
    let bin = match bin_dir {
        Some(path) => path,
        None => env::current_exe()?
            .parent()
            .context("cannot locate executable")?
            .to_owned(),
    };
    supervisor::run(std::path::absolute(bin)?, std::path::absolute(dir)?)
}

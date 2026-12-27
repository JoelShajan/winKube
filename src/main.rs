mod cluster;
mod components;
mod credentials;
mod kubeconfig;
mod lifecycle;
mod logs;
mod supervisor;
mod windows;

use anyhow::{Context, Result, ensure};
use clap::{Parser, Subcommand};
use lifecycle::Lab;
use std::{env, path::PathBuf};

#[derive(Parser)]
#[command(version, about)]
struct Cli {
    /// Use a dedicated state directory.
    #[arg(long, global = true)]
    state: Option<PathBuf>,
    /// Directory containing the upstream executables.
    #[arg(long, global = true)]
    bin_dir: Option<PathBuf>,
    #[command(subcommand)]
    action: Action,
}

#[derive(Subcommand)]
enum Action {
    /// Start the control plane and wait for readiness.
    Up {
        /// Stay in the console until Ctrl+C.
        #[arg(long)]
        foreground: bool,
    },
    /// Stop the control plane and retain cluster state.
    Down,
    /// Stop and start the control plane.
    Restart,
    /// Show the local API status and process IDs.
    Status,
    /// Check the installation, ports and active API.
    Doctor,
    /// Print recent component logs.
    Logs {
        #[arg(default_value = "supervisor")]
        component: String,
        #[arg(long, default_value_t=50, value_parser=clap::value_parser!(u32).range(1..=10000))]
        tail: u32,
    },
    /// Archive the stopped database. The next start creates a new database.
    Reset {
        #[arg(long)]
        yes: bool,
    },
    /// Run the bundled client against this lab.
    Kubectl {
        #[arg(trailing_var_arg = true, allow_hyphen_values = true)]
        args: Vec<std::ffi::OsString>,
    },
    /// Print the winKube version.
    Version,
}

fn main() -> Result<()> {
    let cli = Cli::parse();
    if matches!(cli.action, Action::Version) {
        println!("winkube {}", env!("CARGO_PKG_VERSION"));
        return Ok(());
    }
    let standard = cli.state.is_none() && cli.bin_dir.is_none();
    let dir = match cli.state {
        Some(path) => path,
        None => {
            PathBuf::from(env::var_os("LOCALAPPDATA").context("specify --state")?).join("winKube")
        }
    };
    let bin = match cli.bin_dir {
        Some(path) => path,
        None => env::current_exe()?
            .parent()
            .context("cannot locate executable")?
            .to_owned(),
    };
    let lab = Lab {
        bin: std::path::absolute(bin)?,
        dir: std::path::absolute(dir)?,
    };
    match cli.action {
        Action::Up { foreground: true } => supervisor::run(lab),
        Action::Up { foreground: false } | Action::Restart => {
            lab.change(matches!(cli.action, Action::Restart), true)?;
            if standard
                && lab.bin.join(".winkube-install").is_file()
                && let Err(error) = kubeconfig::connect(&lab.dir)
            {
                eprintln!("Could not configure kubectl: {error:#}. Use winkube kubectl.");
            }
            Ok(())
        }
        Action::Down => lab.change(true, false),
        Action::Status => lab.status(),
        Action::Doctor => lab.doctor(),
        Action::Logs { component, tail } => logs::tail(&lab.dir, &component, tail as usize),
        Action::Reset { yes } => {
            ensure!(
                yes,
                "stop the cluster and pass reset --yes to archive {}",
                lab.dir.display()
            );
            lab.reset()
        }
        Action::Kubectl { args } => {
            let status = lab.client().args(args).status().context("start kubectl")?;
            std::process::exit(status.code().unwrap_or(1));
        }
        Action::Version => unreachable!(),
    }
}

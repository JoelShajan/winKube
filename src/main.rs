//! Command-line entry point for one local Kubernetes lab. Each command resolves
//! its profile before it opens state or starts a Windows process.

mod cluster;
mod components;
mod credentials;
mod diagnose;
mod hello;
mod hosts;
mod kubeconfig;
mod lifecycle;
mod linux;
mod logs;
mod metrics;
mod nodes;
mod private;
mod profile;
mod readiness;
mod renewal;
mod supervisor;
mod windows;
mod worker;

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
    /// Override the selected cluster for this command.
    #[arg(long, global = true, conflicts_with = "state")]
    cluster: Option<String>,
    /// Directory containing the upstream executables.
    #[arg(long, global = true)]
    bin_dir: Option<PathBuf>,
    #[command(subcommand)]
    action: Action,
}

#[derive(Subcommand)]
enum Action {
    /// Create an isolated cluster profile.
    Create(profile::Create),
    /// Show the configured clusters.
    List,
    /// Select the cluster used by winkube commands.
    Use { name: String },
    /// Start the control plane and wait for readiness.
    Up {
        /// Stay in the console until Ctrl+C.
        #[arg(long)]
        foreground: bool,
        /// Attach the optional workload runtime for this session.
        #[arg(long, value_enum)]
        engine: Option<worker::Backend>,
    },
    /// Stop the control plane and retain cluster state.
    Down,
    /// Stop and start the control plane.
    Restart,
    /// Schedule and run a single Hello World container.
    Hello {
        #[arg(long, value_enum)]
        engine: Option<worker::Backend>,
    },
    /// List features reported by a workload provider.
    Capabilities {
        #[arg(long,value_enum,default_value_t=worker::Backend::Docker)]
        engine: worker::Backend,
    },
    /// Enroll and run a worker on another Windows host.
    Worker {
        #[command(subcommand)]
        action: hosts::Action,
    },
    /// Manage individual workers in the selected lab.
    Node {
        #[command(subcommand)]
        action: nodes::Action,
    },
    /// Show worker capacity, assigned requests and remaining scheduling headroom.
    Resources {
        /// Select one worker by name.
        #[arg(long)]
        node: Option<String>,
        /// Print Kubernetes quantities in JSON.
        #[arg(long)]
        json: bool,
    },
    /// Show the local API status and process IDs.
    Status,
    /// Check the installation, ports and active API.
    Doctor,
    /// Collect a sanitized JSON report. Print it unless an output path is supplied.
    Diagnose {
        /// Write a new report file. Existing files are never replaced.
        #[arg(long)]
        output: Option<PathBuf>,
    },
    /// Print recent component logs.
    Logs {
        #[arg(default_value = "supervisor")]
        component: String,
        #[arg(long, default_value_t=50, value_parser=clap::value_parser!(u32).range(1..=10000))]
        tail: u32,
        /// Read the previous component log file.
        #[arg(long)]
        previous: bool,
    },
    /// Replace local certificates in a stopped lab. Retire enrolled peers first.
    Renew {
        /// Confirm replacing the lab trust roots.
        #[arg(long)]
        yes: bool,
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
    if let Action::Worker { action } = cli.action {
        let bin = cli.bin_dir.unwrap_or(
            env::current_exe()?
                .parent()
                .context("missing binary path")?
                .to_owned(),
        );
        return hosts::run(action, cli.state, cli.cluster, &std::path::absolute(bin)?);
    }
    let (dir, default_profile) = match cli.state {
        Some(path) => (path, false),
        None => match &cli.action {
            Action::Create(options) => return profile::create(options),
            Action::List => return profile::list(),
            Action::Use { name } => return profile::select(name.clone()),
            _ => profile::resolve(cli.cluster)?,
        },
    };
    if dir.try_exists()?
        && (!dir.join("cluster.toml").try_exists()?
            || matches!(cli.action, Action::Down | Action::Logs { .. }))
    {
        private::validate_lab(&dir)?;
        renewal::recover(&dir)?;
    }
    let standard = default_profile && cli.bin_dir.is_none();
    let profile = if matches!(cli.action, Action::Down | Action::Logs { .. }) {
        profile::Profile::default()
    } else {
        profile::Profile::load(&dir)?
    };
    let bin = match cli.bin_dir {
        Some(path) => path,
        None => env::current_exe()?
            .parent()
            .context("cannot locate executable")?
            .to_owned(),
    };
    let backend = match cli.action {
        Action::Up { engine, .. } => engine,
        Action::Restart => worker::active(&dir)?,
        _ => None,
    };
    if profile.linux.is_some() {
        ensure!(
            backend.is_none()
                && !matches!(
                    cli.action,
                    Action::Hello { .. } | Action::Capabilities { .. }
                ),
            "external Linux clusters cannot use a local engine"
        );
    }
    let lab = Lab {
        backend,
        profile,
        bin: std::path::absolute(bin)?,
        dir: std::path::absolute(dir)?,
    };
    match cli.action {
        Action::Up {
            foreground: true, ..
        } => supervisor::run(lab),
        Action::Up {
            foreground: false, ..
        }
        | Action::Restart => {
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
        Action::Hello { engine } => hello::run(&lab, engine),
        Action::Capabilities { engine } => lab.worker_command(engine, "--capabilities"),
        Action::Node { action } => nodes::run(&lab, action),
        Action::Resources { json, node } => lab.resources(json, node.as_deref()),
        Action::Status => lab.status(),
        Action::Doctor => lab.doctor(),
        Action::Diagnose { output } => diagnose::run(&lab, output.as_deref()),
        Action::Logs {
            component,
            tail,
            previous,
        } => logs::tail(&lab.dir, &component, tail as usize, previous),
        Action::Renew { yes } => {
            ensure!(
                yes,
                "stop the lab and use renew --yes to replace local certificates"
            );
            renewal::renew(&lab)
        }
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
        Action::Worker { .. } | Action::Version => unreachable!(),
        Action::Create(_) | Action::Use { .. } | Action::List => {
            anyhow::bail!("remove --state to manage named profiles")
        }
    }
}

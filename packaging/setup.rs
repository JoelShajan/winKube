//! Small native bootstrapper. The package script appends the verified ZIP.
use std::{
    env,
    fs::{self, File},
    io::{self, Seek, SeekFrom},
    process::{Command, ExitCode},
};

fn run() -> io::Result<bool> {
    let mut action = "install";
    let mut target = None;
    let mut args = env::args_os().skip(1);
    while let Some(arg) = args.next() {
        match arg.to_str() {
            Some("--target") => {
                let dir = args
                    .next()
                    .ok_or_else(|| io::Error::other("missing target directory"))?;
                target = Some(std::path::absolute(dir)?);
            }
            Some("--rollback") if action == "install" => action = "rollback",
            Some("--uninstall") if action == "install" => action = "uninstall",
            Some("--help") => {
                println!("Usage: setup.exe [--rollback | --uninstall] [--target DIRECTORY]");
                return Ok(true);
            }
            _ => return Err(io::Error::other("unknown option. Use --help")),
        }
    }
    let shell = std::path::PathBuf::from(
        env::var_os("SystemRoot").ok_or_else(|| io::Error::other("missing SystemRoot"))?,
    )
    .join(r"System32\WindowsPowerShell\v1.0\powershell.exe");
    let mut cmd = Command::new(shell);
    cmd.args([
        "-NoLogo",
        "-NoProfile",
        "-NonInteractive",
        "-Command",
        include_str!("install.ps1"),
    ])
    .env_remove("PSModulePath")
    .env("WINKUBE_ACTION", action)
    .env("WINKUBE_EXPECTED", env!("WINKUBE_ZIP_HASH"))
    .env_remove("WINKUBE_TARGET");
    if let Some(path) = target {
        cmd.env("WINKUBE_TARGET", path);
    }
    if action != "install" {
        return Ok(cmd.status()?.success());
    }

    let mut exe = File::open(env::current_exe()?)?;
    let len: i64 = env!("WINKUBE_ZIP_SIZE").parse().expect("package length");
    exe.seek(SeekFrom::End(-len))?;
    let temp = env::temp_dir().join(format!("winkube-setup-{}.zip", std::process::id()));
    let mut zip = File::create_new(&temp)?;
    let result = (|| {
        io::copy(&mut exe, &mut zip)?;
        drop(zip);
        Ok(cmd.env("WINKUBE_ZIP", &temp).status()?.success())
    })();
    fs::remove_file(temp)?;
    result
}

fn main() -> ExitCode {
    match run() {
        Ok(true) => ExitCode::SUCCESS,
        Ok(false) => ExitCode::FAILURE,
        Err(e) => {
            eprintln!("Setup failed: {e}");
            ExitCode::FAILURE
        }
    }
}

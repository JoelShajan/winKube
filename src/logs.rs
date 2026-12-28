//! Capture component output without keeping a console attached to the lab.

use crate::components::ALL;
use anyhow::{Result, ensure};
use std::{
    fs::{self, File},
    io::{self, Read, Write},
    path::Path,
};

/// Retains the current log as the previous generation and opens a fresh file.
pub fn rotate(dir: &Path, name: &str) -> Result<File> {
    let log = dir.join(format!("{name}.log"));
    if log.try_exists()? {
        fs::rename(&log, dir.join(format!("{name}.log.1")))?;
    }
    Ok(File::create(log)?)
}

/// Returns a pipe for child output. A reader thread rotates the file at the
/// configured size and exits when the last writer closes.
pub fn capture(dir: &Path, name: &'static str, max_mib: u64) -> Result<io::PipeWriter> {
    let (mut input, output) = io::pipe()?;
    let mut file = rotate(dir, name)?;
    let dir = dir.to_owned();
    std::thread::Builder::new()
        .name(name.into())
        .spawn(move || {
            let mut bytes = 0;
            let mut buf = [0; 16384];
            while let Ok(n) = input.read(&mut buf) {
                if n == 0 {
                    break;
                }
                if bytes >= max_mib * 1024 * 1024 {
                    if let Ok(new) = rotate(&dir, name) {
                        file = new;
                    }
                    bytes = 0;
                }
                // Continue draining the pipe even if the disk fills.
                if file.write_all(&buf[..n]).is_ok() {
                    bytes += n as u64;
                }
            }
        })?;
    Ok(output)
}

/// Prints the requested lines from the current or previous component log.
pub fn tail(dir: &Path, name: &str, lines: usize, previous: bool) -> Result<()> {
    ensure!(
        name == crate::worker::COMPONENT.name
            || name == "supervisor"
            || ALL.iter().any(|c| c.name == name),
        "unknown component: {name}"
    );
    let suffix = if previous { ".log.1" } else { ".log" };
    let data = fs::read(dir.join(format!("{name}{suffix}")))?;
    let text = String::from_utf8_lossy(&data);
    for line in text
        .lines()
        .rev()
        .take(lines)
        .collect::<Vec<_>>()
        .into_iter()
        .rev()
    {
        println!("{line}");
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn capture_rotates_under_load() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let mut stream = capture(dir.path(), "etcd", 1)?;
        stream.write_all(&vec![b'a'; 2 * 1024 * 1024 + 32768])?;
        stream.write_all(b"finished\n")?;
        drop(stream);
        let deadline = std::time::Instant::now() + std::time::Duration::from_secs(5);
        while !fs::read(dir.path().join("etcd.log")).is_ok_and(|b| b.ends_with(b"finished\n")) {
            ensure!(std::time::Instant::now() < deadline, "capture incomplete");
            std::thread::sleep(std::time::Duration::from_millis(20));
        }
        assert_eq!(fs::read_dir(dir.path())?.count(), 2);
        let bytes = fs::metadata(dir.path().join("etcd.log.1"))?.len();
        assert!((1048576..1064960).contains(&bytes));
        Ok(())
    }

    #[test]
    fn rotate_retains_previous_session() -> Result<()> {
        let dir = tempfile::tempdir()?;
        for v in ["one", "two", "three"] {
            rotate(dir.path(), "test")?.write_all(v.as_bytes())?;
        }
        assert_eq!(fs::read_to_string(dir.path().join("test.log.1"))?, "two");
        assert!(tail(dir.path(), "../test", 1, true).is_err());
        assert!(tail(dir.path(), "../test", 1, false).is_err());
        Ok(())
    }
}

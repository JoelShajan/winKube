//! Capture component output without keeping a console attached to the lab.

use crate::components::ALL;
use anyhow::{Result, ensure};
use std::{
    fs::{self, File},
    io::{self, Read, Seek, SeekFrom, Write},
    path::Path,
};

const BUFFER_SIZE: usize = 16 * 1024;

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
    ensure!((1..=256).contains(&max_mib), "invalid component log limit");
    let (input, output) = io::pipe()?;
    let file = rotate(dir, name)?;
    let dir = dir.to_owned();
    std::thread::Builder::new()
        .name(name.into())
        .spawn(move || drain(input, file, max_mib * 1024 * 1024, || rotate(&dir, name)))?;
    Ok(output)
}

// A failed rotation leaves the generation full. Discard new output until
// rotation succeeds, but keep draining the pipe so the child can proceed.
fn drain(mut input: impl Read, mut file: File, limit: u64, mut next: impl FnMut() -> Result<File>) {
    let mut remaining = limit;
    let mut buf = [0; BUFFER_SIZE];
    while let Ok(n) = input.read(&mut buf) {
        if n == 0 {
            return;
        }
        let mut chunk = &buf[..n];
        while !chunk.is_empty() {
            if remaining == 0 {
                let Ok(new) = next() else { break };
                file = new;
                remaining = limit;
            }
            let count = chunk.len().min(remaining as usize);
            // Account for partial writes if the volume fills.
            match file.write(&chunk[..count]) {
                Ok(0) | Err(_) => break,
                Ok(n) => {
                    remaining -= n as u64;
                    chunk = &chunk[n..];
                }
            }
        }
    }
}

// Search backwards from a fixed end position. Both passes use the same
// buffer, even for a single line that spans the entire file.
fn write_tail(mut file: impl Read + Seek, mut out: impl Write, mut lines: usize) -> io::Result<()> {
    if lines == 0 {
        return Ok(());
    }
    let end = file.seek(SeekFrom::End(0))?;
    let mut start = end;
    let mut buf = [0; BUFFER_SIZE];
    'scan: while start > 0 {
        let n = start.min(BUFFER_SIZE as u64) as usize;
        start -= n as u64;
        file.seek(SeekFrom::Start(start))?;
        file.read_exact(&mut buf[..n])?;
        for i in (0..n).rev() {
            let after = start + i as u64 + 1;
            if buf[i] == b'\n' && after != end {
                lines -= 1;
                if lines == 0 {
                    start = after;
                    break 'scan;
                }
            }
        }
    }
    file.seek(SeekFrom::Start(start))?;
    let mut left = end - start;
    let mut carry = 0;
    let mut newline = true;
    while left > 0 {
        let n = left.min((BUFFER_SIZE - carry) as u64) as usize;
        file.read_exact(&mut buf[carry..carry + n])?;
        left -= n as u64;
        let data = &buf[..carry + n];
        newline = data.ends_with(b"\n");
        // A Windows console expects UTF-8. Preserve any incomplete code
        // point at the buffer boundary and replace malformed bytes.
        let mut offset = 0;
        for chunk in data.utf8_chunks() {
            out.write_all(chunk.valid().as_bytes())?;
            offset += chunk.valid().len();
            if !chunk.invalid().is_empty() {
                if left != 0 && offset + chunk.invalid().len() == data.len() {
                    break;
                }
                out.write_all("�".as_bytes())?;
                offset += chunk.invalid().len();
            }
        }
        carry = data.len() - offset;
        buf.copy_within(offset..offset + carry, 0);
    }
    if !newline {
        out.write_all(b"\n")?;
    }
    Ok(())
}

/// Prints the requested lines from the current or previous component log.
pub fn tail(dir: &Path, name: &str, lines: usize, previous: bool) -> Result<()> {
    ensure!(
        name == crate::worker::COMPONENT.name
            || matches!(name, "supervisor" | "linux-gateway")
            || ALL.iter().any(|c| c.name == name),
        "unknown component: {name}"
    );
    let suffix = if previous { ".log.1" } else { ".log" };
    let file = File::open(dir.join(format!("{name}{suffix}")))?;
    write_tail(file, io::stdout().lock(), lines)?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;

    #[test]
    fn failed_rotation_drops_output_and_retries_without_growing_file() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let file = rotate(dir.path(), "test")?;
        let mut calls = 0;
        let mut input = vec![b'a'; BUFFER_SIZE];
        input.extend(vec![b'b'; BUFFER_SIZE * 2]);
        input.extend(b"recovered\n");
        drain(Cursor::new(input), file, BUFFER_SIZE as u64, || {
            calls += 1;
            if calls <= 2 {
                anyhow::bail!("simulated rotation failure");
            }
            rotate(dir.path(), "test")
        });
        assert_eq!(calls, 3);
        assert_eq!(
            fs::read(dir.path().join("test.log.1"))?,
            vec![b'a'; BUFFER_SIZE]
        );
        assert_eq!(fs::read(dir.path().join("test.log"))?, b"recovered\n");
        Ok(())
    }

    #[test]
    fn tail_handles_small_counts_and_split_lines() -> Result<()> {
        for (input, count, expected) in [
            ("", 4, ""),
            ("unused\n", 0, ""),
            ("first\nsecond", 1, "second\n"),
            ("first\nsecond\n", 1, "second\n"),
            ("first\nsecond\n\n", 2, "second\n\n"),
            ("first\nsecond\n", usize::MAX, "first\nsecond\n"),
        ] {
            let mut output = Vec::new();
            write_tail(Cursor::new(input), &mut output, count)?;
            assert_eq!(output, expected.as_bytes());
        }
        let long = format!(
            "{}€{}",
            "z".repeat(BUFFER_SIZE - 1),
            "x".repeat(2 * BUFFER_SIZE)
        );
        let mut output = Vec::new();
        write_tail(Cursor::new(format!("old\n{long}")), &mut output, 1)?;
        assert_eq!(output, format!("{long}\n").as_bytes());
        let mut output = Vec::new();
        write_tail(Cursor::new(b"x\xffy\n"), &mut output, 1)?;
        assert_eq!(output, "x�y\n".as_bytes());
        Ok(())
    }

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

//! Exclusive access to a lab and atomic publication of its first credentials.

use crate::{components, credentials, windows};
use anyhow::{Context, Result, ensure};
use std::{
    fs::{self, File},
    path::PathBuf,
};

/// Holds the exclusive state lock until the last owner drops the handle.
pub struct Cluster {
    pub dir: PathBuf,
    _lock: File,
}

impl Cluster {
    /// Creates a private directory or checks the markers of an existing lab.
    pub fn prepare(dir: &std::path::Path) -> Result<()> {
        if !dir.try_exists()? {
            windows::create_private_dir(dir)?;
        } else {
            crate::private::validate_lab(dir)?;
            ensure!(
                dir.join("cluster.lock").is_file()
                    && (dir.join("pki/admin.conf").is_file() || first_use(dir)?),
                "refusing to reuse an unrecognized state directory: {}",
                dir.display()
            );
        }
        Ok(())
    }

    /// Opens a lab at the default API address.
    pub fn open(dir: PathBuf) -> Result<Self> {
        Self::open_at(dir, components::API)
    }

    /// Acquires the lab lock before generating keys. A rename makes each new
    /// credential set visible as a unit. Existing keys survive a restart.
    pub fn open_at(dir: PathBuf, endpoint: &str) -> Result<Self> {
        Self::prepare(&dir)?;
        let lock = File::options()
            .create(true)
            .truncate(false)
            .write(true)
            .open(dir.join("cluster.lock"))?;
        lock.try_lock().context("cluster is already in use")?;
        if !dir.join("pki").exists() {
            let staging = dir.join("pki.new");
            if staging.try_exists()? {
                // Only an interrupted first use can reach this branch. Preserve
                // unknown files. They may belong to another application.
                ensure!(first_use(&dir)?, "unexpected files in unfinished lab");
                for entry in fs::read_dir(&staging)? {
                    fs::remove_file(entry?.path())?;
                }
                fs::remove_dir(&staging)?;
            }
            fs::create_dir(&staging)?;
            credentials::generate(&staging, endpoint)?;
            fs::rename(staging, dir.join("pki"))?;
        }
        Ok(Self { dir, _lock: lock })
    }

    /// Returns the path to the administrator kubeconfig used by the test.
    #[cfg(test)]
    pub fn config(&self) -> PathBuf {
        self.dir.join("pki/admin.conf")
    }
}

// Never invent a new CA for an existing database with incomplete credentials.
// Before the first publish only lock files and known staging files are valid.
fn first_use(dir: &std::path::Path) -> Result<bool> {
    for entry in fs::read_dir(dir)? {
        let entry = entry?;
        match entry.file_name().to_str() {
            Some("cluster.lock" | "command.lock")
                if entry.file_type()?.is_file() && entry.metadata()?.len() == 0 => {}
            Some("pki.new") if entry.file_type()?.is_dir() => {
                for item in fs::read_dir(entry.path())? {
                    let item = item?;
                    if !item.file_type()?.is_file()
                        || !matches!(
                            item.file_name().to_str(),
                            Some(
                                "service-cidr"
                                    | "etcd-ca.crt"
                                    | "etcd.key"
                                    | "etcd.crt"
                                    | "storage.key"
                                    | "storage.crt"
                                    | "ca.crt"
                                    | "api.key"
                                    | "api.crt"
                                    | "admin.key"
                                    | "admin.crt"
                                    | "admin.conf"
                                    | "controller.key"
                                    | "controller.crt"
                                    | "controller.conf"
                                    | "scheduler.key"
                                    | "scheduler.crt"
                                    | "scheduler.conf"
                                    | "sa.key"
                                    | "sa.pub"
                            )
                        )
                    {
                        return Ok(false);
                    }
                }
            }
            _ => return Ok(false),
        }
    }
    Ok(true)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn keys_survive_reopen_and_concurrent_access_fails() -> Result<()> {
        let temp = tempfile::tempdir()?;
        let dir = temp.path().join("cluster with spaces");
        let cluster = Cluster::open(dir.clone())?;
        assert!(Cluster::open(dir.clone()).is_err());
        let key = fs::read(dir.join("pki/admin.key"))?;
        let config: serde_json::Value = serde_json::from_slice(&fs::read(cluster.config())?)?;
        assert_eq!(config["clusters"][0]["cluster"]["server"], components::API);
        assert_ne!(
            fs::read(dir.join("pki/ca.crt"))?,
            fs::read(dir.join("pki/etcd-ca.crt"))?
        );
        drop(cluster);
        let cluster = Cluster::open(dir)?;
        assert_eq!(key, fs::read(cluster.dir.join("pki/admin.key"))?);
        Ok(())
    }

    #[test]
    fn signing_and_verification_keys_match() -> Result<()> {
        let temp = tempfile::tempdir()?;
        let cluster = Cluster::open(temp.path().join("cluster"))?;
        let pki = cluster.dir.join("pki");
        let key = rcgen::KeyPair::from_pem(&fs::read_to_string(pki.join("sa.key"))?)?;
        assert_eq!(
            fs::read_to_string(pki.join("sa.pub"))?,
            key.public_key_pem()
        );
        Ok(())
    }

    #[test]
    fn recover_only_known_first_use_files() -> Result<()> {
        let tmp = tempfile::tempdir()?;
        let path = tmp.path().join("lab");
        windows::create_private_dir(&path)?;
        fs::write(path.join("cluster.lock"), "")?;
        fs::create_dir(path.join("pki.new"))?;
        fs::write(path.join("pki.new/admin.key"), "partial")?;
        let unrelated = path.join("pki.new/user-data");
        fs::write(&unrelated, "preserve")?;
        assert!(Cluster::open(path.clone()).is_err());
        assert_eq!(fs::read_to_string(&unrelated)?, "preserve");
        fs::remove_file(unrelated)?;
        fs::create_dir(path.join("data"))?;
        assert!(Cluster::open(path.clone()).is_err());
        fs::remove_dir(path.join("data"))?;
        let lab = Cluster::open(path.clone())?;
        assert!(lab.config().is_file());
        assert_ne!(fs::read_to_string(path.join("pki/admin.key"))?, "partial");
        Ok(())
    }

    #[test]
    fn rejects_unrelated_directory() -> Result<()> {
        let temp = tempfile::tempdir()?;
        assert!(Cluster::open(temp.path().to_owned()).is_err());
        assert_eq!(fs::read_dir(temp.path())?.count(), 0);
        Ok(())
    }
}

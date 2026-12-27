use crate::{components, credentials, windows};
use anyhow::{Context, Result, ensure};
use std::{
    fs::{self, File},
    path::PathBuf,
};

pub struct Cluster {
    pub dir: PathBuf,
    _lock: File,
}

impl Cluster {
    pub fn prepare(dir: &std::path::Path) -> Result<()> {
        if !dir.try_exists()? {
            windows::create_private_dir(dir)?;
        } else {
            ensure!(
                dir.join("pki/admin.conf").is_file() && dir.join("cluster.lock").is_file(),
                "refusing to reuse an unrecognized state directory: {}",
                dir.display()
            );
        }
        Ok(())
    }

    pub fn open(dir: PathBuf) -> Result<Self> {
        Self::open_at(dir, components::API)
    }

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
            fs::create_dir(&staging)?;
            credentials::generate(&staging, endpoint)?;
            fs::rename(staging, dir.join("pki"))?;
        }
        Ok(Self { dir, _lock: lock })
    }

    #[cfg(test)]
    pub fn config(&self) -> PathBuf {
        self.dir.join("pki/admin.conf")
    }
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
    fn rejects_unrelated_directory() -> Result<()> {
        let temp = tempfile::tempdir()?;
        assert!(Cluster::open(temp.path().to_owned()).is_err());
        assert_eq!(fs::read_dir(temp.path())?.count(), 0);
        Ok(())
    }
}

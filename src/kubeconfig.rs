//! Connect an installed default lab without replacing an existing user context.

use anyhow::{Context, Result};
use serde_json::Value;
use std::{env, fs, path::Path};

/// Existing contexts are user data. Only install a default on a clean profile.
pub fn connect(dir: &Path) -> Result<()> {
    if env::var_os("KUBECONFIG").is_some() {
        println!("KUBECONFIG is set. Use winkube kubectl for this lab.");
        return Ok(());
    }
    let home = env::var_os("USERPROFILE").context("USERPROFILE missing")?;
    let config = Path::new(&home).join(".kube/config");
    if !install_default(dir, &config)? {
        println!("Kept existing kubeconfig. Use winkube kubectl for this lab.");
    }
    Ok(())
}

fn install_default(dir: &Path, config: &Path) -> Result<bool> {
    let pki = dir.join("pki");
    let mut doc: Value = serde_json::from_slice(&fs::read(pki.join("admin.conf"))?)?;
    for path in [
        "/clusters/0/cluster/certificate-authority",
        "/users/0/user/client-certificate",
        "/users/0/user/client-key",
    ] {
        let item = doc.pointer_mut(path).context("invalid lab configuration")?;
        let name = item.as_str().context("missing certificate path")?;
        *item = serde_json::to_value(pki.join(name))?;
    }
    let bytes = serde_json::to_vec_pretty(&doc)?;
    if config.try_exists()? {
        return Ok(fs::read(config)? == bytes);
    }
    fs::create_dir_all(config.parent().context("missing config parent")?)?;
    // Never overwrite a file created between the existence check and creation.
    use std::io::Write;
    let mut file = fs::File::create_new(config)?;
    file.write_all(&bytes)?;
    Ok(true)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn references_keys_and_preserves_other_contexts() -> Result<()> {
        let root = tempfile::tempdir()?;
        let dir = root.path().join("lab");
        let cluster = crate::cluster::Cluster::open(dir.clone())?;
        let config = root.path().join(".kube/config");
        assert!(install_default(&dir, &config)?);
        assert!(install_default(&dir, &config)?);
        let doc: Value = serde_json::from_slice(&fs::read(&config)?)?;
        assert_eq!(
            doc["users"][0]["user"]["client-key"],
            serde_json::to_value(cluster.dir.join("pki").join("admin.key"))?
        );
        fs::write(&config, "existing user configuration")?;
        assert!(!install_default(&dir, &config)?);
        assert_eq!(fs::read_to_string(config)?, "existing user configuration");
        Ok(())
    }
}

//! Offline certificate replacement. The old public CA is the durable
//! runtime owner identifier, independent of the currently trusted issuer.
use crate::{credentials, lifecycle::Lab, private, worker};
use anyhow::{Context, Result, ensure};
use std::{fs, io::Write, path::Path};

fn finish(dir: &Path) -> Result<()> {
    let pending = dir.join("renew.pending");
    let record = fs::read_to_string(&pending)?;
    let stamp = record.parse::<u128>()?;
    let backup = dir.join(format!("retired-pki-{stamp}"));
    let pki = dir.join("pki");
    let next = dir.join("pki.next");
    if next.try_exists()? {
        credentials::check(&next)?;
        if !backup.try_exists()? {
            fs::rename(&pki, &backup)?;
        }
        ensure!(!pki.try_exists()?, "ambiguous certificate replacement");
        fs::rename(&next, &pki)?;
    }
    ensure!(
        backup.is_dir() && pki.join("admin.conf").is_file(),
        "incomplete certificate replacement"
    );
    fs::remove_file(pending)?;
    println!(
        "Replaced local certificates. Keep {} private.",
        backup.display()
    );
    Ok(())
}

/// Resume a committed directory exchange before loading the kubeconfig.
pub fn recover(dir: &Path) -> Result<()> {
    if !dir.join("renew.pending").try_exists()? {
        return Ok(());
    }
    let lock = fs::File::options()
        .write(true)
        .open(dir.join("cluster.lock"))?;
    lock.try_lock()
        .context("stop the lab before completing renewal")?;
    if dir.join("renew.pending").try_exists()? {
        finish(dir)?;
    }
    Ok(())
}

/// Issue fresh local certificates without changing etcd data, service
/// account signing keys, provider ownership or the configured Service IP.
pub fn renew(lab: &Lab) -> Result<()> {
    let dir = &lab.dir;
    let pki = dir.join("pki");
    ensure!(pki.join("admin.conf").is_file(), "no initialized lab");
    private::validate_lab(dir)?;
    let _command = lab.lock_command()?;
    let _lab =
        crate::cluster::Cluster::open(dir.clone()).context("stop the lab before renewing")?;
    ensure!(
        worker::active(dir)?.is_none(),
        "finish worker cleanup with down before renewing"
    );
    ensure!(
        credentials::enrolled(&pki)?.is_empty(),
        "retire enrolled workers before replacing trust. Re-enroll them afterward"
    );
    let next = dir.join("pki.next");
    let stamp = time::OffsetDateTime::now_utc()
        .unix_timestamp_nanos()
        .to_string();
    if next.try_exists()? {
        // No commit record exists. Preserve incomplete staging rather than
        // assuming that anything at that path can be discarded.
        fs::rename(&next, dir.join(format!("incomplete-pki-{stamp}")))?;
    }
    let cidr = match fs::read_to_string(pki.join("service-cidr")) {
        Ok(c) => c,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => "10.96.0.0/12".into(),
        Err(e) => return Err(e.into()),
    };
    fs::create_dir(&next)?;
    credentials::generate_for(&next, &lab.profile.endpoint(), cidr.trim())?;
    credentials::aggregation(&next)?;
    if let Some(plan) = &lab.profile.linux {
        plan.initialize(&next)?;
        println!("Rejoin the external Linux workers before startup.");
    }
    for file in ["sa.key", "sa.pub"] {
        fs::copy(pki.join(file), next.join(file))?;
    }
    let owner = pki.join("runtime-owner.pem");
    let original = if owner.try_exists()? {
        owner
    } else {
        pki.join("ca.crt")
    };
    ensure!(
        fs::copy(original, next.join("runtime-owner.pem"))? > 0,
        "missing original lab identity"
    );
    if pki.join("worker").is_dir() {
        credentials::worker_group(&next, lab.profile.node.count())?;
    }
    credentials::check(&next)?;
    let tmp = dir.join(format!("renew-{stamp}.tmp"));
    let mut journal = fs::File::create_new(&tmp)?;
    journal.write_all(stamp.as_bytes())?;
    journal.sync_all()?;
    drop(journal);
    fs::rename(tmp, dir.join("renew.pending"))?;
    finish(dir)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{cluster::Cluster, profile::Profile};
    fn lab(dir: &Path) -> Result<Lab> {
        drop(Cluster::open(dir.to_owned())?);
        Ok(Lab {
            dir: dir.to_owned(),
            profile: Profile::default(),
            backend: None,
            bin: dir.to_owned(),
        })
    }
    #[test]
    fn offline_reissue_preserves_provider_and_service_accounts() -> Result<()> {
        let temp = tempfile::tempdir()?;
        let lab = lab(&temp.path().join("lab"))?;
        let pki = lab.dir.join("pki");
        let original = fs::read(pki.join("ca.crt"))?;
        let key = fs::read(pki.join("sa.key"))?;
        credentials::worker_group(&pki, 1)?;
        for _ in 0..2 {
            let previous = fs::read(pki.join("admin.crt"))?;
            renew(&lab)?;
            assert_ne!(previous, fs::read(pki.join("admin.crt"))?);
            assert_ne!(original, fs::read(pki.join("ca.crt"))?);
            assert_eq!(original, fs::read(pki.join("runtime-owner.pem"))?);
            assert_eq!(key, fs::read(pki.join("sa.key"))?);
            assert!(pki.join("worker/node.key").is_file());
        }
        Ok(())
    }

    #[test]
    fn resume_rename_boundaries() -> Result<()> {
        for phase in 0..=2 {
            let temp = tempfile::tempdir()?;
            let lab = lab(&temp.path().join("lab"))?;
            let d = &lab.dir;
            fs::create_dir(d.join("pki.next"))?;
            credentials::generate(&d.join("pki.next"), &lab.profile.endpoint())?;
            let new_key = fs::read(d.join("pki.next/admin.crt"))?;
            fs::write(d.join("renew.pending"), "123")?;
            if phase >= 1 {
                fs::rename(d.join("pki"), d.join("retired-pki-123"))?;
            }
            if phase == 2 {
                fs::rename(d.join("pki.next"), d.join("pki"))?;
            }
            recover(d)?;
            assert_eq!(fs::read(d.join("pki/admin.crt"))?, new_key);
            assert!(!d.join("renew.pending").exists());
        }
        Ok(())
    }
}

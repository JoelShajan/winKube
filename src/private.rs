//! Verify lab ownership before using restored state. Windows checks access
//! at open time, but a directory can also grant other accounts access.
use anyhow::{Context, Result, ensure};
use std::{
    fs, io,
    mem::size_of_val,
    os::windows::{
        ffi::OsStrExt,
        fs::MetadataExt,
        io::{FromRawHandle, OwnedHandle},
    },
    path::Path,
    ptr::null_mut,
};
use windows_sys::Win32::{
    Foundation::LocalFree,
    Security::{
        ACCESS_ALLOWED_ACE, ACE_HEADER,
        Authorization::{GetNamedSecurityInfoW, SE_FILE_OBJECT},
        DACL_SECURITY_INFORMATION, EqualSid, GetAce, GetSecurityDescriptorControl,
        GetTokenInformation, IsValidAcl, IsValidSid, IsWellKnownSid, OWNER_SECURITY_INFORMATION,
        PSID, SE_DACL_PROTECTED, TOKEN_OWNER, TOKEN_QUERY, TOKEN_USER, TokenOwner, TokenUser,
        WinCreatorOwnerRightsSid, WinLocalSystemSid,
    },
    Storage::FileSystem::FILE_ATTRIBUTE_REPARSE_POINT,
    System::{
        SystemServices::{ACCESS_ALLOWED_ACE_TYPE, ACCESS_DENIED_ACE_TYPE},
        Threading::{GetCurrentProcess, OpenProcessToken},
    },
};

// TOKEN_USER and TOKEN_OWNER each contain a pointer into the return buffer.
// Heap allocation keeps the pointers stable when the wrapper moves.
struct Identity {
    user: Box<[usize; 32]>,
    owner: Box<[usize; 32]>,
}

impl Identity {
    fn current() -> Result<Self> {
        let mut handle = null_mut();
        // SAFETY: The process pseudo-handle is borrowed and the output slot is writable.
        if unsafe { OpenProcessToken(GetCurrentProcess(), TOKEN_QUERY, &mut handle) } == 0 {
            return Err(io::Error::last_os_error().into());
        }
        // SAFETY: OpenProcessToken created a new owned handle.
        let _token = unsafe { OwnedHandle::from_raw_handle(handle) };
        let mut ids = Self {
            user: Box::default(),
            owner: Box::default(),
        };
        for (kind, buf) in [(TokenUser, &mut ids.user), (TokenOwner, &mut ids.owner)] {
            let mut written = 0;
            // SAFETY: Each suitably aligned buffer holds a token header and the maximum
            // size Windows SID. The API checks its byte length before writing.
            if unsafe {
                GetTokenInformation(
                    handle,
                    kind,
                    buf.as_mut_ptr().cast(),
                    size_of_val(&**buf) as u32,
                    &mut written,
                )
            } == 0
            {
                return Err(io::Error::last_os_error().into());
            }
        }
        Ok(ids)
    }

    // SAFETY: sid must be a valid SID from the live security descriptor.
    unsafe fn mine(&self, sid: PSID) -> bool {
        // SAFETY: The token headers point into the boxed buffers held by self.
        unsafe {
            let user = (*self.user.as_ptr().cast::<TOKEN_USER>()).User.Sid;
            let owner = (*self.owner.as_ptr().cast::<TOKEN_OWNER>()).Owner;
            EqualSid(sid, user) != 0 || EqualSid(sid, owner) != 0
        }
    }

    fn verify(&self, path: &Path, protected: bool) -> Result<()> {
        let name: Vec<_> = path.as_os_str().encode_wide().chain([0]).collect();
        let (mut owner, mut acl, mut sd) = (null_mut(), null_mut(), null_mut());
        // SAFETY: name is NUL terminated. Windows populates the requested output slots.
        let error = unsafe {
            GetNamedSecurityInfoW(
                name.as_ptr(),
                SE_FILE_OBJECT,
                OWNER_SECURITY_INFORMATION | DACL_SECURITY_INFORMATION,
                &mut owner,
                null_mut(),
                &mut acl,
                null_mut(),
                &mut sd,
            )
        };
        if error != 0 {
            return Err(io::Error::from_raw_os_error(error as i32).into());
        }
        // SAFETY: owner, acl and their SIDs live inside sd until LocalFree. GetAce
        // supplies a checked ACE pointer. Read SidStart only on a standard allow ACE.
        let valid = unsafe {
            let mut control = 0;
            let mut revision = 0;
            !sd.is_null()
                && !owner.is_null()
                && IsValidSid(owner) != 0
                && self.mine(owner)
                && !acl.is_null()
                && IsValidAcl(acl) != 0
                && GetSecurityDescriptorControl(sd, &mut control, &mut revision) != 0
                && (!protected || control & SE_DACL_PROTECTED != 0)
                && (0..(*acl).AceCount).all(|index| {
                    let mut ace = null_mut();
                    if GetAce(acl, u32::from(index), &mut ace) == 0 || ace.is_null() {
                        return false;
                    }
                    match u32::from((*ace.cast::<ACE_HEADER>()).AceType) {
                        ACCESS_DENIED_ACE_TYPE => true,
                        ACCESS_ALLOWED_ACE_TYPE => {
                            // The SID's fixed header precedes its variable list
                            // of 32-bit subauthorities. Check both extents before
                            // allowing Windows to compare a SID of that length.
                            let size = usize::from((*ace.cast::<ACE_HEADER>()).AceSize);
                            let fixed = std::mem::offset_of!(ACCESS_ALLOWED_ACE, SidStart) + 8;
                            if size < fixed {
                                return false;
                            }
                            let sid: PSID = std::ptr::addr_of_mut!(
                                (*ace.cast::<ACCESS_ALLOWED_ACE>()).SidStart
                            )
                            .cast();
                            let count = *sid.cast::<u8>().add(1);
                            if fixed + 4 * usize::from(count) > size || IsValidSid(sid) == 0 {
                                return false;
                            }
                            self.mine(sid)
                                || IsWellKnownSid(sid, WinLocalSystemSid) != 0
                                || IsWellKnownSid(sid, WinCreatorOwnerRightsSid) != 0
                        }
                        _ => false,
                    }
                })
        };
        // SAFETY: The only allocation returned by GetNamedSecurityInfoW is sd.
        unsafe {
            LocalFree(sd);
        }
        ensure!(
            valid,
            "untrusted owner or permissions on {}",
            path.display()
        );
        Ok(())
    }
}

fn inspect(ids: &Identity, path: &Path, root: bool, depth: usize) -> Result<()> {
    let info = fs::symlink_metadata(path)?;
    ensure!(
        info.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT == 0,
        "refusing a reparse point in lab state: {}",
        path.display()
    );
    ids.verify(path, root)?;
    if !root && info.is_dir() {
        ensure!(depth < 4, "unexpected credential directory depth");
        for entry in fs::read_dir(path)? {
            inspect(ids, &entry?.path(), false, depth + 1)?;
        }
    }
    Ok(())
}

/// Require a protected lab root and private credentials. Do not traverse
/// the live etcd store or user backups on every CLI invocation.
pub fn validate_lab(dir: &Path) -> Result<()> {
    let ids = Identity::current()?;
    inspect(&ids, dir, true, 0).context("verify private lab directory")?;
    // Check stable ownership boundaries in the database without walking
    // live WALs, snapshots, or unrelated backup directories.
    for name in [
        "data",
        "data/member",
        "data/member/snap",
        "data/member/wal",
        "data/member/snap/db",
    ] {
        let path = dir.join(name);
        match fs::symlink_metadata(&path) {
            Ok(info) => {
                ensure!(
                    info.file_attributes() & FILE_ATTRIBUTE_REPARSE_POINT == 0,
                    "untrusted database path"
                );
                ids.verify(&path, false)?;
            }
            Err(e) if e.kind() == io::ErrorKind::NotFound => (),
            Err(e) => return Err(e.into()),
        }
    }
    for name in [
        "pki",
        "pki.new",
        "pki.next",
        "pki.previous",
        "worker.session.tmp",
        "worker.ready",
        "worker.ready.tmp",
        "worker.key",
        "worker.name",
        "worker.session",
        "worker.cleanup",
        "worker.stop",
        "enrollment.lock",
        "worker.cleanup.tmp",
        "cluster.lock",
        "command.lock",
        "cluster.toml",
        "renew.pending",
    ] {
        let path = dir.join(name);
        match fs::symlink_metadata(&path) {
            Ok(_) => inspect(&ids, &path, false, 0)?,
            Err(e) if e.kind() == io::ErrorKind::NotFound => (),
            Err(e) => return Err(e.into()),
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn reject_unprotected_restore() -> Result<()> {
        let tmp = tempfile::tempdir()?;
        let lab = tmp.path().join("lab");
        fs::create_dir(&lab)?;
        assert!(validate_lab(&lab).is_err());
        fs::remove_dir(&lab)?;
        crate::windows::create_private_dir(&lab)?;
        fs::create_dir(lab.join("pki"))?;
        fs::write(lab.join("pki/key"), b"fixture")?;
        validate_lab(&lab)
    }
}

//! Windows process, file security and console operations used by the launcher.

use anyhow::{Context, Result, ensure};
use std::{
    io,
    mem::{size_of, zeroed},
    os::windows::{
        ffi::OsStrExt,
        io::{AsRawHandle, FromRawHandle, OwnedHandle},
    },
    path::Path,
    ptr::{null, null_mut},
};
use windows_sys::Win32::{
    Foundation::LocalFree,
    Security::{
        Authorization::{ConvertStringSecurityDescriptorToSecurityDescriptorW, SDDL_REVISION_1},
        SECURITY_ATTRIBUTES,
    },
    Storage::FileSystem::CreateDirectoryW,
    System::{JobObjects::*, Threading::GetCurrentProcess},
};

/// Put the supervisor itself in the job before spawning anything. Windows
/// assigns descendants at birth, including when the supervisor crashes.
pub fn supervise_descendants(profile: &crate::profile::Profile) -> Result<OwnedHandle> {
    // SAFETY: Both optional arguments are null. The handle is non-inheritable.
    let raw = unsafe { CreateJobObjectW(null(), null()) };
    if raw.is_null() {
        return Err(io::Error::last_os_error()).context("create Windows job");
    }
    // SAFETY: CreateJobObjectW returned a fresh handle with sole ownership.
    let job = unsafe { OwnedHandle::from_raw_handle(raw) };
    // SAFETY: This C structure contains numeric fields and nullable pointers.
    let mut limits: JOBOBJECT_EXTENDED_LIMIT_INFORMATION = unsafe { zeroed() };
    limits.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
    if let Some(mib) = profile.memory_mib {
        limits.BasicLimitInformation.LimitFlags |= JOB_OBJECT_LIMIT_JOB_MEMORY;
        limits.JobMemoryLimit = mib * 1024 * 1024;
    }
    if let Some(percent) = profile.cpu_percent {
        let rate = JOBOBJECT_CPU_RATE_CONTROL_INFORMATION {
            ControlFlags: JOB_OBJECT_CPU_RATE_CONTROL_ENABLE | JOB_OBJECT_CPU_RATE_CONTROL_HARD_CAP,
            Anonymous: JOBOBJECT_CPU_RATE_CONTROL_INFORMATION_0 {
                CpuRate: percent * 100,
            },
        };
        // SAFETY: This job handle is live and rate matches the selected Windows information class.
        if unsafe {
            SetInformationJobObject(
                raw,
                JobObjectCpuRateControlInformation,
                (&raw const rate).cast(),
                size_of::<JOBOBJECT_CPU_RATE_CONTROL_INFORMATION>() as u32,
            )
        } == 0
        {
            return Err(io::Error::last_os_error()).context("apply CPU rate cap");
        }
    }
    // SAFETY: The buffer has the required layout and is live for the duration
    // of both calls. GetCurrentProcess returns a borrowed pseudo-handle.
    let ok = unsafe {
        SetInformationJobObject(
            job.as_raw_handle(),
            JobObjectExtendedLimitInformation,
            (&raw const limits).cast(),
            size_of::<JOBOBJECT_EXTENDED_LIMIT_INFORMATION>() as u32,
        ) != 0
            && AssignProcessToJobObject(job.as_raw_handle(), GetCurrentProcess()) != 0
    };
    if !ok {
        return Err(io::Error::last_os_error()).context("configure Windows process supervision");
    }
    Ok(job)
}

/// Apply the protected ACL at creation time, before the first key is written.
pub fn create_private_dir(path: &Path) -> Result<()> {
    let mut name: Vec<u16> = path.as_os_str().encode_wide().collect();
    ensure!(!name.contains(&0), "invalid directory name");
    name.push(0);
    // Inherit full access for the object's owner and LocalSystem only.
    let acl: Vec<u16> = "D:P(A;OICI;FA;;;OW)(A;OICI;FA;;;SY)\0"
        .encode_utf16()
        .collect();
    let mut descriptor = null_mut();
    // SAFETY: acl is terminated. The out pointer receives a LocalAlloc buffer.
    if unsafe {
        ConvertStringSecurityDescriptorToSecurityDescriptorW(
            acl.as_ptr(),
            SDDL_REVISION_1,
            &mut descriptor,
            null_mut(),
        )
    } == 0
    {
        return Err(io::Error::last_os_error()).context("create private ACL");
    }
    let attrs = SECURITY_ATTRIBUTES {
        nLength: size_of::<SECURITY_ATTRIBUTES>() as u32,
        lpSecurityDescriptor: descriptor,
        bInheritHandle: 0,
    };
    // SAFETY: Both the path and the descriptor outlive CreateDirectoryW.
    let ok = unsafe { CreateDirectoryW(name.as_ptr(), &attrs) };
    let error = io::Error::last_os_error();
    // SAFETY: The descriptor came from the successful conversion above.
    unsafe {
        LocalFree(descriptor);
    }
    if ok == 0 {
        return Err(error).with_context(|| format!("create {}", path.display()));
    }
    Ok(())
}

/// Only signal the process group created for this child. Never broadcast.
pub fn request_shutdown(child: &mut std::process::Child) -> Result<()> {
    use windows_sys::Win32::System::Console::{CTRL_BREAK_EVENT, GenerateConsoleCtrlEvent};
    if child.try_wait()?.is_none() {
        // SAFETY: The child owns a live process handle. Its PID identifies
        // the console process group created by the supervisor.
        if unsafe { GenerateConsoleCtrlEvent(CTRL_BREAK_EVENT, child.id()) } == 0 {
            return Err(io::Error::last_os_error()).context("send Ctrl+Break");
        }
    }
    Ok(())
}

/// The launcher exits after startup. Its background child must not keep
/// PowerShell's original capture pipes alive in addition to its own logs.
pub fn detach_stdio() -> Result<()> {
    use windows_sys::Win32::{
        Foundation::{HANDLE_FLAG_INHERIT, INVALID_HANDLE_VALUE, SetHandleInformation},
        System::Console::{GetStdHandle, STD_ERROR_HANDLE, STD_INPUT_HANDLE, STD_OUTPUT_HANDLE},
    };
    for kind in [STD_INPUT_HANDLE, STD_OUTPUT_HANDLE, STD_ERROR_HANDLE] {
        // SAFETY: GetStdHandle returns a borrowed handle. The launcher is
        // single-threaded, and this changes only its own inheritance flags.
        unsafe {
            let handle = GetStdHandle(kind);
            if !handle.is_null()
                && handle != INVALID_HANDLE_VALUE
                && SetHandleInformation(handle, HANDLE_FLAG_INHERIT, 0) == 0
            {
                return Err(io::Error::last_os_error()).context("detach launcher stream");
            }
        }
    }
    Ok(())
}

/// Decode certificate validity using Windows' X.509 parser. Validation of
/// trust and peer identity remains the responsibility of the TLS clients.
pub(crate) fn certificate_dates(
    der: &[u8],
) -> Result<(time::OffsetDateTime, time::OffsetDateTime)> {
    use windows_sys::Win32::{
        Foundation::FILETIME,
        Security::Cryptography::{
            CertCreateCertificateContext, CertFreeCertificateContext, X509_ASN_ENCODING,
        },
    };
    fn to_time(stamp: FILETIME) -> Result<time::OffsetDateTime> {
        let ticks = u64::from(stamp.dwHighDateTime) << 32 | u64::from(stamp.dwLowDateTime);
        // FILETIME counts 100 ns ticks since 1601-01-01.
        let seconds = i64::try_from(ticks / 10_000_000)? - 11_644_473_600;
        Ok(time::OffsetDateTime::from_unix_timestamp(seconds)?)
    }
    // SAFETY: The slice remains valid during parsing. The API copies the
    // DER data and returns either a complete context or a null pointer.
    let cert = unsafe {
        CertCreateCertificateContext(X509_ASN_ENCODING, der.as_ptr(), der.len().try_into()?)
    };
    if cert.is_null() {
        return Err(io::Error::last_os_error().into());
    }
    // SAFETY: The context owns its decoded CERT_INFO. Copy both values
    // before releasing the sole context reference.
    let (begin, end) = unsafe {
        let info = &*(*cert).pCertInfo;
        (info.NotBefore, info.NotAfter)
    };
    // SAFETY: This successful create call owns one reference, released once.
    if unsafe { CertFreeCertificateContext(cert) } == 0 {
        return Err(io::Error::last_os_error().into());
    }
    Ok((to_time(begin)?, to_time(end)?))
}

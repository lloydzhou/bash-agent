use anyhow::{Result, bail};
use std::ffi::{CString, c_char, c_int};
use std::os::unix::ffi::OsStrExt;
use std::path::Path;

unsafe extern "C" {
    fn acp_worker_arg(arg: *const c_char) -> c_int;

    fn acp_run(
        exe: *const c_char,
        args: *const *const c_char,
        arg_count: usize,
        model: *const c_char,
        home: *const c_char,
        name: *const c_char,
        auth_missing: c_int,
    ) -> c_int;
}

pub fn worker_arg(arg: &str) -> Result<bool> {
    let arg = CString::new(arg)?;
    match unsafe { acp_worker_arg(arg.as_ptr()) } {
        0 => Ok(false),
        1 => Ok(true),
        _ => bail!("invalid ACP worker lock"),
    }
}

pub fn run(args: &[String], model: &str, home: &Path, auth_missing: bool) -> Result<()> {
    let exe = CString::new(std::env::current_exe()?.as_os_str().as_bytes())?;
    let storage = CString::new(home.as_os_str().as_bytes())?;
    let model = CString::new(model)?;
    let strings = args
        .iter()
        .map(|arg| CString::new(arg.as_str()))
        .collect::<Result<Vec<_>, _>>()?;
    let flags = strings.iter().map(|arg| arg.as_ptr()).collect::<Vec<_>>();
    // ACP owns no references after it has joined all turn workers and returned.
    let status = unsafe {
        acp_run(
            exe.as_ptr(),
            flags.as_ptr(),
            flags.len(),
            model.as_ptr(),
            storage.as_ptr(),
            c"rustagent".as_ptr(),
            c_int::from(auth_missing),
        )
    };
    if status != 0 {
        bail!("ACP server exited with status {status}");
    }
    Ok(())
}

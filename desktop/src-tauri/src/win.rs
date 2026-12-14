//! The few Windows calls the shell makes on its own: whether a process lives,
//! ending one, and which user serves a named pipe.

use std::io;
use windows_sys::Win32::Foundation::{CloseHandle, HANDLE, WAIT_TIMEOUT};
use windows_sys::Win32::Security::{GetLengthSid, GetTokenInformation, TokenUser, TOKEN_QUERY, TOKEN_USER};
use windows_sys::Win32::System::Pipes::GetNamedPipeServerProcessId;
use windows_sys::Win32::System::Threading::{
    GetCurrentProcessId, OpenProcess, OpenProcessToken, TerminateProcess, WaitForSingleObject, PROCESS_ACCESS_RIGHTS,
    PROCESS_QUERY_LIMITED_INFORMATION, PROCESS_SYNCHRONIZE, PROCESS_TERMINATE,
};

/// A handle closed when dropped.
struct Owned(HANDLE);

impl Drop for Owned {
    fn drop(&mut self) {
        unsafe { CloseHandle(self.0) };
    }
}

fn open_process(pid: u32, access: PROCESS_ACCESS_RIGHTS) -> io::Result<Owned> {
    let handle = unsafe { OpenProcess(access, 0, pid) };
    if handle.is_null() {
        return Err(io::Error::last_os_error());
    }
    Ok(Owned(handle))
}

/// Whether the process pid is still running.
pub fn alive(pid: u32) -> bool {
    match open_process(pid, PROCESS_SYNCHRONIZE | PROCESS_QUERY_LIMITED_INFORMATION) {
        Ok(process) => (unsafe { WaitForSingleObject(process.0, 0) }) == WAIT_TIMEOUT,
        Err(_) => false,
    }
}

/// Ends the process pid at once.
pub fn kill(pid: u32) {
    if let Ok(process) = open_process(pid, PROCESS_TERMINATE) {
        unsafe { TerminateProcess(process.0, 1) };
    }
}

/// The security identifier of the user process pid runs as.
fn user_of(pid: u32) -> io::Result<Vec<u8>> {
    let process = open_process(pid, PROCESS_QUERY_LIMITED_INFORMATION)?;
    let mut token: HANDLE = std::ptr::null_mut();
    if unsafe { OpenProcessToken(process.0, TOKEN_QUERY, &mut token) } == 0 {
        return Err(io::Error::last_os_error());
    }
    let token = Owned(token);
    let mut len = 0u32;
    unsafe { GetTokenInformation(token.0, TokenUser, std::ptr::null_mut(), 0, &mut len) };
    if len == 0 {
        return Err(io::Error::last_os_error());
    }
    // u64 words keep TOKEN_USER, which starts with a pointer, aligned.
    let mut buf = vec![0u64; (len as usize).div_ceil(8)];
    if unsafe { GetTokenInformation(token.0, TokenUser, buf.as_mut_ptr().cast(), len, &mut len) } == 0 {
        return Err(io::Error::last_os_error());
    }
    let sid = unsafe { (*buf.as_ptr().cast::<TOKEN_USER>()).User.Sid };
    let sid_len = unsafe { GetLengthSid(sid) } as usize;
    Ok(unsafe { std::slice::from_raw_parts(sid.cast::<u8>(), sid_len) }.to_vec())
}

/// Refuses a pipe served by a process of another user. Pipe names are global
/// on a computer, so anyone could create Bee's pipe before Bee does; only a
/// pipe whose server runs as this user is Bee's.
pub fn check_pipe_server(pipe: HANDLE) -> io::Result<()> {
    let mut pid = 0u32;
    if unsafe { GetNamedPipeServerProcessId(pipe, &mut pid) } == 0 {
        return Err(io::Error::last_os_error());
    }
    let me = user_of(unsafe { GetCurrentProcessId() })?;
    match user_of(pid) {
        Ok(server) if server == me => Ok(()),
        _ => Err(io::Error::new(io::ErrorKind::PermissionDenied, format!("the control pipe is served by process {pid} of another user"))),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::os::windows::io::AsRawHandle;
    use std::process::{Command, Stdio};

    #[test]
    fn this_process_is_alive() {
        assert!(alive(std::process::id()));
    }

    #[test]
    fn kill_ends_a_process() {
        let mut child = Command::new("ping").args(["-n", "30", "127.0.0.1"]).stdout(Stdio::null()).spawn().unwrap();
        let pid = child.id();
        assert!(alive(pid));
        kill(pid);
        assert!(!child.wait().unwrap().success());
        assert!(!alive(pid));
    }

    #[tokio::test]
    async fn a_pipe_served_by_this_user_is_accepted() {
        use tokio::net::windows::named_pipe::{ClientOptions, ServerOptions};
        let name = format!(r"\\.\pipe\bee-desktop-test-{}", std::process::id());
        let _server = ServerOptions::new().first_pipe_instance(true).create(&name).unwrap();
        let client = ClientOptions::new().open(&name).unwrap();
        check_pipe_server(client.as_raw_handle()).unwrap();
    }
}

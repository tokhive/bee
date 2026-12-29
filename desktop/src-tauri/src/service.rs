//! Keeps a Bee background service running for the app.
//!
//! If a Bee already serves the control socket (one started from the command
//! line or by a system service), the app uses it and never stops it. Otherwise
//! the app starts its bundled `bee run --desktop`, restarts it with backoff
//! when it exits, and stops it gracefully when the app quits: it asks first
//! (SIGTERM; on Windows, which has no such signal for a process without a
//! console, by closing Bee's standard input) so Bee can tell Hive and finish
//! its requests, and only kills it when that takes too long.

use crate::control::Control;
use serde::Serialize;
use std::path::PathBuf;
use std::process::Stdio;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Mutex;
use std::time::{Duration, Instant};
use tokio::process::{Child, ChildStdin, Command};
use tokio::sync::Notify;

/// How the background service is running, as the app reports it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum ServiceState {
    /// Waiting for Bee to answer.
    Starting,
    /// The app's own Bee answers.
    Running,
    /// A Bee the app did not start answers; quitting the app leaves it.
    External,
    /// No Bee answers and the app's own one could not be started.
    Stopped,
}

pub struct Service {
    pub config: PathBuf,
    pub control: Control,
    bee: PathBuf,
    /// Never start the bundled Bee; only use one that is already running.
    attach_only: bool,
    /// Where Bee's output goes; inherited when None.
    log_dir: Option<PathBuf>,
    child: Mutex<Option<u32>>,
    /// The pipe on the app's own Bee's standard input, held open while it
    /// runs: Bee stops when it closes (`--stop-with-parent`).
    stdin: Mutex<Option<ChildStdin>>,
    quitting: AtomicBool,
    stopped: Notify,
    state: Mutex<ServiceState>,
    changed: Notify,
    /// Cuts a restart's backoff short when the person asks to try again.
    retry: Notify,
    /// The login shell's PATH, read once before the first Bee starts: None
    /// until then, Some("") when there is none to add.
    shell_path: Mutex<Option<String>>,
    /// The review CLIs the person chose (BEE_CLAUDE_BIN, BEE_AGY_BIN).
    review_cli: Mutex<ReviewCli>,
}

/// The review CLIs the person chose in the app, given to the Bee it starts.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct ReviewCli {
    pub claude: Option<String>,
    pub agy: Option<String>,
}

/// How long the Bee may drain in-flight work after the app asks it to stop.
const DRAIN_BUDGET: Duration = Duration::from_secs(10);

/// How long a stopping Bee may take before it is killed. This covers
/// DRAIN_BUDGET, report (2s), close (1s), review cleanup (7s) and exit overhead.
const STOP_GRACE: Duration = Duration::from_secs(25);

/// How long a killed Bee may take to be gone.
const KILL_WAIT: Duration = Duration::from_secs(5);

impl Service {
    pub fn new(config: PathBuf, bee: PathBuf, attach_only: bool) -> Self {
        let address = crate::control::address(&config);
        Self {
            config,
            control: Control::new(address),
            bee,
            attach_only,
            log_dir: None,
            child: Mutex::new(None),
            stdin: Mutex::new(None),
            quitting: AtomicBool::new(false),
            stopped: Notify::new(),
            state: Mutex::new(ServiceState::Starting),
            changed: Notify::new(),
            retry: Notify::new(),
            shell_path: Mutex::new(None),
            review_cli: Mutex::new(ReviewCli::default()),
        }
    }

    /// Keeps the output of the Bee this service starts in dir.
    pub fn with_log_dir(mut self, dir: PathBuf) -> Self {
        self.log_dir = Some(dir);
        self
    }

    /// Sets the review CLIs the next Bee started gets; true when they changed.
    pub fn set_review_cli(&self, cli: ReviewCli) -> bool {
        let mut current = self.review_cli.lock().unwrap();
        let changed = *current != cli;
        *current = cli;
        changed
    }

    pub fn state(&self) -> ServiceState {
        *self.state.lock().unwrap()
    }

    /// Resolves when the service state may have changed.
    pub async fn changed(&self) {
        self.changed.notified().await
    }

    fn set_state(&self, state: ServiceState) {
        let mut current = self.state.lock().unwrap();
        if *current != state {
            eprintln!("[bee-desktop] service {:?} -> {:?}", *current, state);
            *current = state;
            drop(current);
            self.changed.notify_waiters();
        }
    }

    /// Tries again now instead of after the backoff.
    pub fn retry(&self) {
        self.retry.notify_one();
    }

    /// Restarts the app's own Bee, for a setting that only applies when it
    /// starts: asks it to stop (which it answers by telling Hive and finishing
    /// its requests) and starts the next one at once instead of
    /// after the backoff. Returns false when there is no Bee of the app's own.
    pub fn restart(self: &std::sync::Arc<Self>) -> bool {
        let Some(pid) = *self.child.lock().unwrap() else { return false };
        self.ask_to_stop(pid);
        self.retry();
        let service = self.clone();
        // Called from a command thread, which is not inside a runtime.
        tauri::async_runtime::spawn(async move {
            let deadline = Instant::now() + STOP_GRACE;
            while Instant::now() < deadline {
                tokio::time::sleep(Duration::from_millis(100)).await;
                if *service.child.lock().unwrap() != Some(pid) {
                    return;
                }
            }
            // Still the same child after the grace period: it is stuck.
            eprintln!("[bee-desktop] bee did not stop within {STOP_GRACE:?}; killing it");
            kill(pid);
        });
        true
    }

    /// Waits for the backoff to pass, or for a retry; a retry starts the
    /// backoff over.
    async fn back_off(&self, delay: &mut Duration) {
        tokio::select! {
            _ = tokio::time::sleep(*delay) => *delay = (*delay * 2).min(Duration::from_secs(30)),
            _ = self.retry.notified() => *delay = Duration::from_secs(1),
        }
    }

    async fn answers(&self) -> bool {
        self.control.get("/v1/overview").await.is_ok()
    }

    /// Runs until the app quits.
    pub async fn run(&self) {
        let mut delay = Duration::from_secs(1);
        while !self.quitting.load(Ordering::SeqCst) {
            if self.answers().await {
                // Someone else's Bee; watch it until it goes away.
                self.set_state(ServiceState::External);
                while !self.quitting.load(Ordering::SeqCst) && self.answers().await {
                    tokio::time::sleep(Duration::from_secs(2)).await;
                }
                continue;
            }
            if self.attach_only {
                self.set_state(ServiceState::Stopped);
                let mut wait = Duration::from_secs(1);
                self.back_off(&mut wait).await;
                continue;
            }
            self.set_state(ServiceState::Starting);
            if self.shell_path.lock().unwrap().is_none() {
                let path = crate::shellpath::login_shell_path().await.unwrap_or_default();
                *self.shell_path.lock().unwrap() = Some(path);
            }
            let mut child = match self.spawn() {
                Ok(child) => child,
                Err(_) if self.quitting.load(Ordering::SeqCst) => break,
                Err(err) => {
                    eprintln!("[bee-desktop] cannot start bee: {err}");
                    self.set_state(ServiceState::Stopped);
                    self.back_off(&mut delay).await;
                    continue;
                }
            };
            let started = Instant::now();
            let ready = self.wait_ready(&mut child).await;
            if ready {
                self.set_state(ServiceState::Running);
            }
            let status = child.wait().await;
            *self.child.lock().unwrap() = None;
            self.stdin.lock().unwrap().take();
            if self.quitting.load(Ordering::SeqCst) {
                break;
            }
            eprintln!("[bee-desktop] bee exited: {status:?}");
            self.set_state(ServiceState::Stopped);
            if started.elapsed() > Duration::from_secs(60) {
                delay = Duration::from_secs(1);
            }
            self.back_off(&mut delay).await;
        }
        self.stopped.notify_waiters();
    }

    fn spawn(&self) -> std::io::Result<Child> {
        // Bee gets a pipe on its standard input that this app holds open for as
        // long as the child lives (in `stdin`). When the app goes
        // away, however it ends, even by being killed, the system closes the
        // pipe and Bee stops itself rather than running on with no app.
        let drain_budget = format!("{}s", DRAIN_BUDGET.as_secs());
        let mut command = Command::new(&self.bee);
        command
            .args([
                "run",
                "--desktop",
                "--stop-with-parent",
                "--drain-timeout",
                &drain_budget,
                "--config",
            ])
            .arg(&self.config)
            .stdin(Stdio::piped());
        // Bee looks for claude and agy on PATH: add the login shell's to the
        // app's short one, and name the ones the person chose.
        if let Some(extra) = self.shell_path.lock().unwrap().as_deref().filter(|p| !p.is_empty()) {
            let current = std::env::var("PATH").unwrap_or_default();
            command.env("PATH", crate::shellpath::merge(&current, extra));
        }
        let cli = self.review_cli.lock().unwrap().clone();
        if let Some(path) = cli.claude {
            command.env("BEE_CLAUDE_BIN", path);
        }
        if let Some(path) = cli.agy {
            command.env("BEE_AGY_BIN", path);
        }
        if let Some(dir) = &self.log_dir {
            match crate::logs::open(dir).and_then(|file| Ok((file.try_clone()?, file))) {
                Ok((out, err)) => {
                    command.stdout(Stdio::from(out)).stderr(Stdio::from(err));
                }
                Err(err) => eprintln!("[bee-desktop] cannot keep bee's log in {}: {err}", dir.display()),
            }
        }
        // A console program started from a windowed app would open a console
        // window of its own.
        #[cfg(windows)]
        command.creation_flags(windows_sys::Win32::System::Threading::CREATE_NO_WINDOW);
        // Held until the new Bee is on record. Stopping sets `quitting` before
        // it looks for a child, so either this sees that and starts none, or
        // stopping finds the one started here.
        let mut current = self.child.lock().unwrap();
        if self.quitting.load(Ordering::SeqCst) {
            return Err(std::io::Error::new(std::io::ErrorKind::Interrupted, "the app is quitting"));
        }
        let mut child = command
            .kill_on_drop(false)
            .spawn()?;
        // Taken out of `Child`, which closes it before waiting.
        *self.stdin.lock().unwrap() = child.stdin.take();
        *current = child.id();
        drop(current);
        eprintln!("[bee-desktop] started bee pid={:?}", child.id());
        Ok(child)
    }

    /// Waits for the new Bee's socket to answer, or for it to exit.
    async fn wait_ready(&self, child: &mut Child) -> bool {
        let deadline = Instant::now() + Duration::from_secs(15);
        while Instant::now() < deadline {
            if let Ok(Some(_)) = child.try_wait() {
                return false;
            }
            if self.answers().await {
                return true;
            }
            tokio::time::sleep(Duration::from_millis(200)).await;
        }
        false
    }

    /// True when quitting the app would stop sharing.
    pub fn owns_bee(&self) -> bool {
        self.child.lock().unwrap().is_some()
    }

    /// Stops the app's own Bee from the thread that is exiting the app, which
    /// cannot await. macOS may end the process from the system's own quit
    /// (the app menu, the Dock, the system shutting down) without waiting for
    /// the asynchronous stop, which would leave Bee running with no app.
    pub fn stop_blocking(&self) {
        self.quitting.store(true, Ordering::SeqCst);
        let pid = *self.child.lock().unwrap();
        let Some(pid) = pid else { return };
        self.ask_to_stop(pid);
        let deadline = Instant::now() + STOP_GRACE;
        // Bee is reaped here rather than left to the service's loop: while
        // this thread blocks the main thread, a task waiting on it (a tray
        // update) can keep the runtime from reaping, and an unreaped Bee
        // still looks alive, which held a Cmd+Q for the whole grace period.
        while !reap(pid) {
            if Instant::now() >= deadline {
                eprintln!("[bee-desktop] bee did not stop within {STOP_GRACE:?}; killing it");
                if !kill_and_wait(pid) {
                    eprintln!("[bee-desktop] the killed bee is still there after {KILL_WAIT:?}");
                }
                return;
            }
            std::thread::sleep(Duration::from_millis(50));
        }
    }

    /// Asks the app's own Bee, pid, to stop.
    fn ask_to_stop(&self, pid: u32) {
        #[cfg(unix)]
        terminate(pid);
        #[cfg(not(unix))]
        {
            let _ = pid;
            self.stdin.lock().unwrap().take();
        }
    }

    /// Stops the app's own Bee, if any, and returns once it has exited.
    pub async fn stop(&self) {
        self.quitting.store(true, Ordering::SeqCst);
        let pid = *self.child.lock().unwrap();
        let Some(pid) = pid else { return };
        let stopped = self.stopped.notified();
        self.ask_to_stop(pid);
        if tokio::time::timeout(STOP_GRACE, stopped).await.is_err() {
            eprintln!("[bee-desktop] bee did not stop within {STOP_GRACE:?}; killing it");
            kill(pid);
        }
    }
}

#[cfg(unix)]
fn alive(pid: u32) -> bool {
    use nix::sys::signal::kill as send;
    use nix::unistd::Pid;
    send(Pid::from_raw(pid as i32), None).is_ok()
}

#[cfg(windows)]
fn alive(pid: u32) -> bool {
    crate::win::alive(pid)
}

/// Collects the child pid if it has exited and says whether it is gone,
/// also when something else has already collected it.
#[cfg(unix)]
fn reap(pid: u32) -> bool {
    use nix::errno::Errno;
    use nix::sys::wait::{waitpid, WaitPidFlag, WaitStatus};
    use nix::unistd::Pid;
    match waitpid(Pid::from_raw(pid as i32), Some(WaitPidFlag::WNOHANG)) {
        Ok(WaitStatus::StillAlive) => false,
        Ok(_) | Err(Errno::ECHILD) => true,
        Err(_) => !alive(pid),
    }
}

/// Windows leaves no zombie to collect: an exited process is gone.
#[cfg(windows)]
fn reap(pid: u32) -> bool {
    !alive(pid)
}

#[cfg(unix)]
fn terminate(pid: u32) {
    use nix::sys::signal::{kill as send, Signal};
    use nix::unistd::Pid;
    let _ = send(Pid::from_raw(pid as i32), Signal::SIGTERM);
}

#[cfg(unix)]
fn kill(pid: u32) {
    use nix::sys::signal::{kill as send, Signal};
    use nix::unistd::Pid;
    let _ = send(Pid::from_raw(pid as i32), Signal::SIGKILL);
}

#[cfg(windows)]
fn kill(pid: u32) {
    crate::win::kill(pid)
}

/// Ends the process pid and waits until it is gone, which on Windows also
/// means that its file can be replaced: ending a process only starts that. False
/// when it is still there after KILL_WAIT.
fn kill_and_wait(pid: u32) -> bool {
    kill(pid);
    let deadline = Instant::now() + KILL_WAIT;
    while !reap(pid) {
        if Instant::now() >= deadline {
            return false;
        }
        std::thread::sleep(Duration::from_millis(20));
    }
    true
}

#[cfg(all(test, unix))]
mod tests {
    use super::*;

    #[tokio::test]
    async fn no_bee_starts_once_the_app_is_quitting() {
        let service = Service::new(PathBuf::from("/tmp/none/bee.json"), PathBuf::from("true"), false);
        // As when stopping comes between the service's check and its start.
        service.stop_blocking();
        assert!(service.spawn().is_err());
        assert!(!service.owns_bee());
    }

    #[test]
    fn stop_blocking_ends_a_bee_that_is_still_running() {
        let service = Service::new(PathBuf::from("/tmp/none/bee.json"), PathBuf::from("bee"), true);
        let child = std::process::Command::new("sleep").arg("30").spawn().unwrap();
        let pid = child.id();
        *service.child.lock().unwrap() = Some(pid);
        // Nothing else reaps it, as when Cmd+Q blocks the main thread and the
        // service's loop cannot run: an exited Bee must not look alive.
        let started = Instant::now();
        service.stop_blocking();
        assert!(started.elapsed() < Duration::from_secs(5), "took {:?}", started.elapsed());
        assert!(service.quitting.load(Ordering::SeqCst));
        assert!(!alive(pid), "sleep was left a zombie");
    }

    #[test]
    fn stop_blocking_accepts_a_bee_reaped_elsewhere() {
        let service = Service::new(PathBuf::from("/tmp/none/bee.json"), PathBuf::from("bee"), true);
        let mut child = std::process::Command::new("sleep").arg("30").spawn().unwrap();
        *service.child.lock().unwrap() = Some(child.id());
        child.kill().unwrap();
        child.wait().unwrap();
        let started = Instant::now();
        service.stop_blocking();
        assert!(started.elapsed() < Duration::from_millis(500), "took {:?}", started.elapsed());
    }

    #[tokio::test]
    async fn waiting_for_bee_keeps_its_stdin_open_until_it_is_let_go() {
        // `cat` ends when its stdin closes, as Bee does with --stop-with-parent.
        let service = Service::new(PathBuf::from("/tmp/none/bee.json"), PathBuf::from("bee"), true);
        let mut child = Command::new("cat").stdin(Stdio::piped()).spawn().unwrap();
        *service.stdin.lock().unwrap() = child.stdin.take();
        let pid = child.id().unwrap();
        let still_running = tokio::select! {
            _ = child.wait() => false,
            running = async {
                tokio::time::sleep(Duration::from_millis(400)).await;
                alive(pid)
            } => running,
        };
        assert!(still_running, "waiting closed the child's stdin");
        // Letting the pipe go, as asking Bee to stop does on Windows, ends it.
        service.stdin.lock().unwrap().take();
        let status = tokio::time::timeout(Duration::from_secs(2), child.wait()).await.expect("cat kept running").unwrap();
        assert!(status.success());
    }

    #[tokio::test]
    async fn restart_stops_the_running_bee_and_cuts_the_backoff_short() {
        let service = std::sync::Arc::new(Service::new(PathBuf::from("/tmp/none/bee.json"), PathBuf::from("bee"), true));
        let mut child = tokio::process::Command::new("sleep").arg("30").spawn().unwrap();
        *service.child.lock().unwrap() = child.id();
        assert!(service.restart());
        let status = tokio::time::timeout(Duration::from_secs(5), child.wait()).await.expect("sleep was not stopped").unwrap();
        assert!(!status.success(), "sleep ended by a signal, not by itself");
        // The next Bee is wanted at once: the retry is waiting for the loop.
        tokio::time::timeout(Duration::from_secs(1), service.retry.notified()).await.expect("no retry was asked for");
        // And the app is not quitting.
        assert!(!service.quitting.load(Ordering::SeqCst));
    }

    #[test]
    fn restart_can_be_asked_for_outside_an_async_context() {
        // A Tauri command runs on a plain thread; this panicked there with "no reactor running".
        let service = std::sync::Arc::new(Service::new(PathBuf::from("/tmp/none/bee.json"), PathBuf::from("bee"), true));
        let mut child = std::process::Command::new("sleep").arg("30").spawn().unwrap();
        *service.child.lock().unwrap() = Some(child.id());
        assert!(service.restart());
        assert!(!child.wait().unwrap().success(), "sleep ended by a signal, not by itself");
    }

    #[tokio::test]
    async fn restart_without_a_bee_of_its_own_does_nothing() {
        let service = std::sync::Arc::new(Service::new(PathBuf::from("/tmp/none/bee.json"), PathBuf::from("bee"), true));
        assert!(!service.restart());
    }

    #[test]
    fn stop_blocking_without_a_bee_returns_at_once() {
        let service = Service::new(PathBuf::from("/tmp/none/bee.json"), PathBuf::from("bee"), true);
        let started = Instant::now();
        service.stop_blocking();
        assert!(started.elapsed() < Duration::from_millis(500));
    }
}

/// Runs where BEE_TEST_BEE names a bee binary, as CI does on Windows: the app
/// starts it, reaches its control interface and asks it to stop, which on
/// Windows means closing its standard input.
#[cfg(test)]
mod live_tests {
    use super::*;

    #[test]
    fn a_killed_process_is_gone_afterwards() {
        let mut command = if cfg!(windows) {
            let mut ping = std::process::Command::new("ping");
            ping.args(["-n", "30", "127.0.0.1"]);
            ping
        } else {
            let mut sleep = std::process::Command::new("sleep");
            sleep.arg("30");
            sleep
        };
        let child = command.stdout(Stdio::null()).spawn().unwrap();
        assert!(alive(child.id()));
        assert!(kill_and_wait(child.id()));
        assert!(!alive(child.id()));
    }

    #[tokio::test]
    async fn the_app_starts_reaches_and_stops_a_real_bee() {
        let Some(bee) = std::env::var_os("BEE_TEST_BEE") else { return };
        let dir = std::env::temp_dir().join(format!("bee-live-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let service = Service::new(dir.join("bee.json"), PathBuf::from(bee), false);
        let mut child = service.spawn().unwrap();
        let pid = child.id().unwrap();
        assert!(service.wait_ready(&mut child).await, "bee did not answer on {}", service.control.socket().display());
        let overview = service.control.get("/v1/overview").await.unwrap();
        assert_eq!(overview["mode"], "desktop", "{overview}");
        service.ask_to_stop(pid);
        let status = tokio::time::timeout(STOP_GRACE, child.wait()).await.expect("bee did not stop when asked").unwrap();
        eprintln!("bee stopped: {status:?}");
        let _ = std::fs::remove_dir_all(&dir);
    }

    /// What an update on Windows relies on: once stop_blocking returns, the
    /// installer can replace the bee that was running.
    #[test]
    fn a_stopped_bee_can_be_replaced() {
        let Some(bee) = std::env::var_os("BEE_TEST_BEE") else { return };
        let dir = std::env::temp_dir().join(format!("bee-replace-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        let copy = dir.join(if cfg!(windows) { "bee.exe" } else { "bee" });
        std::fs::copy(bee, &copy).unwrap();
        let runtime = tokio::runtime::Runtime::new().unwrap();
        let service = std::sync::Arc::new(Service::new(dir.join("bee.json"), copy.clone(), false));
        let running = service.clone();
        runtime.spawn(async move { running.run().await });
        let deadline = Instant::now() + Duration::from_secs(20);
        while service.state() != ServiceState::Running {
            assert!(Instant::now() < deadline, "bee did not start");
            std::thread::sleep(Duration::from_millis(50));
        }
        if cfg!(windows) {
            assert!(std::fs::OpenOptions::new().write(true).open(&copy).is_err(), "Windows let a running bee be written");
        }
        service.stop_blocking();
        std::fs::OpenOptions::new().write(true).open(&copy).expect("the stopped bee is still in use");
        drop(runtime);
        let _ = std::fs::remove_dir_all(&dir);
    }
}

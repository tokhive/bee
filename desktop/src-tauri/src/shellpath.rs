//! The PATH of the person's login shell, for the Bee the app starts.
//!
//! An app started from Finder, the Dock or at login gets the system's short
//! PATH, so a Bee it starts would not find the `claude` or `agy` the person
//! installed in `~/.local/bin`, Homebrew or a Node version manager. Bee looks
//! in those places itself; this adds whatever else the person's shell puts on
//! PATH. Only PATH is taken: other variables (an `ANTHROPIC_BASE_URL`, say)
//! would make Bee refuse the review CLIs, and proxies come from the app's own
//! network setting.

use std::time::Duration;

/// How long the shell may take to start and print its PATH.
const TIMEOUT: Duration = Duration::from_secs(3);
const MARK: &str = "__BEE_SHELL_PATH__";

/// Shells that understand `-i -l -c` and `printf` the POSIX way. Others (fish,
/// nushell, …) are skipped rather than guessed at.
const SHELLS: [&str; 7] = ["zsh", "bash", "sh", "dash", "ksh", "mksh", "yash"];

/// Runs the login shell once and returns its PATH, or None when there is no
/// usable shell, it takes too long or prints nothing recognisable.
#[cfg(unix)]
pub async fn login_shell_path() -> Option<String> {
    read_shell(&std::env::var("SHELL").ok()?).await
}

#[cfg(unix)]
async fn read_shell(shell: &str) -> Option<String> {
    let name = std::path::Path::new(&shell).file_name()?.to_str()?;
    if !SHELLS.contains(&name) {
        eprintln!("[bee-desktop] shell {name} not read for PATH");
        return None;
    }
    let script = format!("printf '\\n{MARK}%s{MARK}\\n' \"$PATH\"");
    let child = tokio::process::Command::new(shell)
        .args(["-i", "-l", "-c", &script])
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::null())
        .kill_on_drop(true)
        .spawn()
        .ok()?;
    let output = match tokio::time::timeout(TIMEOUT, child.wait_with_output()).await {
        Ok(Ok(output)) => output,
        Ok(Err(err)) => {
            eprintln!("[bee-desktop] shell PATH not read: {err}");
            return None;
        }
        Err(_) => {
            eprintln!("[bee-desktop] shell PATH not read within {TIMEOUT:?}");
            return None;
        }
    };
    parse(&String::from_utf8_lossy(&output.stdout))
}

#[cfg(not(unix))]
pub async fn login_shell_path() -> Option<String> {
    None
}

/// The PATH between the marks, ignoring whatever the shell's startup files
/// printed around it.
fn parse(out: &str) -> Option<String> {
    let start = out.find(MARK)? + MARK.len();
    let len = out[start..].find(MARK)?;
    let path = out[start..start + len].trim();
    (!path.is_empty()).then(|| path.to_string())
}

/// `current` followed by the directories of `extra` it does not have yet.
/// The app's own entries keep their order and come first.
#[cfg_attr(not(unix), allow(dead_code))]
pub fn merge(current: &str, extra: &str) -> String {
    let separator = if cfg!(windows) { ';' } else { ':' };
    let mut entries: Vec<&str> = current.split(separator).filter(|e| !e.is_empty()).collect();
    for entry in extra.split(separator) {
        if !entry.is_empty() && !entries.contains(&entry) {
            entries.push(entry);
        }
    }
    entries.join(&separator.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_between_marks_despite_noise() {
        let out = format!("Welcome!\n\n{MARK}/opt/homebrew/bin:/usr/bin{MARK}\nbye\n");
        assert_eq!(parse(&out).as_deref(), Some("/opt/homebrew/bin:/usr/bin"));
        assert_eq!(parse("no marks"), None);
        assert_eq!(parse(&format!("{MARK}{MARK}")), None);
        assert_eq!(parse(&format!("{MARK}/usr/bin")), None);
    }

    #[cfg(unix)]
    #[test]
    fn merge_appends_only_new_entries() {
        assert_eq!(merge("/usr/bin:/bin", "/opt/homebrew/bin:/usr/bin:/Users/me/.local/bin"), "/usr/bin:/bin:/opt/homebrew/bin:/Users/me/.local/bin");
        assert_eq!(merge("", "/a"), "/a");
        assert_eq!(merge("/a", ""), "/a");
    }

    #[cfg(unix)]
    #[tokio::test]
    async fn reads_a_posix_shell_and_skips_others() {
        assert!(read_shell("/bin/sh").await.is_some_and(|p| p.contains("/bin")));
        assert!(read_shell("/usr/local/bin/fish").await.is_none());
    }
}

//! Decides when to tell the person something needs them. Only problems they
//! must act on raise a notification, never ones that clear by themselves, and
//! the same problem at most once a day.

use crate::service::ServiceState;
use crate::state::Snapshot;
use serde_json::Value;
use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// How long the same problem stays quiet after it was raised.
pub const QUIET: Duration = Duration::from_secs(24 * 60 * 60);

/// How long Bee may stay stopped before the person is told.
pub const STOPPED_GRACE: Duration = Duration::from_secs(60);

/// One problem: a stable key for de-duplication and the code that explains it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Alert {
    pub key: String,
    pub code: String,
    /// The platform it concerns, if any.
    pub platform: Option<String>,
    /// The platform's account is one Bee signed in to in the browser, which
    /// the window signs in again, not the official client.
    pub browser: bool,
}

/// The problems in a snapshot that need the person. `stopped_for` is how long
/// the service has been stopped, if it is.
pub fn alerts(snapshot: &Snapshot, stopped_for: Option<Duration>) -> Vec<Alert> {
    let mut found = Vec::new();
    if snapshot.service == ServiceState::Stopped && stopped_for.is_some_and(|d| d >= STOPPED_GRACE) {
        found.push(Alert { key: "service:stopped".into(), code: "service_stopped".into(), platform: None, browser: false });
    }
    let Some(overview) = &snapshot.overview else { return found };
    match overview["binding"].as_str() {
        Some("replaced") => found.push(Alert { key: "binding:replaced".into(), code: "BEE-DEVICE-REPLACED".into(), platform: None, browser: false }),
        Some("invalid") => found.push(Alert { key: "binding:invalid".into(), code: "BEE-HIVE-CREDENTIAL".into(), platform: None, browser: false }),
        _ => {}
    }
    // PR review tasks are on, yet a review CLI was refused or agy is not
    // ready: the person must fix it before that CLI takes tasks again.
    if let Some(review) = snapshot.review.as_ref().filter(|r| r["enabled"] == true) {
        for executor in review["executors"].as_array().into_iter().flatten() {
            let (Some(name), Some(state)) = (executor["executor"].as_str(), executor["state"].as_str()) else { continue };
            if matches!(state, "blocked" | "not_ready") {
                found.push(Alert { key: format!("review:{name}:{state}"), code: format!("review_{state}"), platform: Some(format!("review:{name}")), browser: false });
            }
        }
    }
    for (platform, state) in &snapshot.platforms {
        // What the person must fix, but not an offline Bee: the app says that on its own.
        let status = crate::state::status_id(state);
        if crate::state::needs_person(status) && status != "offline" {
            // Unverified has no reason: Google's notice is the cause.
            let code = state["status"]["reason"].as_str().or(state["sharing"]["reason"].as_str()).filter(|r| !r.is_empty()).unwrap_or(status).to_string();
            let browser = platform == "google"
                || overview["accounts"].as_array().is_some_and(|accounts| accounts.iter().any(|a| a["platform"] == platform.as_str() && a["source"] == "oauth"));
            found.push(Alert { key: format!("{platform}:{code}"), code, platform: Some(platform.clone()), browser });
        }
    }
    found
}

/// When each problem was last raised, kept across restarts so a relaunch does
/// not repeat today's notifications.
pub struct History {
    path: PathBuf,
    raised: BTreeMap<String, u64>,
}

fn now() -> u64 {
    SystemTime::now().duration_since(UNIX_EPOCH).map(|d| d.as_secs()).unwrap_or(0)
}

impl History {
    pub fn load(dir: &Path) -> Self {
        let path = dir.join("notifications.json");
        let raised = std::fs::read(&path).ok().and_then(|raw| serde_json::from_slice(&raw).ok()).unwrap_or_default();
        Self { path, raised }
    }

    /// Records the alert and reports whether it may be raised now.
    pub fn admit(&mut self, alert: &Alert) -> bool {
        self.admit_at(alert, now())
    }

    fn admit_at(&mut self, alert: &Alert, at: u64) -> bool {
        if let Some(last) = self.raised.get(&alert.key) {
            if at.saturating_sub(*last) < QUIET.as_secs() {
                return false;
            }
        }
        self.raised.insert(alert.key.clone(), at);
        self.raised.retain(|_, last| at.saturating_sub(*last) < QUIET.as_secs());
        if let Some(dir) = self.path.parent() {
            let _ = std::fs::create_dir_all(dir);
        }
        let _ = std::fs::write(&self.path, serde_json::to_vec(&self.raised).unwrap_or_default());
        true
    }
}

/// The notification's title and body for an alert, from Bee's explanation of
/// its code in the person's language, with words of our own when Bee has none.
pub fn message(alert: &Alert, explanations: &BTreeMap<String, Value>, language: &str) -> (String, String) {
    let zh = language == "zh";
    if let Some(executor) = alert.platform.as_deref().and_then(|p| p.strip_prefix("review:")) {
        let cli = if executor == "agy" { "Antigravity CLI" } else { "Claude Code" };
        return match (alert.code.as_str(), zh) {
            ("review_blocked", true) => (format!("PR 审查 · {cli} 被拒绝"), "检测到第三方 API 设置，这台电脑不再用它接审查任务。打开 Bee 查看原因。".into()),
            ("review_blocked", false) => (format!("PR review · {cli} refused"), "A third-party API setting was found, so this computer no longer takes reviews with it. Open Bee to see why.".into()),
            (_, true) => (format!("PR 审查 · {cli} 未就绪"), "它暂时不能接审查任务。打开 Bee 查看原因和处理办法。".into()),
            (_, false) => (format!("PR review · {cli} not ready"), "It can't take review tasks for now. Open Bee to see what to do.".into()),
        };
    }
    let platform = alert.platform.as_deref().map(crate::tray::platform_name);
    if let Some(e) = explanations.get(&alert.code) {
        let title = e["title"][language].as_str().unwrap_or_default();
        let mut body = e["fix"][language].as_str().unwrap_or_default();
        // Bee signs this account in itself; here the window does it, not a terminal.
        let again;
        if alert.browser && e["action"] == "relogin" {
            let name = platform.unwrap_or_default();
            again = if language == "zh" { format!("打开 Bee，点“重新授权”，在浏览器里重新登录同一个 {name} 账号。") } else { format!("Open Bee, choose Sign in again and sign in to the same {name} account in the browser.") };
            body = &again;
        }
        if !title.is_empty() {
            let title = match platform {
                Some(p) => format!("{p} · {title}"),
                None => title.to_string(),
            };
            return (title, body.to_string());
        }
    }
    match alert.code.as_str() {
        "service_stopped" if zh => ("Bee 后台服务没有运行".into(), "暂时无法共享。打开 Bee 查看原因。".into()),
        "service_stopped" => ("Bee's background service is not running".into(), "Sharing has stopped. Open Bee to see why.".into()),
        _ if zh => (format!("{} 需要你处理", platform.unwrap_or("Bee")), "打开 Bee 查看原因和处理办法。".into()),
        _ => (format!("{} needs you", platform.unwrap_or("Bee")), "Open Bee to see what happened and what to do.".into()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn snapshot(service: ServiceState, overview: Value, platforms: &[(&str, &str, &str)]) -> Snapshot {
        let platforms = platforms.iter().map(|(p, s, r)| (p.to_string(), json!({"status": {"id": s, "reason": r}}))).collect();
        Snapshot::new(service, Some(overview), platforms)
    }

    #[test]
    fn only_what_the_person_must_handle() {
        let paired = json!({"binding": "paired", "connection": "connected", "accounts": [{}, {}]});
        let s = snapshot(ServiceState::Running, paired.clone(), &[("claude", "rejected", "claude_authorization_rejected"), ("openai", "exhausted", "quota_exhausted")]);
        let found = alerts(&s, None);
        assert_eq!(found, vec![Alert { key: "claude:claude_authorization_rejected".into(), code: "claude_authorization_rejected".into(), platform: Some("claude".into()), browser: false }]);
        let s = snapshot(ServiceState::Running, json!({"binding": "replaced"}), &[]);
        assert_eq!(alerts(&s, None)[0].key, "binding:replaced");
        let stopped = Snapshot::new(ServiceState::Stopped, None, BTreeMap::new());
        assert!(alerts(&stopped, Some(Duration::from_secs(5))).is_empty(), "a short stop is a restart, not a problem");
        assert_eq!(alerts(&stopped, Some(STOPPED_GRACE))[0].key, "service:stopped");
    }

    #[test]
    fn review_cli_refused_while_reviews_are_on() {
        let paired = json!({"binding": "paired", "connection": "connected"});
        let mut s = snapshot(ServiceState::Running, paired, &[]);
        let executors = json!([{"executor": "claude", "state": "blocked"}, {"executor": "agy", "state": "missing"}]);
        s.review = Some(json!({"enabled": false, "executors": executors}));
        assert!(alerts(&s, None).is_empty(), "reviews are off");
        s.review = Some(json!({"enabled": true, "executors": executors}));
        let found = alerts(&s, None);
        assert_eq!(found.len(), 1, "a CLI that is not installed needs no notification: {found:?}");
        assert_eq!(found[0].key, "review:claude:blocked");
        let (title, _) = message(&found[0], &BTreeMap::new(), "zh");
        assert_eq!(title, "PR 审查 · Claude Code 被拒绝");
    }

    #[test]
    fn once_a_day() {
        let dir = std::env::temp_dir().join(format!("bee-alerts-{}", std::process::id()));
        let alert = Alert { key: "claude:x".into(), code: "x".into(), platform: None, browser: false };
        let mut history = History::load(&dir);
        assert!(history.admit_at(&alert, 1_000));
        assert!(!history.admit_at(&alert, 1_000 + 3_600));
        // A relaunch remembers.
        let mut history = History::load(&dir);
        assert!(!history.admit_at(&alert, 1_000 + 7_200));
        assert!(history.admit_at(&alert, 1_000 + QUIET.as_secs()));
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn messages_use_bee_explanations() {
        let mut catalog = BTreeMap::new();
        catalog.insert("claude_authorization_rejected".to_string(), json!({"title": {"zh": "登录已失效", "en": "Sign-in expired"}, "fix": {"zh": "重新登录", "en": "Sign in again"}}));
        let alert = Alert { key: "k".into(), code: "claude_authorization_rejected".into(), platform: Some("claude".into()), browser: false };
        assert_eq!(message(&alert, &catalog, "zh"), ("Claude · 登录已失效".to_string(), "重新登录".to_string()));
        let unknown = Alert { key: "k".into(), code: "new_code".into(), platform: Some("openai".into()), browser: false };
        assert_eq!(message(&unknown, &catalog, "en").0, "OpenAI needs you");
        catalog.insert("antigravity_authorization_rejected".to_string(), json!({"action": "relogin", "title": {"zh": "登录已失效", "en": "Sign-in expired"}, "fix": {"zh": "打开终端运行 bee antigravity-login", "en": "run bee antigravity-login"}}));
        let google = Alert { key: "k".into(), code: "antigravity_authorization_rejected".into(), platform: Some("google".into()), browser: true };
        let (title, body) = message(&google, &catalog, "zh");
        assert_eq!(title, "Google · 登录已失效");
        assert!(body.contains("重新授权") && !body.contains("bee antigravity-login"), "{body}");
        // An OpenAI or Claude account Bee signed in to in the browser is signed in again there too.
        catalog.insert("codex_authorization_rejected".to_string(), json!({"action": "relogin", "title": {"zh": "登录已失效", "en": "Sign-in expired"}, "fix": {"zh": "打开终端运行 codex login", "en": "run codex login"}}));
        let codex = Alert { key: "k".into(), code: "codex_authorization_rejected".into(), platform: Some("openai".into()), browser: true };
        let (_, body) = message(&codex, &catalog, "en");
        assert!(body.contains("same OpenAI account") && !body.contains("codex login"), "{body}");
        let local = Alert { browser: false, ..codex };
        assert_eq!(message(&local, &catalog, "zh").1, "打开终端运行 codex login");
    }
}

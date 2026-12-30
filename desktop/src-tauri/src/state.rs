//! What the app knows about Bee, kept current from the control interface and
//! summarised for the tray.

use crate::service::ServiceState;
use serde::Serialize;
use serde_json::Value;
use std::collections::BTreeMap;

/// The four tray icons.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum TrayState {
    /// Every account is sharing, or waiting for something that clears by itself.
    Good,
    /// An account or the link to TokHive needs the person.
    Attention,
    /// The person paused every account.
    Paused,
    /// Bee is not running, not linked, or not connected.
    Off,
}

#[derive(Clone, Debug, Serialize)]
pub struct Snapshot {
    pub service: ServiceState,
    /// GET /v1/overview, when Bee answered.
    pub overview: Option<Value>,
    /// GET /v1/platforms/{platform} for each account's platform.
    pub platforms: BTreeMap<String, Value>,
    pub tray: TrayState,
    pub summary: String,
    /// Set while no Bee answers but another process holds the device
    /// configuration, which keeps the app's own Bee from starting.
    pub occupied: Option<crate::occupied::Occupied>,
    /// GET /v1/review, the PR review tasks, when Bee answered.
    pub review: Option<Value>,
    /// The official API keys, GET /v1/api-keys, while the device is
    /// connected: they share as accounts do.
    pub keys: Vec<Value>,
}

impl Snapshot {
    /// A snapshot with the tray's words in Chinese.
    pub fn new(service: ServiceState, overview: Option<Value>, platforms: BTreeMap<String, Value>) -> Self {
        Self::in_language(service, overview, platforms, "zh")
    }

    /// A snapshot with the tray's words in language, "zh" or "en".
    pub fn in_language(service: ServiceState, overview: Option<Value>, platforms: BTreeMap<String, Value>, language: &str) -> Self {
        let (tray, summary) = summarise(service, overview.as_ref(), &platforms, language);
        Self { service, overview, platforms, tray, summary, occupied: None, review: None, keys: Vec::new() }
    }

    /// The snapshot with the official API keys, which the tray counts with
    /// the accounts.
    pub fn with_keys(mut self, keys: Vec<Value>, language: &str) -> Self {
        (self.tray, self.summary) = summarise_with_keys(self.service, self.overview.as_ref(), &self.platforms, &keys, language);
        self.keys = keys;
        self
    }
}

/// The tray's words: the Chinese or the English of one message.
fn say(language: &str, zh: &str, en: &str) -> String {
    if language == "en" { en } else { zh }.to_string()
}

/// A platform's status, as `bee status`, Hive's device page and
/// docs.tokhive.ai/provider/account-status name it: Bee's own, or one read
/// from the coarser conclusion a Bee that predates it gives.
pub fn status_id(platform: &Value) -> &str {
    if let Some(id) = platform["status"]["id"].as_str() {
        return id;
    }
    let reason = platform["sharing"]["reason"].as_str().unwrap_or("");
    match platform["sharing"]["state"].as_str().unwrap_or("syncing") {
        "sharing" => "ready",
        "paused" => "paused",
        "offline" => "offline",
        "restricted" if reason == "banned" => "suspended",
        "restricted" => "pending",
        "waiting" => match reason {
            "quota_exhausted" => "exhausted",
            "rate_limited" => "throttled",
            "concurrency_full" => "busy",
            "device_draining" => "replacing",
            "market_not_open" => "pending",
            _ => "blocked",
        },
        "action" if reason.ends_with("_authorization_rejected") => "rejected",
        "action" if reason.ends_with("_confirmation_required") => "unconfirmed",
        "action" if reason.ends_with("_account_in_use") || reason.ends_with("_account_released") => "claimed",
        "action" if reason == "model_unavailable" => "unsupported",
        "action" => "expired",
        _ => "syncing",
    }
}

/// Whether an account in this status takes work.
pub fn taking(status: &str) -> bool {
    matches!(status, "ready" | "busy")
}

/// Whether the person must fix an account or key in this status, as the app
/// marks it.
pub fn needs_person(status: &str) -> bool {
    matches!(
        status,
        "offline" | "expired" | "rejected" | "unconfirmed" | "claimed" | "unverified" | "unsupported" | "suspended" | "invalid" | "credit" | "nomodels" | "banned" | "unreadable"
    )
}

/// An official API key's status, as the window names it (keyStatus in
/// model.ts), or None while Hive has not been asked. A key whose file Bee
/// cannot read is "unreadable" whatever Hive says of it.
pub fn key_status(key: &Value) -> Option<&'static str> {
    if !key["problem"].is_null() {
        return Some("unreadable");
    }
    let unsubmitted = !key["submission_problem"].is_null();
    let supply = &key["supply"];
    if supply.is_null() {
        // Without Hive's word, what Bee last met is all there is to say.
        return unsubmitted.then_some("unsubmitted");
    }
    let reasons: Vec<&str> = supply["reasons"].as_array().into_iter().flatten().filter_map(Value::as_str).collect();
    let has = |reason: &str| reasons.contains(&reason);
    let status = if has("banned") {
        "banned"
    } else if has("api_key_invalid") {
        "invalid"
    } else if has("api_key_out_of_credit") {
        "credit"
    } else if has("manually_paused") {
        "paused"
    } else if supply["key_fingerprint"].as_str().unwrap_or("").is_empty() || has("api_key_not_registered") || has("api_key_unverified") {
        "syncing"
    } else if has("api_key_no_models") {
        "nomodels"
    } else if has("plan_not_configured") {
        "noplan"
    } else if has("quota_exhausted") {
        "exhausted"
    } else if has("quota_unknown") {
        "noquota"
    } else if has("rate_limited") {
        // A Zhipu Coding Plan key held back is one whose window ran out; Hive
        // says so of a Kimi one by itself.
        if key["kind"] == "zhipu_coding" { "exhausted" } else { "throttled" }
    } else if has("offline") {
        "offline"
    } else if supply["ready"] == true {
        "ready"
    } else {
        "blocked"
    };
    // Hive waits for a key, or a reading of it, that Bee could not hand over. A
    // limit that ends by itself does not hide that Hive holds no key (offline).
    let waits = matches!(status, "syncing" | "noquota" | "offline") || matches!(status, "throttled" | "exhausted") && has("offline");
    if unsubmitted && waits {
        return Some("unsubmitted");
    }
    Some(status)
}

/// Decides the tray icon and the one line its menu shows.
pub fn summarise(service: ServiceState, overview: Option<&Value>, platforms: &BTreeMap<String, Value>, language: &str) -> (TrayState, String) {
    summarise_with_keys(service, overview, platforms, &[], language)
}

/// summarise, counting the official API keys with the accounts.
pub fn summarise_with_keys(service: ServiceState, overview: Option<&Value>, platforms: &BTreeMap<String, Value>, keys: &[Value], language: &str) -> (TrayState, String) {
    match service {
        ServiceState::Starting => return (TrayState::Off, say(language, "正在启动后台服务…", "Starting the background service…")),
        ServiceState::Stopped => return (TrayState::Off, say(language, "后台服务没有运行", "The background service is not running")),
        _ => {}
    }
    let Some(overview) = overview else {
        return (TrayState::Off, say(language, "后台服务没有运行", "The background service is not running"));
    };
    match overview["binding"].as_str().unwrap_or("") {
        "paired" => {}
        "replaced" => return (TrayState::Attention, say(language, "这台电脑已不再绑定", "This computer is no longer linked")),
        "invalid" => return (TrayState::Attention, say(language, "绑定已失效", "The link is no longer valid")),
        _ => return (TrayState::Off, say(language, "还没有绑定 TokHive 账号", "Not linked to a TokHive account yet")),
    }
    if overview["connection"].as_str() != Some("connected") {
        return (TrayState::Off, say(language, "正在连接 TokHive…", "Connecting to TokHive…"));
    }
    let mut states: Vec<&str> = platforms.values().map(status_id).collect();
    let accounts = overview["accounts"].as_array().map(|a| a.len()).unwrap_or(states.len()) + keys.len();
    states.extend(keys.iter().filter_map(|k| key_status(k).map(|s| -> &str { s })));
    if accounts == 0 {
        return (TrayState::Good, say(language, "还没有添加 AI 账号", "No AI accounts yet"));
    }
    if states.is_empty() {
        // Added, but Hive has not said how any of them is yet.
        return (TrayState::Good, if language == "en" { format!("{accounts} syncing") } else { format!("{accounts} 个正在同步") });
    }
    let count = |test: fn(&str) -> bool| states.iter().filter(|s| test(s)).count();
    let attention = count(needs_person);
    if attention > 0 {
        return (TrayState::Attention, if language == "en" { if attention == 1 { "1 account needs your attention".into() } else { format!("{attention} accounts need your attention") } } else { format!("{attention} 个账号需要你处理") });
    }
    let paused = count(|s| s == "paused");
    if !states.is_empty() && paused == states.len() {
        return (TrayState::Paused, say(language, "所有共享已暂停", "All sharing is paused"));
    }
    let sharing = count(taking);
    if sharing == states.len() {
        return (TrayState::Good, if language == "en" { format!("{sharing} sharing") } else { format!("{sharing} 个账号共享中") });
    }
    let syncing = count(|s| s == "syncing");
    let mut parts = Vec::new();
    for (zh, en, n) in [
        ("共享中", "sharing", sharing),
        ("正在同步", "syncing", syncing),
        ("暂时不能接单", "temporarily unavailable", states.len() - sharing - syncing - paused),
        ("已暂停", "paused", paused),
    ] {
        if n > 0 {
            parts.push(if language == "en" { format!("{n} {en}") } else { format!("{n} 个{zh}") });
        }
    }
    (TrayState::Good, parts.join(if language == "en" { ", " } else { "，" }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn platforms(states: &[&str]) -> BTreeMap<String, Value> {
        states.iter().enumerate().map(|(i, s)| (format!("p{i}"), json!({"status": {"id": s}}))).collect()
    }

    fn paired(accounts: usize) -> Value {
        json!({"binding": "paired", "connection": "connected", "accounts": vec![json!({}); accounts]})
    }

    fn key(kind: &str, reasons: &[&str], ready: bool) -> Value {
        json!({"id": "acc_k", "kind": kind, "last4": "x7Qa", "supply": {"key_fingerprint": "ab12", "reasons": reasons, "ready": ready}})
    }

    #[test]
    fn a_key_reads_as_the_window_shows_it() {
        assert_eq!(key_status(&key("openai_api", &[], true)), Some("ready"));
        assert_eq!(key_status(&key("openai_api", &["api_key_invalid", "manually_paused"], false)), Some("invalid"));
        assert_eq!(key_status(&key("openai_api", &["api_key_out_of_credit"], false)), Some("credit"));
        assert_eq!(key_status(&key("openai_api", &["manually_paused"], false)), Some("paused"));
        assert_eq!(key_status(&key("openai_api", &["api_key_not_registered"], false)), Some("syncing"));
        assert_eq!(key_status(&key("openai_api", &["rate_limited"], false)), Some("throttled"));
        assert_eq!(key_status(&key("zhipu_coding", &["rate_limited"], false)), Some("exhausted"));
        assert_eq!(key_status(&key("kimi_coding", &["rate_limited"], false)), Some("throttled"));
        assert_eq!(key_status(&key("kimi_coding", &["rate_limited", "quota_exhausted"], false)), Some("exhausted"));
        assert_eq!(key_status(&key("kimi_coding", &["quota_unknown"], false)), Some("noquota"));
        assert_eq!(key_status(&key("kimi_coding", &["plan_not_configured", "quota_unknown"], false)), Some("noplan"));
        assert_eq!(key_status(&key("openai_api", &["api_key_no_models"], false)), Some("nomodels"));
        assert_eq!(key_status(&json!({"kind": "openai_api"})), None, "Hive not asked");
        assert_eq!(key_status(&json!({"kind": "openai_api", "problem": {"code": "BEE-CONFIG-OPENAI-API-KEY"}})), Some("unreadable"));
    }

    #[test]
    fn what_bee_could_not_submit_waits_without_the_person() {
        let unsubmitted = |reasons: &[&str]| {
            let mut key = key("kimi_coding", reasons, reasons.is_empty());
            key["submission_problem"] = json!({"code": "submission_untrusted_tee", "message": "untrusted TEE release"});
            key
        };
        assert_eq!(key_status(&unsubmitted(&["quota_unknown", "offline"])), Some("unsubmitted"));
        assert_eq!(key_status(&unsubmitted(&["api_key_not_registered"])), Some("unsubmitted"));
        assert_eq!(key_status(&unsubmitted(&["manually_paused"])), Some("paused"), "what Hive knows for itself stands");
        assert_eq!(key_status(&unsubmitted(&["api_key_invalid"])), Some("invalid"));
        assert_eq!(key_status(&unsubmitted(&[])), Some("ready"));
        assert_eq!(key_status(&unsubmitted(&["rate_limited", "offline"])), Some("unsubmitted"));
        assert_eq!(key_status(&unsubmitted(&["rate_limited"])), Some("throttled"), "Hive still holds the key");
        let unanswered = json!({"kind": "kimi_coding", "submission_problem": {"code": "submission_unreachable", "message": ""}});
        assert_eq!(key_status(&unanswered), Some("unsubmitted"), "Hive could not be asked");
        let got = summarise_with_keys(ServiceState::Running, Some(&paired(1)), &platforms(&["unsubmitted"]), &[unsubmitted(&["offline"])], "zh");
        assert_eq!(got, (TrayState::Good, "2 个暂时不能接单".into()));
    }

    #[test]
    fn keys_count_with_the_accounts() {
        let keys = |k: Vec<Value>| summarise_with_keys(ServiceState::Running, Some(&paired(0)), &platforms(&[]), &k, "zh");
        assert_eq!(keys(vec![key("openai_api", &[], true)]), (TrayState::Good, "1 个账号共享中".into()));
        assert_eq!(keys(vec![key("openai_api", &[], true), key("zhipu_api", &["api_key_invalid"], false)]).0, TrayState::Attention);
        assert_eq!(keys(vec![key("openai_api", &["manually_paused"], false)]).0, TrayState::Paused);
        // Listed, though Hive has not said how it is yet.
        assert_eq!(keys(vec![json!({"kind": "openai_api"})]).1, "1 个正在同步");
        assert_eq!(keys(vec![]).1, "还没有添加 AI 账号");
        let both = summarise_with_keys(ServiceState::Running, Some(&paired(1)), &platforms(&["ready"]), &[key("openai_api", &[], true)], "en");
        assert_eq!(both, (TrayState::Good, "2 sharing".into()));
    }

    #[test]
    fn an_older_bee_reads_either_refusal_of_an_account_as_claimed() {
        for reason in ["codex_account_in_use", "claude_account_released"] {
            let platform = json!({"sharing": {"state": "action", "reason": reason}});
            assert_eq!(status_id(&platform), "claimed", "{reason}");
        }
    }

    #[test]
    fn service_and_binding_come_first() {
        assert_eq!(summarise(ServiceState::Stopped, None, &platforms(&[]), "zh").0, TrayState::Off);
        assert_eq!(summarise(ServiceState::Running, Some(&json!({"binding": "unpaired"})), &platforms(&[]), "zh").0, TrayState::Off);
        assert_eq!(summarise(ServiceState::External, Some(&json!({"binding": "replaced"})), &platforms(&[]), "zh").0, TrayState::Attention);
        assert_eq!(summarise(ServiceState::Running, Some(&json!({"binding": "paired", "connection": "connecting"})), &platforms(&[]), "zh").0, TrayState::Off);
    }

    #[test]
    fn accounts_decide_once_connected() {
        let cases: [(&[&str], TrayState, &str); 5] = [
            (&["ready", "busy"], TrayState::Good, "2 个账号共享中"),
            (&["ready", "expired"], TrayState::Attention, "1 个账号需要你处理"),
            (&["paused", "paused"], TrayState::Paused, "所有共享已暂停"),
            (&["ready", "exhausted"], TrayState::Good, "1 个共享中，1 个暂时不能接单"),
            (&["suspended"], TrayState::Attention, "1 个账号需要你处理"),
        ];
        for (states, tray, summary) in cases {
            let got = summarise(ServiceState::Running, Some(&paired(states.len())), &platforms(states), "zh");
            assert_eq!(got, (tray, summary.to_string()), "{states:?}");
        }
        assert_eq!(summarise(ServiceState::Running, Some(&paired(0)), &platforms(&[]), "zh"), (TrayState::Good, "还没有添加 AI 账号".to_string()));
    }
}

#[cfg(test)]
mod english {
    use super::*;
    use serde_json::json;

    #[test]
    fn the_tray_speaks_the_chosen_language() {
        let platforms = |states: &[&str]| -> BTreeMap<String, Value> {
            states.iter().enumerate().map(|(i, s)| (format!("p{i}"), json!({"status": {"id": s}}))).collect()
        };
        let paired = |n: usize| json!({"binding": "paired", "connection": "connected", "accounts": vec![json!({}); n]});
        let cases: [(&[&str], &str); 5] = [
            (&["ready", "ready"], "2 sharing"),
            (&["ready", "rejected"], "1 account needs your attention"),
            (&["unconfirmed", "suspended"], "2 accounts need your attention"),
            (&["paused", "paused"], "All sharing is paused"),
            (&["ready", "throttled"], "1 sharing, 1 temporarily unavailable"),
        ];
        for (states, want) in cases {
            let got = summarise(ServiceState::Running, Some(&paired(states.len())), &platforms(states), "en");
            assert_eq!(got.1, want, "{states:?}");
        }
        assert_eq!(summarise(ServiceState::Stopped, None, &platforms(&[]), "en").1, "The background service is not running");
        assert_eq!(summarise(ServiceState::Running, Some(&json!({"binding": "unpaired"})), &platforms(&[]), "en").1, "Not linked to a TokHive account yet");
        assert_eq!(summarise(ServiceState::Running, Some(&paired(0)), &platforms(&[]), "en").1, "No AI accounts yet");
        // Anything but English reads in Chinese.
        assert_eq!(summarise(ServiceState::Stopped, None, &platforms(&[]), "zh").1, "后台服务没有运行");
    }
}

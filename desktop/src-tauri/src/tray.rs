//! The tray menu: a line on how sharing goes, one line per account with the
//! one action that fits its state, then the app's own items.

use crate::state::{needs_person, status_id, Snapshot, TrayState};
use serde_json::Value;
use tauri::menu::{IsMenuItem, Menu, MenuItem, PredefinedMenuItem, Submenu};
use tauri::{AppHandle, Wry};

/// Platforms in the order the window lists them.
const PLATFORMS: [&str; 3] = ["openai", "claude", "google"];

/// What an account's line offers.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Action {
    Pause,
    Resume,
    /// Needs the person: open the window at the accounts.
    Open,
}

impl Action {
    fn name(self) -> &'static str {
        match self {
            Action::Pause => "pause",
            Action::Resume => "resume",
            Action::Open => "open",
        }
    }
}

/// One account's line.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Row {
    pub platform: String,
    pub label: String,
    pub action: Option<Action>,
}

/// Everything the tray menu shows.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Model {
    pub status: String,
    pub rows: Vec<Row>,
    /// "Add account…" in place of rows, when there is none to show.
    pub add: bool,
    pub language: String,
}

/// A menu item's request, from its id.
#[derive(Debug, PartialEq, Eq)]
pub enum Request {
    Account(String, Action),
    Add,
    Open,
    Settings,
    Quit,
}

pub fn request(id: &str) -> Option<Request> {
    match id {
        "tray:add" => return Some(Request::Add),
        "tray:open" => return Some(Request::Open),
        "tray:settings" => return Some(Request::Settings),
        "tray:quit" => return Some(Request::Quit),
        _ => {}
    }
    let rest = id.strip_prefix("tray:account:")?;
    let (platform, action) = rest.split_once(':')?;
    let action = match action {
        "pause" => Action::Pause,
        "resume" => Action::Resume,
        "open" => Action::Open,
        _ => return None,
    };
    PLATFORMS.contains(&platform).then(|| Request::Account(platform.to_string(), action))
}

pub fn platform_name(platform: &str) -> &'static str {
    match platform {
        "openai" => "OpenAI",
        "claude" => "Claude",
        "google" => "Google",
        _ => "Bee",
    }
}

fn say(language: &str, zh: &'static str, en: &'static str) -> &'static str {
    if language == "en" {
        en
    } else {
        zh
    }
}

fn status_word(status: &str, language: &str) -> &'static str {
    match status {
        "ready" => say(language, "可接单", "Ready"),
        "busy" => say(language, "满负荷", "Busy"),
        "exhausted" => say(language, "额度用完", "Exhausted"),
        "throttled" => say(language, "被限流", "Throttled"),
        "paused" => say(language, "已暂停", "Paused"),
        "offline" => say(language, "离线", "Offline"),
        "replacing" => say(language, "正在换绑", "Replacing"),
        "expired" => say(language, "登录失效", "Expired"),
        "rejected" => say(language, "授权被拒", "Rejected"),
        "unconfirmed" => say(language, "待确认账号", "Unconfirmed"),
        "claimed" => say(language, "已被占用", "Claimed"),
        "unverified" => say(language, "需要验证", "Unverified"),
        "unsupported" => say(language, "套餐不支持", "Unsupported"),
        "pending" => say(language, "等待开通", "Pending"),
        "suspended" => say(language, "已停用", "Suspended"),
        "blocked" => say(language, "无法接单", "Blocked"),
        "unsubmitted" => say(language, "无法提交凭证", "Can't submit"),
        _ => say(language, "正在同步", "Syncing"),
    }
}

/// Paused resumes; what the person must fix opens the window; the rest can
/// be paused.
fn action_of(status: &str) -> Action {
    match status {
        "paused" => Action::Resume,
        _ if needs_person(status) => Action::Open,
        _ => Action::Pause,
    }
}

/// The accounts the snapshot lists: a desktop Bee's accounts, or the sources
/// of one run from the command line.
fn platforms_of(overview: &Value) -> Vec<String> {
    let listed = overview["accounts"].as_array().map(|accounts| accounts.iter().filter_map(|a| a["platform"].as_str()).map(String::from).collect::<Vec<_>>());
    let mut names = listed.unwrap_or_else(|| overview["sources"].as_array().into_iter().flatten().filter_map(|s| s["platform"].as_str()).map(String::from).collect());
    names.retain(|p| PLATFORMS.contains(&p.as_str()));
    names.sort_by_key(|p| PLATFORMS.iter().position(|q| q == p));
    names.dedup();
    names
}

pub fn model(snapshot: &Snapshot, language: &str) -> Model {
    let mut model = Model { status: format!("Bee · {}", snapshot.summary), rows: Vec::new(), add: false, language: language.to_string() };
    let Some(overview) = snapshot.overview.as_ref() else { return model };
    if overview["binding"] == "unpaired" {
        return model;
    }
    let platforms = platforms_of(overview);
    // Without TokHive the accounts' states are unknown, and pausing cannot reach it.
    let connected = snapshot.tray != TrayState::Off && overview["binding"] == "paired" && overview["connection"] == "connected";
    if platforms.is_empty() {
        model.add = connected && overview["mode"] == "desktop";
        return model;
    }
    for platform in platforms {
        let name = platform_name(&platform);
        let row = if connected {
            let status = snapshot.platforms.get(&platform).map_or("syncing", |p| status_id(p));
            Row { label: format!("{name} · {}", status_word(status, language)), action: Some(action_of(status)), platform }
        } else {
            Row { label: format!("{name} · {}", say(language, "未连接", "Not connected")), action: None, platform }
        };
        model.rows.push(row);
    }
    model
}

fn action_text(action: Action, language: &str) -> &'static str {
    match action {
        Action::Pause => say(language, "暂停共享", "Pause sharing"),
        Action::Resume => say(language, "恢复共享", "Resume sharing"),
        Action::Open => say(language, "打开 Bee 处理…", "Open Bee to fix…"),
    }
}

/// The parts of a model that need a new menu when they change; the rest are
/// words set on the menu in place, so an open menu follows them.
fn shape(model: &Model) -> Vec<String> {
    let mut shape = vec![model.language.clone(), model.add.to_string()];
    for row in &model.rows {
        shape.push(format!("{}:{}", row.platform, row.action.map(Action::name).unwrap_or("-")));
    }
    shape
}

enum Line {
    Sub(Submenu<Wry>),
    Plain(MenuItem<Wry>),
}

/// The tray menu as built, to change its words in place.
pub struct TrayMenu {
    shape: Vec<String>,
    status: MenuItem<Wry>,
    lines: Vec<Line>,
}

fn build(app: &AppHandle, model: &Model) -> tauri::Result<(Menu<Wry>, TrayMenu)> {
    let language = model.language.as_str();
    let status = MenuItem::with_id(app, "tray:status", &model.status, false, None::<&str>)?;
    let mut lines = Vec::new();
    let mut owned: Vec<Box<dyn IsMenuItem<Wry>>> = vec![Box::new(status.clone()), Box::new(PredefinedMenuItem::separator(app)?)];
    for row in &model.rows {
        match row.action {
            Some(action) => {
                let item = MenuItem::with_id(app, format!("tray:account:{}:{}", row.platform, action.name()), action_text(action, language), true, None::<&str>)?;
                let sub = Submenu::with_id_and_items(app, format!("tray:row:{}", row.platform), &row.label, true, &[&item])?;
                owned.push(Box::new(sub.clone()));
                lines.push(Line::Sub(sub));
            }
            None => {
                let item = MenuItem::with_id(app, format!("tray:row:{}", row.platform), &row.label, false, None::<&str>)?;
                owned.push(Box::new(item.clone()));
                lines.push(Line::Plain(item));
            }
        }
    }
    if model.add {
        owned.push(Box::new(MenuItem::with_id(app, "tray:add", say(language, "添加账号…", "Add account…"), true, None::<&str>)?));
    }
    if !model.rows.is_empty() || model.add {
        owned.push(Box::new(PredefinedMenuItem::separator(app)?));
    }
    owned.push(Box::new(MenuItem::with_id(app, "tray:open", say(language, "打开 Bee", "Open Bee"), true, None::<&str>)?));
    owned.push(Box::new(MenuItem::with_id(app, "tray:settings", say(language, "设置…", "Settings…"), true, None::<&str>)?));
    owned.push(Box::new(PredefinedMenuItem::separator(app)?));
    owned.push(Box::new(MenuItem::with_id(app, "tray:quit", say(language, "退出 Bee", "Quit Bee"), true, None::<&str>)?));
    let items: Vec<&dyn IsMenuItem<Wry>> = owned.iter().map(|item| item.as_ref()).collect();
    let menu = Menu::with_items(app, &items)?;
    Ok((menu, TrayMenu { shape: shape(model), status, lines }))
}

/// Shows the model in the tray: a new menu when its shape changed, the new
/// words in place otherwise.
pub fn show(app: &AppHandle, current: &mut Option<TrayMenu>, model: &Model) {
    if let Some(menu) = current.as_ref().filter(|menu| menu.shape == shape(model)) {
        let _ = menu.status.set_text(&model.status);
        for (line, row) in menu.lines.iter().zip(&model.rows) {
            let _ = match line {
                Line::Sub(sub) => sub.set_text(&row.label),
                Line::Plain(item) => item.set_text(&row.label),
            };
        }
        return;
    }
    let Some(tray) = app.tray_by_id("main") else { return };
    match build(app, model) {
        Ok((menu, built)) => {
            if tray.set_menu(Some(menu)).is_ok() {
                *current = Some(built);
            }
        }
        Err(err) => eprintln!("[bee-desktop] tray menu not built: {err}"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::service::ServiceState;
    use serde_json::json;
    use std::collections::BTreeMap;

    fn snapshot(overview: Value, states: &[(&str, &str)]) -> Snapshot {
        let platforms: BTreeMap<String, Value> = states.iter().map(|(p, s)| (p.to_string(), json!({"status": {"id": s}}))).collect();
        Snapshot::new(ServiceState::Running, Some(overview), platforms)
    }

    fn desktop(platforms: &[&str]) -> Value {
        json!({"mode": "desktop", "binding": "paired", "connection": "connected", "accounts": platforms.iter().map(|p| json!({"platform": p})).collect::<Vec<_>>()})
    }

    #[test]
    fn each_account_offers_the_action_its_state_needs() {
        let got = model(&snapshot(desktop(&["google", "claude", "openai"]), &[("claude", "ready"), ("openai", "paused"), ("google", "rejected")]), "zh");
        let rows: Vec<(&str, Option<Action>)> = got.rows.iter().map(|r| (r.label.as_str(), r.action)).collect();
        assert_eq!(rows, vec![("OpenAI · 已暂停", Some(Action::Resume)), ("Claude · 可接单", Some(Action::Pause)), ("Google · 授权被拒", Some(Action::Open))]);
        assert!(!got.add);
        // A platform Hive has not answered for yet is syncing, and can be paused.
        let syncing = model(&snapshot(desktop(&["claude"]), &[]), "en");
        assert_eq!(syncing.rows[0].label, "Claude · Syncing");
        assert_eq!(syncing.rows[0].action, Some(Action::Pause));
        assert_eq!(model(&snapshot(desktop(&["claude"]), &[("claude", "exhausted")]), "zh").rows[0].action, Some(Action::Pause));
        let unsubmitted = model(&snapshot(desktop(&["openai"]), &[("openai", "unsubmitted")]), "zh");
        assert_eq!((unsubmitted.rows[0].label.as_str(), unsubmitted.rows[0].action), ("OpenAI · 无法提交凭证", Some(Action::Pause)));
        assert_eq!(model(&snapshot(desktop(&["claude"]), &[("claude", "suspended")]), "zh").rows[0].action, Some(Action::Open));
    }

    #[test]
    fn a_bee_without_a_status_is_read_from_its_sharing_conclusion() {
        let read = |sharing: Value| status_id(&json!({ "sharing": sharing })).to_string();
        assert_eq!(read(json!({"state": "sharing"})), "ready");
        assert_eq!(read(json!({"state": "waiting", "reason": "quota_exhausted"})), "exhausted");
        assert_eq!(read(json!({"state": "action", "reason": "claude_confirmation_required"})), "unconfirmed");
        assert_eq!(read(json!({"state": "restricted", "reason": "banned"})), "suspended");
        assert_eq!(status_id(&json!({"status": {"id": "busy"}, "sharing": {"state": "waiting"}})), "busy");
    }

    #[test]
    fn no_account_offers_to_add_one_and_nothing_connected_offers_nothing() {
        let empty = model(&snapshot(desktop(&[]), &[]), "zh");
        assert!(empty.rows.is_empty() && empty.add);
        let offline = model(&snapshot(json!({"mode": "desktop", "binding": "paired", "connection": "connecting", "accounts": [{"platform": "claude"}]}), &[]), "zh");
        assert_eq!(offline.rows, vec![Row { platform: "claude".into(), label: "Claude · 未连接".into(), action: None }]);
        assert!(!offline.add);
        let unpaired = model(&snapshot(json!({"mode": "desktop", "binding": "unpaired", "connection": "disconnected"}), &[]), "zh");
        assert!(unpaired.rows.is_empty() && !unpaired.add);
        assert!(model(&Snapshot::new(ServiceState::Stopped, None, BTreeMap::new()), "zh").rows.is_empty());
    }

    #[test]
    fn a_bee_run_from_the_command_line_lists_its_sources() {
        let cli = json!({"mode": "cli", "binding": "paired", "connection": "connected", "sources": [{"name": "claude", "platform": "claude"}, {"name": "x"}]});
        let got = model(&snapshot(cli, &[("claude", "ready")]), "zh");
        assert_eq!(got.rows.len(), 1);
        assert_eq!(got.rows[0].action, Some(Action::Pause));
        let none = json!({"mode": "cli", "binding": "paired", "connection": "connected", "sources": []});
        assert!(!model(&snapshot(none, &[]), "zh").add, "a Bee run from the command line adds accounts there");
    }

    #[test]
    fn a_change_of_words_keeps_the_menu_and_a_change_of_actions_rebuilds_it() {
        let sharing = model(&snapshot(desktop(&["claude"]), &[("claude", "ready")]), "zh");
        let waiting = model(&snapshot(desktop(&["claude"]), &[("claude", "exhausted")]), "zh");
        let paused = model(&snapshot(desktop(&["claude"]), &[("claude", "paused")]), "zh");
        assert_eq!(shape(&sharing), shape(&waiting));
        assert_ne!(shape(&sharing), shape(&paused));
        assert_ne!(shape(&sharing), shape(&model(&snapshot(desktop(&["claude"]), &[("claude", "ready")]), "en")));
    }

    #[test]
    fn menu_ids_name_their_request() {
        assert_eq!(request("tray:account:claude:pause"), Some(Request::Account("claude".into(), Action::Pause)));
        assert_eq!(request("tray:account:google:open"), Some(Request::Account("google".into(), Action::Open)));
        assert_eq!(request("tray:account:other:pause"), None);
        assert_eq!(request("tray:account:claude:delete"), None);
        assert_eq!(request("tray:settings"), Some(Request::Settings));
        assert_eq!(request("menu:settings"), None);
    }
}

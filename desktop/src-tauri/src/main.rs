// The Bee desktop app's shell: it keeps a Bee background service running,
// mirrors its state in the tray and serves it to the window.
#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod alerts;
mod bar;
mod control;
mod logs;
mod occupied;
mod power;
mod service;
mod settings;
mod shellpath;
mod state;
mod tray;
mod updates;
#[cfg(windows)]
mod win;

use hyper::Method;
use serde_json::Value;
use service::{ReviewCli, Service, ServiceState};
use state::{Snapshot, TrayState};
use std::collections::BTreeMap;
use std::path::PathBuf;
use settings::{Settings, SettingsChange, Store};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};
use tauri::image::Image;
use tauri::menu::{Menu, MenuItem, PredefinedMenuItem, Submenu};
use tauri::tray::TrayIconBuilder;
use tauri::{AppHandle, Emitter, Manager, RunEvent, WindowEvent};
use tauri_plugin_autostart::{MacosLauncher, ManagerExt};
use tauri_plugin_dialog::DialogExt;
use tauri_plugin_notification::NotificationExt;
use tauri_plugin_opener::OpenerExt;
use tokio::sync::Notify;

/// The argument the login item starts the app with: no window, tray only.
const BACKGROUND_ARG: &str = "--background";

struct Shared {
    service: Arc<Service>,
    snapshot: Mutex<Snapshot>,
    refresh: Notify,
    /// The tray menu as built, so its words change in place.
    tray_menu: Mutex<Option<tray::TrayMenu>>,
    settings: Mutex<Settings>,
    store: Mutex<Option<Store>>,
    history: Mutex<Option<alerts::History>>,
    /// Bee's explanations of reason codes, by code, once read.
    explanations: Mutex<BTreeMap<String, Value>>,
    stopped_since: Mutex<Option<Instant>>,
    /// False on a Linux desktop that shows no tray icons.
    tray_available: bool,
    updates: updates::Updates,
    /// The app's own data directory, once known.
    data_dir: Mutex<Option<PathBuf>>,
    /// Holds off idle sleep while an account shares, if the person asked.
    awake: power::Awake,
    /// Whether the menu bar or taskbar is light or dark, last we looked.
    bar: Mutex<bar::Bar>,
}

/// Whether this desktop shows tray icons. GNOME shows none unless an
/// extension provides a StatusNotifierWatcher on the session bus.
fn tray_available() -> bool {
    if !cfg!(target_os = "linux") {
        return true;
    }
    let output = std::process::Command::new("dbus-send")
        .args(["--session", "--print-reply", "--dest=org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus.NameHasOwner", "string:org.kde.StatusNotifierWatcher"])
        .output();
    match output {
        Ok(out) if out.status.success() => String::from_utf8_lossy(&out.stdout).contains("boolean true"),
        // Without dbus-send there is no telling; assume the common case.
        _ => true,
    }
}

fn notify(app: &AppHandle, title: &str, body: &str) {
    if let Err(err) = app.notification().builder().title(title).body(body).show() {
        eprintln!("[bee-desktop] notification failed: {err}");
    }
}

/// Raises a notification for each new problem that needs the person.
fn raise_alerts(app: &AppHandle, shared: &Shared, snapshot: &Snapshot) {
    let stopped_for = {
        let mut since = shared.stopped_since.lock().unwrap();
        if snapshot.service == ServiceState::Stopped {
            Some(since.get_or_insert_with(Instant::now).elapsed())
        } else {
            *since = None;
            None
        }
    };
    let settings = shared.settings.lock().unwrap().clone();
    if !settings.notify {
        return;
    }
    let found = alerts::alerts(snapshot, stopped_for);
    if found.is_empty() {
        return;
    }
    let language = settings.resolved_language();
    let explanations = shared.explanations.lock().unwrap().clone();
    let mut history = shared.history.lock().unwrap();
    let Some(history) = history.as_mut() else { return };
    for alert in found {
        if history.admit(&alert) {
            let (title, body) = alerts::message(&alert, &explanations, language);
            eprintln!("[bee-desktop] notify {}: {title}", alert.key);
            notify(app, &title, &body);
        }
    }
}

/// The device configuration the app's Bee uses: Bee's own default, unless
/// BEE_DESKTOP_CONFIG names another (for development against the mock).
fn config_path() -> PathBuf {
    if let Some(path) = std::env::var_os("BEE_DESKTOP_CONFIG") {
        return PathBuf::from(path);
    }
    dirs::config_dir().unwrap_or_else(|| PathBuf::from(".")).join("tokhive").join("bee.json")
}

/// The bundled bee, which Tauri places next to the app's executable.
fn bee_path() -> PathBuf {
    let exe = std::env::current_exe().unwrap_or_default();
    exe.parent().map(|dir| dir.join("bee")).unwrap_or_else(|| PathBuf::from("bee"))
}

fn tray_icon(state: TrayState, bar: bar::Bar) -> Image<'static> {
    use bar::Bar::{Dark, Light};
    let raw: &[u8] = match (state, bar) {
        (TrayState::Good, Light) => include_bytes!("../icons/tray-good-light.png"),
        (TrayState::Good, Dark) => include_bytes!("../icons/tray-good-dark.png"),
        (TrayState::Attention, Light) => include_bytes!("../icons/tray-attention-light.png"),
        (TrayState::Attention, Dark) => include_bytes!("../icons/tray-attention-dark.png"),
        (TrayState::Paused, Light) => include_bytes!("../icons/tray-paused-light.png"),
        (TrayState::Paused, Dark) => include_bytes!("../icons/tray-paused-dark.png"),
        (TrayState::Off, Light) => include_bytes!("../icons/tray-off-light.png"),
        (TrayState::Off, Dark) => include_bytes!("../icons/tray-off-dark.png"),
    };
    Image::from_bytes(raw).expect("tray icon")
}

/// Reads Bee's overview and each account's platform, and publishes the result.
async fn refresh(app: &AppHandle, shared: &Shared) {
    let service = shared.service.state();
    let mut overview = None;
    let mut platforms = BTreeMap::new();
    let mut review = None;
    let mut keys = Vec::new();
    if matches!(service, ServiceState::Running | ServiceState::External) {
        if let Ok(value) = shared.service.control.get("/v1/overview").await {
            let paired = value["binding"] == "paired" && value["connection"] == "connected";
            // A Bee from before PR review in the app answers 404.
            if value["binding"] == "paired" {
                review = shared.service.control.get("/v1/review").await.ok();
            }
            let names: Vec<String> = value["sources"].as_array().into_iter().flatten().filter_map(|s| s["platform"].as_str().map(String::from)).collect();
            if paired {
                for name in names {
                    if let Ok(platform) = shared.service.control.get(&format!("/v1/platforms/{name}")).await {
                        platforms.insert(name, platform);
                    }
                }
                // A Bee that adds no keys from the app answers 404.
                if let Ok(answer) = shared.service.control.get("/v1/api-keys").await {
                    keys = answer["keys"].as_array().cloned().unwrap_or_default();
                }
            }
            overview = Some(value);
        }
    }
    if overview.is_some() && shared.explanations.lock().unwrap().is_empty() {
        if let Ok(catalog) = shared.service.control.get("/v1/explanations").await {
            let entries = catalog["explanations"].as_array().cloned().unwrap_or_default();
            let mut explanations = shared.explanations.lock().unwrap();
            for entry in entries {
                if let Some(code) = entry["code"].as_str() {
                    explanations.insert(code.to_string(), entry.clone());
                }
            }
        }
    }
    let (language, prevent_sleep) = {
        let settings = shared.settings.lock().unwrap();
        (settings.resolved_language(), settings.prevent_sleep)
    };
    shared.awake.set(prevent_sleep && (power::sharing(&platforms) || power::keys_sharing(&keys)));
    let mut snapshot = Snapshot::in_language(service, overview, platforms, language).with_keys(keys, language);
    snapshot.review = review;
    // No Bee answers, yet something holds the device configuration: an older
    // Bee that serves no control interface. The app's own Bee cannot start.
    if service == ServiceState::Stopped {
        snapshot.occupied = occupied::holder(&shared.service.config);
        if snapshot.occupied.is_some() {
            snapshot.summary = if language == "en" { "An older Bee is using the configuration".into() } else { "旧版 Bee 占用了配置".into() };
        }
    }
    raise_alerts(app, shared, &snapshot);
    let changed = {
        let mut current = shared.snapshot.lock().unwrap();
        let changed = current.tray != snapshot.tray || current.summary != snapshot.summary;
        *current = snapshot.clone();
        changed
    };
    if changed {
        eprintln!("[bee-desktop] tray {:?}: {}", snapshot.tray, snapshot.summary);
        if let Some(tray) = app.tray_by_id("main") {
            let _ = tray.set_icon(Some(tray_icon(snapshot.tray, *shared.bar.lock().unwrap())));
            let _ = tray.set_tooltip(Some(format!("Bee · {}", snapshot.summary)));
        }
    }
    tray::show(app, &mut shared.tray_menu.lock().unwrap(), &tray::model(&snapshot, language));
    let _ = app.emit("bee://state", &snapshot);
}

/// Refreshes when Bee pushes a change, when the service state changes, and
/// every minute regardless, so quota and slow changes stay current.
fn watch(app: AppHandle, shared: Arc<Shared>) {
    let follower = shared.clone();
    tauri::async_runtime::spawn(async move {
        loop {
            let notify = &follower.refresh;
            let _ = follower.service.control.follow_events(|_| notify.notify_one()).await;
            tokio::time::sleep(Duration::from_secs(1)).await;
        }
    });
    let services = shared.clone();
    tauri::async_runtime::spawn(async move {
        loop {
            services.service.changed().await;
            services.refresh.notify_one();
        }
    });
    tauri::async_runtime::spawn(async move {
        loop {
            refresh(&app, &shared).await;
            let _ = tokio::time::timeout(Duration::from_secs(60), shared.refresh.notified()).await;
            // Let a burst of events settle into one read.
            tokio::time::sleep(Duration::from_millis(150)).await;
        }
    });
}

/// Swaps the tray icon between its dark and white mark when the menu bar or
/// taskbar changes between light and dark. Nothing announces that for the
/// menu bar alone (the wallpaper can darken it), so this looks every two seconds.
fn watch_bar(app: AppHandle, shared: Arc<Shared>) {
    tauri::async_runtime::spawn(async move {
        loop {
            let now = bar::current(&app);
            let changed = {
                let mut last = shared.bar.lock().unwrap();
                std::mem::replace(&mut *last, now) != now
            };
            if changed {
                eprintln!("[bee-desktop] bar {now:?}");
                let state = shared.snapshot.lock().unwrap().tray;
                if let Some(tray) = app.tray_by_id("main") {
                    let _ = tray.set_icon(Some(tray_icon(state, now)));
                }
            }
            tokio::time::sleep(Duration::from_secs(2)).await;
        }
    });
}

fn show_main(app: &AppHandle) {
    if let Some(window) = app.get_webview_window("main") {
        let _ = window.show();
        let _ = window.unminimize();
        let _ = window.set_focus();
    }
}

/// The tray's Quit. Quitting stops the app's own Bee and with it sharing, so
/// the window asks first; a Bee the app did not start keeps running, so the
/// app just quits.
fn request_quit(app: &AppHandle) {
    if app.state::<Arc<Shared>>().service.owns_bee() {
        show_main(app);
        let _ = app.emit("bee://quit-requested", ());
    } else {
        quit(app);
    }
}

/// Quits the app, stopping its own Bee first. A Bee the app did not start
/// keeps running.
fn quit(app: &AppHandle) {
    let shared = app.state::<Arc<Shared>>().inner().clone();
    let app = app.clone();
    tauri::async_runtime::spawn(async move {
        shared.service.stop().await;
        app.exit(0);
    });
}

#[tauri::command]
fn get_state(shared: tauri::State<'_, Arc<Shared>>) -> Snapshot {
    shared.snapshot.lock().unwrap().clone()
}

/// Passes a request from the window to Bee's control interface.
#[tauri::command]
async fn bee_request(shared: tauri::State<'_, Arc<Shared>>, method: String, path: String, body: Option<Value>) -> Result<Value, control::ControlError> {
    if !path.starts_with("/v1/") {
        return Err(control::ControlError { status: 400, code: "invalid_path".into(), message: "only /v1/ paths".into() });
    }
    let method = Method::from_bytes(method.as_bytes()).map_err(|_| control::ControlError { status: 400, code: "invalid_method".into(), message: method.clone() })?;
    // Only a request that changes something is worth a refresh: one after
    // each read would answer the window's polling with a new snapshot, and
    // the snapshot with another poll.
    let changes = method != Method::GET;
    let result = shared.service.control.request(method, &path, body.as_ref()).await;
    if changes {
        shared.refresh.notify_one();
    }
    result
}

#[tauri::command]
fn quit_app(app: AppHandle) {
    quit(&app);
}

/// Starts the background service again now rather than after its backoff.
#[tauri::command]
fn retry_service(shared: tauri::State<'_, Arc<Shared>>) {
    shared.service.retry();
    shared.refresh.notify_one();
}

/// Restarts the Bee the app started, for a setting that applies at start (the
/// network proxy). False when the Bee is not the app's own.
#[tauri::command]
fn restart_service(shared: tauri::State<'_, Arc<Shared>>) -> bool {
    let restarted = shared.service.restart();
    shared.refresh.notify_one();
    restarted
}

#[derive(serde::Serialize)]
struct AppInfo {
    version: String,
    /// The device configuration, shown under technical information.
    config: String,
    /// Where Bee's log is kept, shown under technical information.
    logs: String,
}

#[tauri::command]
fn app_info(app: AppHandle, shared: tauri::State<'_, Arc<Shared>>) -> AppInfo {
    AppInfo { version: app.package_info().version.to_string(), config: shared.service.config.display().to_string(), logs: logs::dir().display().to_string() }
}

/// Shows the folder that holds Bee's log in the system's file manager.
#[tauri::command]
fn open_logs(app: AppHandle) -> Result<(), control::ControlError> {
    let dir = logs::dir();
    let failed = |err: String| control::ControlError { status: 500, code: "open_failed".into(), message: err };
    std::fs::create_dir_all(&dir).map_err(|err| failed(err.to_string()))?;
    app.opener().open_path(dir.display().to_string(), None::<&str>).map_err(|err| failed(err.to_string()))
}

#[derive(serde::Serialize)]
struct LogTail {
    path: String,
    lines: Vec<String>,
    /// False while a Bee the app did not start runs: its log goes elsewhere.
    own: bool,
}

/// The last lines of the log the app keeps of its own Bee.
#[tauri::command]
fn read_log(shared: tauri::State<'_, Arc<Shared>>, lines: usize) -> LogTail {
    let dir = logs::dir();
    LogTail { path: dir.join("bee.log").display().to_string(), lines: logs::tail(&dir, lines.clamp(1, 10_000)), own: shared.service.state() != ServiceState::External }
}

/// Asks where to save Bee's diagnostic report and saves it there; None when
/// the person cancels. When Bee cannot be reached, the report says so and
/// carries what the app knows, so there is still something to send.
#[tauri::command]
async fn export_diagnostics(app: AppHandle, shared: tauri::State<'_, Arc<Shared>>) -> Result<Option<String>, control::ControlError> {
    let (tx, rx) = tokio::sync::oneshot::channel();
    app.dialog()
        .file()
        .set_file_name("bee-diagnostics.json")
        .add_filter("JSON", &["json"])
        .save_file(move |path| {
            let _ = tx.send(path);
        });
    let Some(path) = rx.await.ok().flatten().and_then(|p| p.into_path().ok()) else {
        return Ok(None);
    };
    let report = match shared.service.control.get("/v1/diagnostics").await {
        Ok(report) => report,
        Err(err) => serde_json::json!({
            "app_version": app.package_info().version.to_string(),
            "service": shared.service.state(),
            "config": shared.service.config.display().to_string(),
            "logs": logs::dir().display().to_string(),
            "error": { "code": err.code, "message": err.message },
        }),
    };
    let raw = serde_json::to_vec_pretty(&report).unwrap_or_default();
    std::fs::write(&path, raw).map_err(|err| control::ControlError { status: 500, code: "save_failed".into(), message: err.to_string() })?;
    Ok(Some(path.display().to_string()))
}

#[tauri::command]
fn update_status(shared: tauri::State<'_, Arc<Shared>>) -> updates::UpdateState {
    shared.updates.state()
}

#[tauri::command]
async fn check_update(app: AppHandle, shared: tauri::State<'_, Arc<Shared>>) -> Result<updates::UpdateState, ()> {
    Ok(shared.updates.check(&app, true).await)
}

/// Makes way for the installer of an update on Windows, which the updater
/// starts right before it ends the app without the usual exit: the app's own
/// Bee must be gone, or the installer finds its program in use.
fn before_installer(app: &AppHandle) {
    let shared = app.state::<Arc<Shared>>();
    shared.updates.set_made_way();
    if let Some(dir) = shared.data_dir.lock().unwrap().as_ref() {
        updates::mark_show_after_update(dir);
    }
    shared.service.stop_blocking();
    app.cleanup_before_exit();
}

/// Installs the update the last check found and restarts into it. Quitting
/// stops the app's own Bee on the way out, as any quit does, and the new
/// version starts it again.
#[tauri::command]
async fn install_update(app: AppHandle, shared: tauri::State<'_, Arc<Shared>>) -> Result<(), String> {
    if let Err(err) = shared.updates.install(&app).await {
        // The Windows installer did not start after the app had made way for
        // it: restart this version, or it would stay without a Bee.
        if shared.updates.made_way() {
            app.request_restart();
        }
        return Err(err);
    }
    if let Some(dir) = shared.data_dir.lock().unwrap().as_ref() {
        updates::mark_show_after_update(dir);
    }
    app.request_restart();
    Ok(())
}

/// Checks for an update a while after the app starts and then every day.
fn watch_updates(app: AppHandle, shared: Arc<Shared>) {
    tauri::async_runtime::spawn(async move {
        tokio::time::sleep(updates::FIRST_CHECK).await;
        loop {
            shared.updates.check(&app, false).await;
            tokio::time::sleep(updates::CHECK_EVERY).await;
        }
    });
}

#[derive(serde::Serialize)]
struct SettingsView {
    #[serde(flatten)]
    settings: Settings,
    /// The language the window should show.
    resolved_language: &'static str,
    /// False when closing the window cannot keep Bee in a tray.
    tray_available: bool,
}

fn review_cli(settings: &Settings) -> ReviewCli {
    ReviewCli { claude: settings.review_claude_path.clone(), agy: settings.review_agy_path.clone() }
}

fn settings_view(shared: &Shared) -> SettingsView {
    let settings = shared.settings.lock().unwrap().clone();
    SettingsView { resolved_language: settings.resolved_language(), settings, tray_available: shared.tray_available }
}

fn save_settings(shared: &Shared, settings: &Settings) {
    if let Some(store) = shared.store.lock().unwrap().as_ref() {
        if let Err(err) = store.save(settings) {
            eprintln!("[bee-desktop] settings not saved: {err}");
        }
    }
}

#[tauri::command]
fn get_settings(shared: tauri::State<'_, Arc<Shared>>) -> SettingsView {
    settings_view(&shared)
}

/// Changes settings from the window and applies what they control.
#[tauri::command]
fn set_settings(app: AppHandle, shared: tauri::State<'_, Arc<Shared>>, change: SettingsChange) -> Result<SettingsView, String> {
    let updated = {
        let mut settings = shared.settings.lock().unwrap();
        settings.apply(&change)?;
        settings.clone()
    };
    if let Some(enabled) = change.autostart {
        let launcher = app.autolaunch();
        let result = if enabled { launcher.enable() } else { launcher.disable() };
        result.map_err(|err| format!("autostart: {err}"))?;
    }
    save_settings(&shared, &updated);
    // A chosen review CLI reaches Bee when it starts: start the app's own
    // Bee again with it.
    if shared.service.set_review_cli(review_cli(&updated)) {
        shared.service.restart();
        shared.refresh.notify_one();
    }
    if change.prevent_sleep.is_some() {
        shared.refresh.notify_one();
    }
    if change.language.is_some() {
        // The tray's words follow the language with the next read, which this asks for.
        set_app_menu(&app, updated.resolved_language());
        shared.refresh.notify_one();
    }
    Ok(settings_view(&shared))
}

struct AppMenuWords {
    settings: &'static str,
    edit: &'static str,
    view: &'static str,
    window: &'static str,
    pages: [&'static str; 5],
    refresh: &'static str,
}

fn app_menu_words(language: &str) -> AppMenuWords {
    if language == "en" {
        AppMenuWords { settings: "Settings…", edit: "Edit", view: "View", window: "Window", pages: ["Dashboard", "Shared accounts", "PR review", "Logs", "Settings"], refresh: "Refresh" }
    } else {
        AppMenuWords { settings: "设置…", edit: "编辑", view: "显示", window: "窗口", pages: ["仪表盘", "共享账号", "PR 审查", "日志", "设置"], refresh: "刷新" }
    }
}

/// The window's pages, in the order of the sidebar and of ⌘1–⌘5.
const PAGES: [&str; 5] = ["dashboard", "accounts", "review", "logs", "settings"];

/// macOS's menu bar for the app: the usual Bee, Edit and Window menus, and a
/// View menu with the window's pages (⌘1–⌘5) and Refresh (⌘R). Settings is
/// also ⌘, in the Bee menu. Quit (⌘Q) quits as the Dock does, stopping the
/// app's own Bee. Elsewhere there is no menu bar.
fn build_app_menu(app: &AppHandle, language: &str) -> tauri::Result<Menu<tauri::Wry>> {
    let w = app_menu_words(language);
    let sep = || PredefinedMenuItem::separator(app);
    let settings = MenuItem::with_id(app, "menu:settings", w.settings, true, Some("CmdOrCtrl+,"))?;
    let bee = Submenu::with_items(
        app,
        "Bee",
        true,
        &[
            &PredefinedMenuItem::about(app, None, None)?,
            &sep()?,
            &settings,
            &sep()?,
            &PredefinedMenuItem::hide(app, None)?,
            &PredefinedMenuItem::hide_others(app, None)?,
            &PredefinedMenuItem::show_all(app, None)?,
            &sep()?,
            &PredefinedMenuItem::quit(app, None)?,
        ],
    )?;
    let edit = Submenu::with_items(
        app,
        w.edit,
        true,
        &[
            &PredefinedMenuItem::undo(app, None)?,
            &PredefinedMenuItem::redo(app, None)?,
            &sep()?,
            &PredefinedMenuItem::cut(app, None)?,
            &PredefinedMenuItem::copy(app, None)?,
            &PredefinedMenuItem::paste(app, None)?,
            &PredefinedMenuItem::select_all(app, None)?,
        ],
    )?;
    let pages: Vec<MenuItem<tauri::Wry>> = PAGES
        .iter()
        .zip(w.pages)
        .enumerate()
        .map(|(i, (page, name))| MenuItem::with_id(app, format!("menu:{page}"), name, true, Some(format!("CmdOrCtrl+{}", i + 1).as_str())))
        .collect::<tauri::Result<_>>()?;
    let refresh = MenuItem::with_id(app, "menu:refresh", w.refresh, true, Some("CmdOrCtrl+R"))?;
    let separator = sep()?;
    let fullscreen = PredefinedMenuItem::fullscreen(app, None)?;
    let mut view_items: Vec<&dyn tauri::menu::IsMenuItem<tauri::Wry>> = pages.iter().map(|item| item as &dyn tauri::menu::IsMenuItem<tauri::Wry>).collect();
    view_items.extend([&separator as &dyn tauri::menu::IsMenuItem<tauri::Wry>, &refresh, &fullscreen]);
    let view = Submenu::with_items(app, w.view, true, &view_items)?;
    let window = Submenu::with_items(
        app,
        w.window,
        true,
        &[&PredefinedMenuItem::minimize(app, None)?, &PredefinedMenuItem::close_window(app, None)?, &sep()?, &PredefinedMenuItem::bring_all_to_front(app, None)?],
    )?;
    Menu::with_items(app, &[&bee, &edit, &view, &window])
}

fn set_app_menu(app: &AppHandle, language: &str) {
    if !cfg!(target_os = "macos") {
        return;
    }
    match build_app_menu(app, language) {
        Ok(menu) => {
            let _ = app.set_menu(menu);
        }
        Err(err) => eprintln!("[bee-desktop] app menu not built: {err}"),
    }
}

/// An app menu item: show the window on a page, or read Bee again.
fn app_menu_event(app: &AppHandle, id: &str) {
    let Some(action) = id.strip_prefix("menu:") else { return };
    if action == "refresh" {
        app.state::<Arc<Shared>>().refresh.notify_one();
    } else if PAGES.contains(&action) {
        show_main(app);
    } else {
        return;
    }
    let _ = app.emit("bee://menu", action);
}

/// The tray menu's items. Pausing and resuming go to Bee as the window's
/// buttons do; a failure is told in a notification, without opening a window.
fn tray_menu_event(app: &AppHandle, id: &str) {
    let Some(request) = tray::request(id) else { return };
    let page = |page: &str| {
        show_main(app);
        let _ = app.emit("bee://menu", page);
    };
    match request {
        tray::Request::Open => show_main(app),
        tray::Request::Settings => page("settings"),
        tray::Request::Add => page("add"),
        tray::Request::Quit => request_quit(app),
        tray::Request::Account(_, tray::Action::Open) => page("accounts"),
        tray::Request::Account(platform, action) => {
            let app = app.clone();
            tauri::async_runtime::spawn(async move { tray_supply(&app, &platform, action == tray::Action::Pause).await });
        }
    }
}

async fn tray_supply(app: &AppHandle, platform: &str, paused: bool) {
    let shared = app.state::<Arc<Shared>>().inner().clone();
    let body = serde_json::json!({ "paused": paused });
    let result = shared.service.control.request(Method::PUT, &format!("/v1/platforms/{platform}/supply"), Some(&body)).await;
    shared.refresh.notify_one();
    let Err(err) = result else { return };
    let language = shared.settings.lock().unwrap().resolved_language().to_string();
    let name = tray::platform_name(platform);
    let title = match (language.as_str(), paused) {
        ("en", true) => format!("Could not pause {name}"),
        ("en", false) => format!("Could not resume {name}"),
        (_, true) => format!("暂停 {name} 失败"),
        (_, false) => format!("恢复 {name} 失败"),
    };
    let known = shared.explanations.lock().unwrap().get(&err.code).and_then(|e| e["cause"][language.as_str()].as_str().map(String::from));
    let body = known.unwrap_or_else(|| {
        if err.status == 0 {
            if language == "en" { "Cannot reach the background service; nothing changed.".into() } else { "无法连接后台服务，状态没有改变。".into() }
        } else {
            err.message.clone()
        }
    });
    eprintln!("[bee-desktop] tray {platform} paused={paused}: {err}");
    notify(app, &title, &body);
}

/// Closing the window: keep Bee in the tray, minimise where there is no tray,
/// or quit when the person chose not to keep it.
fn close_window(window: &tauri::Window) {
    let app = window.app_handle();
    let shared = app.state::<Arc<Shared>>().inner().clone();
    if !shared.tray_available {
        let _ = window.minimize();
        return;
    }
    let mut settings = shared.settings.lock().unwrap().clone();
    if !settings.keep_in_tray {
        quit(app);
        return;
    }
    let _ = window.hide();
    if !settings.close_hint_shown {
        settings.close_hint_shown = true;
        *shared.settings.lock().unwrap() = settings.clone();
        save_settings(&shared, &settings);
        let (title, body) = if settings.resolved_language() == "zh" {
            ("Bee 仍在后台共享", if cfg!(target_os = "macos") { "可以在菜单栏的 Bee 图标里退出。" } else { "可以在托盘的 Bee 图标里退出。" })
        } else {
            ("Bee is still sharing", if cfg!(target_os = "macos") { "Quit from the Bee icon in the menu bar." } else { "Quit from the Bee icon in the system tray." })
        };
        notify(app, title, body);
    }
}

fn main() {
    let attach_only = std::env::var_os("BEE_DESKTOP_ATTACH_ONLY").is_some();
    let service = Arc::new(Service::new(config_path(), bee_path(), attach_only).with_log_dir(logs::dir()));
    eprintln!("[bee-desktop] config {} socket {}", service.config.display(), service.control.socket().display());
    let shared = Arc::new(Shared {
        snapshot: Mutex::new(Snapshot::new(ServiceState::Starting, None, BTreeMap::new())),
        service,
        refresh: Notify::new(),
        tray_menu: Mutex::new(None),
        settings: Mutex::new(Settings::default()),
        store: Mutex::new(None),
        history: Mutex::new(None),
        explanations: Mutex::new(BTreeMap::new()),
        stopped_since: Mutex::new(None),
        tray_available: tray_available(),
        updates: updates::Updates::new(),
        data_dir: Mutex::new(None),
        awake: power::Awake::default(),
        bar: Mutex::new(bar::Bar::Light),
    });
    let background = std::env::args().any(|arg| arg == BACKGROUND_ARG);

    let app = tauri::Builder::default()
        // Opening the app again shows the window of the one already running.
        .plugin(tauri_plugin_single_instance::init(|app, _args, _cwd| show_main(app)))
        .plugin(tauri_plugin_autostart::init(MacosLauncher::LaunchAgent, Some(vec![BACKGROUND_ARG])))
        .plugin(tauri_plugin_notification::init())
        .plugin(tauri_plugin_dialog::init())
        .plugin(tauri_plugin_opener::init())
        .plugin(tauri_plugin_updater::Builder::new().build())
        .manage(shared.clone())
        .invoke_handler(tauri::generate_handler![get_state, bee_request, quit_app, get_settings, set_settings, retry_service, restart_service, app_info, open_logs, read_log, export_diagnostics, update_status, check_update, install_update])
        .on_menu_event(|app, event| app_menu_event(app, event.id.as_ref()))
        .on_window_event(|window, event| {
            if let WindowEvent::CloseRequested { api, .. } = event {
                api.prevent_close();
                close_window(window);
            }
        })
        .setup(move |app| {
            // BEE_DESKTOP_DATA keeps a development run's settings out of the
            // installed app's.
            let dir = match std::env::var_os("BEE_DESKTOP_DATA") {
                Some(dir) => PathBuf::from(dir),
                None => app.path().app_config_dir()?,
            };
            let store = Store::new(&dir);
            let first_run = store.load().is_none();
            let settings = store.load().unwrap_or_default();
            if first_run {
                let _ = store.save(&settings);
                // A release turns on start at login the first time it runs.
                // Development builds leave the person's login items alone.
                if cfg!(not(debug_assertions)) && settings.autostart {
                    if let Err(err) = app.autolaunch().enable() {
                        eprintln!("[bee-desktop] autostart not enabled: {err}");
                    }
                }
            }
            eprintln!("[bee-desktop] settings {} (first run: {first_run}, tray: {})", dir.display(), shared.tray_available);
            shared.service.set_review_cli(review_cli(&settings));
            *shared.settings.lock().unwrap() = settings;
            *shared.store.lock().unwrap() = Some(store);
            *shared.history.lock().unwrap() = Some(alerts::History::load(&dir));
            // An app restarted by an update shows its window: the person
            // installed it from there, even if this run began at login.
            let updated = updates::take_show_after_update(&dir);
            let background = background && !updated;
            *shared.data_dir.lock().unwrap() = Some(dir);
            if background {
                eprintln!("[bee-desktop] started in the background");
            } else {
                show_main(app.handle());
            }
            set_app_menu(app.handle(), shared.settings.lock().unwrap().resolved_language());
            TrayIconBuilder::with_id("main")
                .icon(tray_icon(TrayState::Off, *shared.bar.lock().unwrap()))
                .tooltip("Bee")
                .on_menu_event(|app, event| tray_menu_event(app, event.id.as_ref()))
                .build(app)?;
            let language = shared.settings.lock().unwrap().resolved_language().to_string();
            let starting = Snapshot::in_language(ServiceState::Starting, None, BTreeMap::new(), &language);
            tray::show(app.handle(), &mut shared.tray_menu.lock().unwrap(), &tray::model(&starting, &language));
            let service = shared.service.clone();
            tauri::async_runtime::spawn(async move { service.run().await });
            watch(app.handle().clone(), shared.clone());
            watch_bar(app.handle().clone(), shared.clone());
            watch_updates(app.handle().clone(), shared.clone());
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("build the Bee app");

    // Development hook: quit through the normal path after N seconds.
    #[cfg(debug_assertions)]
    if let Some(seconds) = std::env::var("BEE_DESKTOP_EXIT_AFTER").ok().and_then(|v| v.parse::<u64>().ok()) {
        let handle = app.handle().clone();
        tauri::async_runtime::spawn(async move {
            tokio::time::sleep(Duration::from_secs(seconds)).await;
            eprintln!("[bee-desktop] test hook: quitting");
            quit(&handle);
        });
    }

    app.run(|app, event| match event {
        // Quitting from the Dock or the app menu stops the app's own Bee
        // first, as the tray's Quit does; quit() then exits with a code.
        RunEvent::ExitRequested { api, code: None, .. } => {
            if app.state::<Arc<Shared>>().service.owns_bee() {
                api.prevent_exit();
                quit(app);
            }
        }
        // Whatever way the app ends, its own Bee goes with it. Quitting from
        // the app menu or the Dock reaches here without waiting for quit().
        RunEvent::Exit => app.state::<Arc<Shared>>().service.stop_blocking(),
        // macOS: clicking the Dock icon with no window shown reopens it.
        #[cfg(target_os = "macos")]
        RunEvent::Reopen { has_visible_windows: false, .. } => show_main(app),
        _ => {}
    });
}

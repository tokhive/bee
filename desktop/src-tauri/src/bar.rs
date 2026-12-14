// Whether the bar the tray icon sits on is light or dark. The tray icons are
// full colour (their badges are green, red or amber), so they are not macOS
// template images and the app picks a dark or white mark itself.

use tauri::AppHandle;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Bar {
    Light,
    Dark,
}

/// macOS: the appearance of the tray's own status bar button, which follows
/// the menu bar, including a light-mode menu bar darkened by the wallpaper.
#[cfg(target_os = "macos")]
pub fn current(app: &AppHandle) -> Bar {
    use objc2_app_kit::NSAppearanceCustomization;
    use objc2_foundation::MainThreadMarker;
    let Some(tray) = app.tray_by_id("main") else { return Bar::Light };
    let dark = tray.with_inner_tray_icon(|inner| {
        let mtm = MainThreadMarker::new()?;
        let button = inner.ns_status_item()?.button(mtm)?;
        Some(button.effectiveAppearance().name().to_string().contains("Dark"))
    });
    match dark {
        Ok(Some(true)) => Bar::Dark,
        _ => Bar::Light,
    }
}

/// Windows: the taskbar follows the "Windows mode" colour, which the
/// registry keeps as SystemUsesLightTheme (missing means the dark default).
#[cfg(windows)]
pub fn current(_app: &AppHandle) -> Bar {
    let light = windows_registry::CURRENT_USER
        .open(r"Software\Microsoft\Windows\CurrentVersion\Themes\Personalize")
        .and_then(|key| key.get_u32("SystemUsesLightTheme"))
        .map(|value| value != 0)
        .unwrap_or(false);
    if light { Bar::Light } else { Bar::Dark }
}

/// Linux: the panels that show tray icons are dark by default (KDE Breeze,
/// GNOME with an extension), and there is no common way to ask.
#[cfg(not(any(target_os = "macos", windows)))]
pub fn current(_app: &AppHandle) -> Bar {
    Bar::Dark
}

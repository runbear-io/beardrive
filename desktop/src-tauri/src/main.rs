// BearDrive Desktop: a menu-bar shell around the `bdrive desktop` sidecar.
//
// The shell does exactly three things — spawn the sidecar on loopback, show a
// tray menu of each mount's sync state (pause/resume/sync-now call the
// sidecar's /api/desktop/* control API), and open a window on the sidecar's
// URL, which serves the same React frontend a hub serves. All product logic
// lives in Go; anything smarter belongs in the sidecar, not here.

#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

use std::io::{Read, Write};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicU32, Ordering};
use std::sync::{Mutex, OnceLock};
use std::time::Duration;

use tauri::menu::{AboutMetadata, Menu, MenuBuilder, MenuItemBuilder, SubmenuBuilder};
use tauri::tray::TrayIconBuilder;
use tauri::{Manager, RunEvent, WebviewUrl, WebviewWindowBuilder};
use tauri_plugin_deep_link::DeepLinkExt;

#[cfg(feature = "updater")]
mod updater;

const ADDR: &str = "127.0.0.1:8990";

struct Sidecar(Mutex<Option<Child>>);

/// Whether our sidecar child is still running. Once it has exited, whatever
/// answers on :8990 is not ours, however friendly it looks.
fn sidecar_alive(child: &Mutex<Option<Child>>) -> bool {
    child
        .lock()
        .map(|mut c| c.as_mut().map(|c| matches!(c.try_wait(), Ok(None))).unwrap_or(false))
        .unwrap_or(false)
}

/// The sidecar binary: the bundled `bdrive` next to the app executable
/// (tauri externalBin lands in Contents/MacOS/), or PATH in dev.
fn bdrive_path() -> std::path::PathBuf {
    if let Ok(exe) = std::env::current_exe() {
        let bundled = exe.with_file_name("bdrive");
        if bundled.exists() {
            return bundled;
        }
    }
    "bdrive".into()
}

fn api(path: &str) -> String {
    format!("http://{ADDR}{path}")
}

/// This launch's sidecar token: 32 bytes from the OS CSPRNG, hex. It goes to
/// the sidecar on its stdin (never argv, which every local user can read with
/// ps, and never the environment, which the sidecar's children would inherit)
/// and rides every request we make as a bearer. The sidecar refuses anything
/// without it — see cmd/bdrive/desktop_auth.go.
static TOKEN: OnceLock<String> = OnceLock::new();

fn token() -> &'static str {
    TOKEN.get_or_init(|| {
        let mut b = [0u8; 32];
        std::fs::File::open("/dev/urandom")
            .and_then(|mut f| f.read_exact(&mut b))
            .expect("no OS randomness for the sidecar token");
        b.iter().map(|x| format!("{x:02x}")).collect()
    })
}

fn bearer() -> String {
    format!("Bearer {}", token())
}

/// Percent-encodes everything but RFC 3986 unreserved bytes, so the result is
/// safe inside a query value (and inside a JS string, having no quotes).
fn pct(s: &str) -> String {
    s.bytes()
        .map(|b| match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'.' | b'_' | b'~' => (b as char).to_string(),
            _ => format!("%{b:02X}"),
        })
        .collect()
}

/// Where a beardrive:// link goes: the sidecar's /desktop/link, which
/// validates it like any other request and shows the view (or says the
/// project is not on this Mac). The shell never interprets a link itself.
fn link_next(link: &str) -> String {
    format!("/desktop/link?u={}", pct(link))
}

/// A one-time code for the web view: the sidecar swaps it at /desktop/auth for
/// an HttpOnly cookie, so the token itself never appears in a URL or in JS.
/// `next` (only ever a link_next path; the sidecar refuses anything else)
/// is where the swap lands instead of /.
fn window_url(next: Option<&str>) -> String {
    #[derive(serde::Deserialize)]
    struct Code {
        code: String,
    }
    ureq::post(&api("/api/desktop/auth/code"))
        .set("Authorization", &bearer())
        .timeout(Duration::from_secs(3))
        .call()
        .ok()
        .and_then(|r| r.into_json::<Code>().ok())
        .map(|c| match next {
            Some(n) => api(&format!("/desktop/auth?code={}&next={}", c.code, pct(n))),
            None => api(&format!("/desktop/auth?code={}", c.code)),
        })
        // No code (sidecar down, or the port is someone else's): the page
        // says 401, which is the truth.
        .unwrap_or_else(|| api("/"))
}

#[derive(Debug, PartialEq)]
enum Readiness {
    Ours,
    /// Something answered :8990 but refused this launch's token: another
    /// program holds the port (e.g. a sidecar from an older build that did
    /// not exit with its app). Our own sidecar could not bind.
    Squatter,
}

/// What one probe of :8990 says. `status` is the HTTP status if anything
/// answered at all; None (nothing listening yet) means keep waiting.
fn classify(status: Option<u16>) -> Option<Readiness> {
    match status {
        Some(200..=299) => Some(Readiness::Ours),
        Some(_) => Some(Readiness::Squatter),
        None => None,
    }
}

/// Whether :8990 belongs to someone else. `ours` = our child printed its
/// listening line and has not exited.
fn port_taken(ours: bool, ready: Option<Readiness>) -> bool {
    match ready {
        Some(Readiness::Squatter) => true,
        // Something answered 200 but our sidecar never bound (or died):
        // whatever answered is not ours, however friendly it looks.
        Some(Readiness::Ours) => !ours,
        None => false,
    }
}

/// Wait for OUR sidecar to answer: the probe carries this launch's token, so
/// a squatter on the port is told apart instead of counted as ready.
fn wait_ready() -> Option<Readiness> {
    for _ in 0..50 {
        let status = match ureq::get(&api("/api/config"))
            .set("Authorization", &bearer())
            .timeout(Duration::from_millis(500))
            .call()
        {
            Ok(r) => Some(r.status()),
            Err(ureq::Error::Status(code, _)) => Some(code),
            Err(_) => None,
        };
        if let Some(r) = classify(status) {
            return Some(r);
        }
        std::thread::sleep(Duration::from_millis(200));
    }
    None
}

/// Set when :8990 belongs to someone else; the window is never opened onto
/// it (it would show their page, or a bare 401) and the tray says why.
static PORT_TAKEN: OnceLock<()> = OnceLock::new();

const PORT_TAKEN_MSG: &str = "Another program is already using 127.0.0.1:8990, so BearDrive could not start its local server. It may be an earlier BearDrive that did not shut down: quit it from Activity Monitor (or restart your Mac), then open BearDrive again.";

fn alert_port_taken() {
    let _ = Command::new("osascript")
        .args([
            "-e",
            &format!(
                "display alert \"BearDrive can't start\" message \"{}\" as critical",
                PORT_TAKEN_MSG
            ),
        ])
        .spawn();
}

#[derive(serde::Deserialize)]
struct MountStatus {
    project: String,
    name: String,
    #[serde(default)]
    id: String,
    #[serde(default)]
    path: String,
    running: bool,
    paused: bool,
}

#[derive(serde::Deserialize)]
struct Status {
    mounts: Vec<MountStatus>,
}

fn fetch_status() -> Vec<MountStatus> {
    ureq::get(&api("/api/desktop/status"))
        .set("Authorization", &bearer())
        .timeout(Duration::from_secs(3))
        .call()
        .ok()
        .and_then(|r| r.into_json::<Status>().ok())
        .map(|s| s.mounts)
        .unwrap_or_default()
}

fn post(path: &str) {
    let _ = ureq::post(&api(path))
        .set("Authorization", &bearer())
        .set("X-Bdrive-Desktop", "1")
        // Sync-now can take a while; login waits for the user to finish in
        // the browser (the sidecar bounds that at 5 minutes).
        .timeout(Duration::from_secs(360))
        .call();
}

#[derive(serde::Deserialize)]
struct Session {
    signed_in: bool,
    email: String,
}

fn fetch_session() -> Option<Session> {
    ureq::get(&api("/api/desktop/session"))
        .set("Authorization", &bearer())
        .timeout(Duration::from_secs(3))
        .call()
        .ok()
        .and_then(|r| r.into_json::<Session>().ok())
}

fn refresh_menu<R: tauri::Runtime>(handle: &tauri::AppHandle<R>) {
    if let (Ok(menu), Some(tray)) = (build_menu(handle), handle.tray_by_id("main")) {
        let _ = tray.set_menu(Some(menu));
    }
}

/// The tray menu: one submenu per mount with its state in the title.
fn build_menu<R: tauri::Runtime>(app: &tauri::AppHandle<R>) -> tauri::Result<Menu<R>> {
    let mut b = MenuBuilder::new(app).text("open", "Open BearDrive").separator();
    if PORT_TAKEN.get().is_some() {
        let why = MenuItemBuilder::with_id("port-taken", "Port 8990 is in use by another program")
            .enabled(false)
            .build(app)?;
        return b.item(&why).separator().text("quit", "Quit BearDrive").build();
    }
    let mounts = fetch_status();
    if mounts.is_empty() {
        b = b.text("none", "No synced folders yet");
    }
    for m in mounts {
        let state = if m.paused {
            "paused"
        } else if m.running {
            "syncing"
        } else {
            "stopped"
        };
        // "team — in acme-app": the shared folder and the project it lives
        // inside, which is what the user recognizes (storyboard frame 10).
        let parent = std::path::Path::new(&m.path)
            .parent()
            .and_then(|p| p.file_name())
            .map(|s| s.to_string_lossy().to_string())
            .unwrap_or_default();
        let label = if parent.is_empty() {
            format!("{} — {}", m.name, state)
        } else {
            format!("{} — in {} · {}", m.name, parent, state)
        };
        let target = if m.id.is_empty() { &m.project } else { &m.id };
        let sub = SubmenuBuilder::new(app, label)
            .text(format!("sync:{}", target), "Sync now")
            .text(
                if m.paused {
                    format!("resume:{}", target)
                } else {
                    format!("pause:{}", target)
                },
                if m.paused { "Resume syncing" } else { "Pause syncing" },
            )
            .build()?;
        b = b.item(&sub);
    }
    b = b.separator();
    let session = fetch_session();
    if session.as_ref().map(|s| s.signed_in).unwrap_or(false) {
        // Later mounts skip the welcome and go straight to the connect step.
        b = b.text("connect", "Connect a folder…");
    }
    match session {
        Some(s) if s.signed_in => {
            let who = MenuItemBuilder::with_id("acct", format!("Signed in as {}", s.email))
                .enabled(false)
                .build(app)?;
            b = b.item(&who).text("logout", "Sign out");
        }
        _ => {
            b = b.text("login", "Sign in…");
        }
    }
    b.separator().text("quit", "Quit BearDrive").build()
}

/// The window menu bar: the standard macOS App/Edit/Window menus (a custom
/// menu replaces Tauri's default wholesale, and without Edit the clipboard
/// shortcuts die in the webview) plus History → Back/Forward on the browser
/// shortcuts, since the window is a browser over the SPA's real history.
fn app_menu<R: tauri::Runtime>(app: &tauri::AppHandle<R>) -> tauri::Result<Menu<R>> {
    let bear = SubmenuBuilder::new(app, "BearDrive")
        .about(Some(AboutMetadata::default()))
        .separator()
        .hide()
        .hide_others()
        .show_all()
        .separator()
        .quit()
        .build()?;
    let edit = SubmenuBuilder::new(app, "Edit")
        .undo()
        .redo()
        .separator()
        .cut()
        .copy()
        .paste()
        .select_all()
        .build()?;
    let view = SubmenuBuilder::new(app, "View")
        .item(
            &MenuItemBuilder::with_id("view-reload", "Reload")
                .accelerator("CmdOrCtrl+R")
                .build(app)?,
        )
        .separator()
        .item(
            &MenuItemBuilder::with_id("view-zoom-reset", "Actual Size")
                .accelerator("CmdOrCtrl+0")
                .build(app)?,
        )
        .item(
            &MenuItemBuilder::with_id("view-zoom-in", "Zoom In")
                .accelerator("CmdOrCtrl+=")
                .build(app)?,
        )
        .item(
            &MenuItemBuilder::with_id("view-zoom-out", "Zoom Out")
                .accelerator("CmdOrCtrl+-")
                .build(app)?,
        )
        .build()?;
    let history = SubmenuBuilder::new(app, "History")
        .item(
            &MenuItemBuilder::with_id("nav-back", "Back")
                .accelerator("CmdOrCtrl+[")
                .build(app)?,
        )
        .item(
            &MenuItemBuilder::with_id("nav-forward", "Forward")
                .accelerator("CmdOrCtrl+]")
                .build(app)?,
        )
        .build()?;
    let window = SubmenuBuilder::new(app, "Window")
        .minimize()
        .separator()
        .close_window()
        .build()?;
    MenuBuilder::new(app)
        .items(&[&bear, &edit, &view, &history, &window])
        .build()
}

/// Webview zoom, percent. Survives window close/reopen (a fresh webview
/// resets to 1.0, so open_window re-applies it).
static ZOOM_PCT: AtomicU32 = AtomicU32::new(100);

fn apply_zoom<R: tauri::Runtime>(app: &tauri::AppHandle<R>, pct: u32) {
    let pct = pct.clamp(50, 300);
    ZOOM_PCT.store(pct, Ordering::Relaxed);
    if let Some(w) = app.get_webview_window("main") {
        let _ = w.set_zoom(pct as f64 / 100.0);
    }
}

/// Touch a folder from THIS process, which is a GUI app.
///
/// macOS gates ~/Desktop, ~/Documents and ~/Downloads behind a privacy prompt
/// (TCC). The sidecar that does the real work has no UI, so when TCC wants to
/// ask, it has nobody to ask and the syscall blocks forever — the connect
/// screen just sat there. A GUI app asking first is what makes the prompt
/// appear, attributed to BearDrive; afterwards the sidecar inherits the
/// decision. The result is deliberately ignored: this call exists for the
/// prompt, and the sidecar reports what it can actually read.
#[tauri::command]
fn prime_folder_access(path: String) {
    let _ = std::fs::read_dir(&path).map(|d| d.count());
}

fn navigate<R: tauri::Runtime>(app: &tauri::AppHandle<R>, js: &str) {
    if let Some(w) = app.get_webview_window("main") {
        let _ = w.eval(js);
    }
}

/// Whether the window's current page has finished loading (on_page_load).
static PAGE_READY: AtomicBool = AtomicBool::new(false);

/// The script a loaded page runs for a link: the SPA's in-app opener
/// (frontend lib/desktopLink.ts), which moves without a reload so an editor
/// keeps what it has not saved yet. A page without one (the sidecar's own
/// not-connected page, a 401) takes `fallback`, and so does the opener when
/// it can't look the link up. Both values are pct()-safe, so neither can
/// close the string.
fn open_link_js(link: &str, fallback: &str) -> String {
    format!(
        "window.__bdriveOpenLink ? window.__bdriveOpenLink(decodeURIComponent('{0}'), '{1}') : location.replace('{1}')",
        pct(link),
        fallback
    )
}

/// Opens a beardrive:// link. A loaded page moves in-app (open_link_js). A
/// window still loading, or none at all, goes through a fresh one-time code
/// instead: a script then would race the cookie swap.
fn open_link<R: tauri::Runtime>(app: &tauri::AppHandle<R>, link: &str) {
    let next = link_next(link);
    match app.get_webview_window("main") {
        Some(w) if PORT_TAKEN.get().is_none() && sidecar_alive(&app.state::<Sidecar>().0) => {
            let fresh = window_url(Some(&next));
            if PAGE_READY.load(Ordering::Relaxed) {
                let _ = w.eval(&open_link_js(link, &fresh));
            } else if let Ok(u) = fresh.parse() {
                let _ = w.navigate(u);
            }
            let _ = w.show();
            let _ = w.set_focus();
        }
        _ => {
            let _ = open_window(app, Some(&next));
        }
    }
}

fn open_window<R: tauri::Runtime>(app: &tauri::AppHandle<R>, next: Option<&str>) -> tauri::Result<()> {
    // Checked again here, not only at launch: a sidecar that died since
    // leaves :8990 to whoever binds it next, and a new window would load
    // their page (or a bare 401) with this launch's code in its URL.
    if PORT_TAKEN.get().is_some() || !sidecar_alive(&app.state::<Sidecar>().0) {
        alert_port_taken();
        return Ok(());
    }
    if let Some(w) = app.get_webview_window("main") {
        let _ = w.show();
        let _ = w.set_focus();
        return Ok(());
    }
    PAGE_READY.store(false, Ordering::Relaxed);
    WebviewWindowBuilder::new(
        app,
        "main",
        // A fresh code per window: closing to the tray drops the webview,
        // and its successor needs its own cookie.
        WebviewUrl::External(window_url(next).parse().expect("sidecar url")),
    )
    .title("BearDrive")
    .inner_size(1280.0, 850.0)
    .on_page_load(|_w, p| {
        PAGE_READY.store(
            matches!(p.event(), tauri::webview::PageLoadEvent::Finished),
            Ordering::Relaxed,
        );
    })
    // The window is OUR app's viewer; anything not served by the sidecar
    // (markdown links to the web, the hub's share pages) belongs in the
    // user's real browser. target=_blank links don't come through here —
    // known gap on the parity row.
    .on_navigation(|url| {
        let ours = url.host_str() == Some("127.0.0.1") && url.port() == Some(8990);
        if !ours {
            let _ = Command::new("open").arg(url.as_str()).spawn();
        }
        ours
    })
    // Downloads land in ~/Downloads under the served name; without this
    // handler the webview silently drops them.
    .on_download(|_wv, event| {
        if let tauri::webview::DownloadEvent::Requested { destination, .. } = event {
            let name = destination
                .file_name()
                .map(|s| s.to_os_string())
                .unwrap_or_else(|| "download".into());
            if let Ok(home) = std::env::var("HOME") {
                let dir = std::path::Path::new(&home).join("Downloads");
                let mut dest = dir.join(&name);
                let mut n = 1;
                while dest.exists() {
                    dest = dir.join(format!("{} ({n})", name.to_string_lossy()));
                    n += 1;
                }
                *destination = dest;
            }
        }
        true
    })
    .build()?;
    // A fresh webview starts at 100%; keep the user's chosen zoom.
    let pct = ZOOM_PCT.load(Ordering::Relaxed);
    if pct != 100 {
        apply_zoom(app, pct);
    }
    Ok(())
}

fn main() {
    let builder = tauri::Builder::default();
    #[cfg(feature = "updater")]
    let builder = builder.plugin(updater::plugin());
    let app = builder
        // Remembers the window's size/position across launches (and across
        // close-to-tray → Open), keyed by window label.
        .plugin(tauri_plugin_window_state::Builder::default().build())
        // beardrive://<project-id>/<path> — the hub URL's view, in the app.
        .plugin(tauri_plugin_deep_link::init())
        // App-menu events (the tray has its own handler; ids are disjoint).
        .on_menu_event(|app, e| match e.id().as_ref() {
            "nav-back" => navigate(app, "history.back()"),
            "nav-forward" => navigate(app, "history.forward()"),
            "view-reload" => navigate(app, "location.reload()"),
            "view-zoom-in" => apply_zoom(app, ZOOM_PCT.load(Ordering::Relaxed) + 10),
            "view-zoom-out" => apply_zoom(app, ZOOM_PCT.load(Ordering::Relaxed).saturating_sub(10)),
            "view-zoom-reset" => apply_zoom(app, 100),
            _ => {}
        })
        .invoke_handler(tauri::generate_handler![prime_folder_access])
        .setup(|app| {
            app.set_menu(app_menu(app.handle())?)?;
            let (bound_tx, bound_rx) = std::sync::mpsc::channel::<()>();
            let child = Command::new(bdrive_path())
                .args(["desktop", "--addr", ADDR, "--token-stdin"])
                .stdin(Stdio::piped())
                .stdout(Stdio::piped())
                .spawn()
                .ok()
                .map(|mut c| {
                    // One line, and the pipe then stays OPEN for as long as
                    // this process lives (the Child, which owns it, is kept
                    // in Sidecar). When the app dies by any route — Quit,
                    // crash, Force Quit, SIGKILL — the kernel closes it, and
                    // the sidecar exits on the EOF instead of orphaning :8990.
                    if let Some(stdin) = c.stdin.as_mut() {
                        let _ = writeln!(stdin, "{}", token());
                        let _ = stdin.flush();
                    }
                    // The sidecar prints "BearDrive Desktop on …" only after
                    // its listen succeeded, so that line is proof the port is
                    // OURS. Keep draining (and echoing) its stdout after, so
                    // a full pipe never blocks it.
                    if let Some(out) = c.stdout.take() {
                        std::thread::spawn(move || {
                            use std::io::BufRead;
                            let mut tx = Some(bound_tx);
                            for line in std::io::BufReader::new(out).lines().map_while(Result::ok) {
                                if line.starts_with("BearDrive Desktop on ") {
                                    if let Some(tx) = tx.take() {
                                        let _ = tx.send(());
                                    }
                                }
                                println!("{line}");
                            }
                        });
                    }
                    c
                });
            app.manage(Sidecar(Mutex::new(child)));
            let bound = bound_rx.recv_timeout(Duration::from_secs(10)).is_ok();
            let ready = wait_ready();
            // A squatter that answers 200 to everything looks ready; what it
            // cannot fake is OUR child having bound the port and still being
            // alive.
            let alive = sidecar_alive(&app.state::<Sidecar>().0);
            if port_taken(bound && alive, ready) {
                let _ = PORT_TAKEN.set(());
            }

            let menu = build_menu(app.handle())?;
            // The menu-bar glyph is its own asset: template mode renders only
            // the alpha channel, so the app icon's filled background would
            // show as a solid blob.
            TrayIconBuilder::with_id("main")
                .icon(tauri::image::Image::from_bytes(include_bytes!("../icons/tray.png"))?)
                .icon_as_template(true)
                .menu(&menu)
                .show_menu_on_left_click(true)
                .on_menu_event(|app, e| {
                    let id = e.id().as_ref();
                    match id {
                        "open" => {
                            let _ = open_window(app, None);
                        }
                        // Later mounts skip the welcome and land on the
                        // connect step (the sidecar owns what it does).
                        "connect" => {
                            let _ = open_window(app, None);
                            navigate(app, "location.assign('/setup/connect')");
                        }
                        "quit" => app.exit(0),
                        _ => {
                            let path = if id == "login" {
                                Some("/api/desktop/login".to_string())
                            } else if id == "logout" {
                                Some("/api/desktop/logout".to_string())
                            } else if let Some(p) = id.strip_prefix("sync:") {
                                Some(format!("/api/desktop/p/{p}/sync"))
                            } else if let Some(p) = id.strip_prefix("pause:") {
                                Some(format!("/api/desktop/p/{p}/pause"))
                            } else if let Some(p) = id.strip_prefix("resume:") {
                                Some(format!("/api/desktop/p/{p}/resume"))
                            } else {
                                None
                            };
                            // Off the main thread: sync-now and login block
                            // until they finish, and the menu should show the
                            // outcome as soon as they do.
                            if let Some(path) = path {
                                let handle = app.clone();
                                std::thread::spawn(move || {
                                    post(&path);
                                    refresh_menu(&handle);
                                });
                            }
                        }
                    }
                })
                .build(app)?;

            // Keep the menu's state labels fresh.
            let handle = app.handle().clone();
            std::thread::spawn(move || loop {
                std::thread::sleep(Duration::from_secs(15));
                refresh_menu(&handle);
            });

            // Launched by a link: open straight onto it. Links that arrive
            // while running (or, on macOS, right after launch) come through
            // on_open_url.
            let first = app
                .deep_link()
                .get_current()
                .ok()
                .flatten()
                .and_then(|u| u.first().map(|u| link_next(u.as_str())));
            open_window(app.handle(), first.as_deref())?;
            let handle = app.handle().clone();
            app.deep_link().on_open_url(move |e| {
                for u in e.urls() {
                    open_link(&handle, u.as_str());
                }
            });
            #[cfg(feature = "updater")]
            updater::check_in_background(app.handle().clone());
            Ok(())
        })
        .build(tauri::generate_context!())
        .expect("error while building BearDrive Desktop");

    app.run(|app, event| match event {
        // Closing the window keeps the tray app alive; only Quit exits.
        RunEvent::ExitRequested { api, code, .. } => {
            if code.is_none() {
                api.prevent_exit();
            }
        }
        // Clicking the Dock icon with the window closed reopens it.
        RunEvent::Reopen { .. } => {
            let _ = open_window(app, None);
        }
        RunEvent::Exit => {
            if let Some(sc) = app.try_state::<Sidecar>() {
                if let Some(mut c) = sc.0.lock().unwrap().take() {
                    let _ = c.kill();
                }
            }
        }
        _ => {}
    });
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_sidecar_that_exited_is_not_alive() {
        assert!(!sidecar_alive(&Mutex::new(None)));
        let mut done = Command::new("true").spawn().unwrap();
        done.wait().unwrap();
        assert!(!sidecar_alive(&Mutex::new(Some(done))));
        let running = Mutex::new(Some(Command::new("sleep").arg("5").spawn().unwrap()));
        assert!(sidecar_alive(&running));
        let _ = running.lock().unwrap().as_mut().unwrap().kill();
    }

    #[test]
    fn a_refusal_on_8990_is_a_squatter_not_ready() {
        assert_eq!(classify(Some(200)), Some(Readiness::Ours));
        assert_eq!(classify(Some(401)), Some(Readiness::Squatter));
        assert_eq!(classify(Some(404)), Some(Readiness::Squatter));
        assert_eq!(classify(None), None);
    }

    #[test]
    fn a_200_from_a_port_our_child_never_bound_is_taken() {
        assert!(!port_taken(true, Some(Readiness::Ours)));
        assert!(port_taken(false, Some(Readiness::Ours)));
        assert!(port_taken(true, Some(Readiness::Squatter)));
        assert!(port_taken(false, Some(Readiness::Squatter)));
        assert!(!port_taken(false, None));
    }

    #[test]
    fn a_link_reaches_the_sidecar_whole_and_inert() {
        let n = link_next("beardrive://p-12345678/a b/it's.md?x=1#y");
        assert_eq!(
            n,
            "/desktop/link?u=beardrive%3A%2F%2Fp-12345678%2Fa%20b%2Fit%27s.md%3Fx%3D1%23y"
        );
        // Nothing that could end a JS string or start another query param.
        assert!(!n.contains('\'') && !n.contains('"') && !n[1..].contains('&'));
        assert_eq!(pct("/desktop/link?u=a"), "%2Fdesktop%2Flink%3Fu%3Da");
    }

    #[test]
    fn a_loaded_page_opens_a_link_in_app_and_nothing_escapes() {
        let js = open_link_js(
            "beardrive://p-12345678/it's');alert(1)//.md",
            "http://127.0.0.1:8990/desktop/auth?code=ab&next=%2Fdesktop%2Flink",
        );
        assert!(js.starts_with("window.__bdriveOpenLink ? window.__bdriveOpenLink(decodeURIComponent('beardrive%3A%2F%2F"));
        // Exactly the six quotes the template writes: the link added none.
        assert_eq!(js.matches('\'').count(), 6);
        assert!(js.contains("'), 'http://127.0.0.1:8990/desktop/auth?code=ab&next=%2Fdesktop%2Flink') : "));
        assert!(js.ends_with("location.replace('http://127.0.0.1:8990/desktop/auth?code=ab&next=%2Fdesktop%2Flink')"));
    }

    #[test]
    fn token_is_32_random_bytes_hex() {
        let t = token();
        assert_eq!(t.len(), 64);
        assert!(t.bytes().all(|b| b.is_ascii_hexdigit()));
        assert_ne!(t, "0".repeat(64));
    }
}

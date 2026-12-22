// Auto-update. Compiled only with `--features updater`, and such a build must
// merge tauri.updater.conf.json (`tauri build --features updater --config
// src-tauri/tauri.updater.conf.json`). The default build has none of this
// (see desktop/RELEASING.md).
//
// The feed URL and the minisign public key are baked in at BUILD time from
// BEARDRIVE_UPDATER_ENDPOINT / BEARDRIVE_UPDATER_PUBKEY. Neither is a secret
// (the private key never leaves CI), but both are unset until Snow creates
// the signing key and picks a feed host — and a build without them checks
// nothing, so a feature build with blank values behaves like the default one.

use tauri::{AppHandle, Runtime};
use tauri_plugin_updater::UpdaterExt;

const ENDPOINT: Option<&str> = option_env!("BEARDRIVE_UPDATER_ENDPOINT");
const PUBKEY: Option<&str> = option_env!("BEARDRIVE_UPDATER_PUBKEY");

/// The endpoint and key, when both were provided at build time.
fn configured() -> Option<(&'static str, &'static str)> {
    match (ENDPOINT.map(str::trim), PUBKEY.map(str::trim)) {
        (Some(e), Some(k)) if !e.is_empty() && !k.is_empty() => Some((e, k)),
        _ => None,
    }
}

pub fn plugin<R: Runtime>() -> tauri::plugin::TauriPlugin<R, tauri_plugin_updater::Config> {
    tauri_plugin_updater::Builder::new().build()
}

/// Checks once, off the main thread. An update is downloaded, verified against
/// PUBKEY and installed over the .app; it takes effect at the next launch, so a
/// sync in flight is never cut short. Every failure is logged and dropped —
/// updating must never stop the app from starting.
pub fn check_in_background<R: Runtime>(app: AppHandle<R>) {
    let Some((endpoint, pubkey)) = configured() else {
        println!("updater: no endpoint/pubkey baked in; not checking");
        return;
    };
    tauri::async_runtime::spawn(async move {
        let run = async {
            let url = endpoint.parse()?;
            let updater = app.updater_builder().endpoints(vec![url])?.pubkey(pubkey).build()?;
            if let Some(update) = updater.check().await? {
                println!("updater: installing {} (applies at next launch)", update.version);
                update.download_and_install(|_, _| {}, || {}).await?;
            }
            Ok::<_, Box<dyn std::error::Error + Send + Sync>>(())
        };
        if let Err(e) = run.await {
            println!("updater: {e}");
        }
    });
}

#[cfg(test)]
mod tests {
    // The plugin refuses to start (and takes the app with it) unless the
    // config carries a `plugins.updater` block it can parse — which is why
    // every feature build merges tauri.updater.conf.json.
    #[test]
    fn tauri_conf_has_a_parseable_updater_block() {
        let conf: serde_json::Value =
            serde_json::from_str(include_str!("../tauri.updater.conf.json")).unwrap();
        let c: tauri_plugin_updater::Config =
            serde_json::from_value(conf["plugins"]["updater"].clone()).unwrap();
        assert!(c.pubkey.is_empty(), "the committed config holds no key");
    }
}
